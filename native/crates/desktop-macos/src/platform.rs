//! macOS operations run only in a disposable helper process. All AX references are
//! retained locally, checked by CoreFoundation type ID, and dropped before exit.
use crate::{
    guards::{
        check_window_unobscured, is_secure_text_field, normalized_role, should_read_ax_value,
    },
    input_guard,
    ocr::VisionOcrEngine,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use block2::RcBlock;
use desktop_core::{
    Action, ActionKind, Attach, Bounds, CaptureSource, Delivery, DeltaObservation, DesktopError,
    InputStamp, MAX_DEPTH, MAX_IMAGE_PIXELS, MAX_NODES, MAX_TEXT_BYTES, Node, Observation, Receipt,
    ResolvedTarget, Result, Screenshot, SettlePolicy, TreeRead, VisualAnchor, VisualMatch, Window,
    WorkerRequest, ax_state_fingerprint, err, now_ms, observe_delta,
    ocr::{OCR_TEXT_SOURCE, run_ocr_fallback, should_run_ocr},
    revalidate_visual, same_target, settle_attach, validate_state,
};
use enigo::{Axis, Button, Coordinate, Direction, Enigo, Keyboard, Mouse, Settings};
use objc2::{AnyThread, MainThreadMarker};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationOptions, NSApplicationActivationPolicy,
    NSBitmapImageFileType, NSBitmapImageRep, NSRunningApplication, NSWorkspace,
};
use objc2_application_services::{
    AXCopyMultipleAttributeOptions, AXError, AXIsProcessTrusted, AXUIElement, AXValue, AXValueType,
};
use objc2_core_foundation::{
    CFArray, CFBoolean, CFDictionary, CFNumber, CFRetained, CFString, CFType, CGPoint, CGRect,
    CGSize,
};
use objc2_core_graphics::{
    CGImage, CGPreflightScreenCaptureAccess, CGRectMakeWithDictionaryRepresentation,
    CGWindowListCopyWindowInfo, CGWindowListOption,
};
use objc2_foundation::{NSDictionary, NSError};
use objc2_screen_capture_kit::{
    SCContentFilter, SCScreenshotManager, SCShareableContent, SCStreamConfiguration,
};
use serde_json::{Value, json};
use std::{ptr::NonNull, sync::mpsc, time::Duration};

fn attr(element: &AXUIElement, name: &str) -> Result<Option<CFRetained<CFType>>> {
    let mut raw = std::ptr::null();
    // AX owns the returned +1 reference. The out pointer is initialized and lives through the call.
    let status =
        unsafe { element.copy_attribute_value(&CFString::from_str(name), NonNull::from(&mut raw)) };
    if status == AXError::AttributeUnsupported || status == AXError::NoValue {
        return Ok(None);
    }
    if status != AXError::Success {
        return Err(DesktopError::new(
            "accessibility_read",
            format!("{name} failed with AX error {}", status.0),
        ));
    }
    Ok(NonNull::new(raw.cast_mut()).map(|p| unsafe { CFRetained::from_raw(p) }))
}
fn string_attr(element: &AXUIElement, name: &str) -> Result<Option<String>> {
    let Some(value) = attr(element, name)? else {
        return Ok(None);
    };
    let text = value
        .downcast::<CFString>()
        .map_err(|_| err("accessibility_type", "Expected a string attribute"))?
        .to_string();
    if text.len() > MAX_TEXT_BYTES {
        return Err(err(
            "attribute_limit",
            "Accessibility string exceeds the byte limit",
        ));
    }
    Ok(Some(text))
}
fn bool_attr(element: &AXUIElement, name: &str) -> Result<Option<bool>> {
    let Some(value) = attr(element, name)? else {
        return Ok(None);
    };
    Ok(Some(
        value
            .downcast::<CFBoolean>()
            .map_err(|_| err("accessibility_type", "Expected a boolean attribute"))?
            .value(),
    ))
}
fn typed_array(array: CFRetained<CFArray>) -> CFRetained<CFArray<CFType>> {
    // Apple AX attribute arrays contain retained CoreFoundation objects. Every
    // element is still checked by its concrete runtime type before use.
    unsafe { CFRetained::cast_unchecked::<CFArray<CFType>>(array) }
}
fn children(element: &AXUIElement, name: &str) -> Result<Vec<CFRetained<AXUIElement>>> {
    let Some(value) = attr(element, name)? else {
        return Ok(vec![]);
    };
    let array = value
        .downcast::<CFArray>()
        .map_err(|_| err("accessibility_type", "Expected an array attribute"))?;
    if array.len() > MAX_NODES {
        return Err(err(
            "node_limit",
            "Accessibility child array exceeds the node limit",
        ));
    }
    typed_array(array)
        .iter()
        .map(|v| {
            v.downcast::<AXUIElement>()
                .map_err(|_| err("accessibility_type", "Expected an AX element"))
        })
        .collect()
}
fn element_attr(element: &AXUIElement, name: &str) -> Result<Option<CFRetained<AXUIElement>>> {
    attr(element, name)?
        .map(|v| {
            v.downcast::<AXUIElement>()
                .map_err(|_| err("accessibility_type", "Expected an AX element"))
        })
        .transpose()
}
fn batch_attrs(element: &AXUIElement, names: &[&str]) -> Result<Vec<Option<CFRetained<CFType>>>> {
    let cf_names: Vec<CFRetained<CFString>> = names.iter().map(|n| CFString::from_str(n)).collect();
    let refs: Vec<&CFString> = cf_names.iter().map(|s| s.as_ref()).collect();
    let array = CFArray::from_slice(&refs);
    let mut raw = std::ptr::null();
    let status = unsafe {
        element.copy_multiple_attribute_values(
            array.as_opaque(),
            AXCopyMultipleAttributeOptions::default(),
            NonNull::from(&mut raw),
        )
    };
    if status != AXError::Success {
        // Fall back to individual reads if a provider rejects batched queries.
        return names.iter().map(|n| attr(element, n)).collect();
    }
    let Some(ptr) = NonNull::new(raw.cast_mut()) else {
        return Ok(vec![None; names.len()]);
    };
    let values = typed_array(unsafe { CFRetained::from_raw(ptr) });
    let mut out = Vec::with_capacity(names.len());
    for item in values.iter() {
        // AXCopyMultipleAttributeValues places an AXValue(AXError) sentinel for missing attributes.
        if let Ok(ax_val) = item.clone().downcast::<AXValue>() {
            let mut err_code = AXError::Success;
            if unsafe { ax_val.value(AXValueType::AXError, NonNull::from(&mut err_code).cast()) } {
                if err_code == AXError::AttributeUnsupported || err_code == AXError::NoValue {
                    out.push(None);
                    continue;
                }
                return Err(DesktopError::new(
                    "accessibility_read",
                    format!("Batched AX read failed with AX error {}", err_code.0),
                ));
            }
        }
        out.push(Some(item));
    }
    out.resize(names.len(), None);
    Ok(out)
}

fn cf_string(value: Option<&CFRetained<CFType>>) -> Result<Option<String>> {
    let Some(value) = value else {
        return Ok(None);
    };
    let text = value
        .clone()
        .downcast::<CFString>()
        .map_err(|_| err("accessibility_type", "Expected a string attribute"))?
        .to_string();
    if text.len() > MAX_TEXT_BYTES {
        return Err(err(
            "attribute_limit",
            "Accessibility string exceeds the byte limit",
        ));
    }
    Ok(Some(text))
}

fn cf_bool(value: Option<&CFRetained<CFType>>) -> Result<Option<bool>> {
    let Some(value) = value else {
        return Ok(None);
    };
    Ok(Some(
        value
            .clone()
            .downcast::<CFBoolean>()
            .map_err(|_| err("accessibility_type", "Expected a boolean attribute"))?
            .value(),
    ))
}

fn cf_bounds(
    position: Option<&CFRetained<CFType>>,
    size: Option<&CFRetained<CFType>>,
) -> Result<Option<Bounds>> {
    let (Some(position), Some(size)) = (position, size) else {
        return Ok(None);
    };
    let position = position
        .clone()
        .downcast::<AXValue>()
        .map_err(|_| err("accessibility_type", "Position is not an AXValue"))?;
    let size = size
        .clone()
        .downcast::<AXValue>()
        .map_err(|_| err("accessibility_type", "Size is not an AXValue"))?;
    let mut point = CGPoint::ZERO;
    let mut extent = CGSize::ZERO;
    if !unsafe { position.value(AXValueType::CGPoint, NonNull::from(&mut point).cast()) }
        || !unsafe { size.value(AXValueType::CGSize, NonNull::from(&mut extent).cast()) }
    {
        return Err(err("accessibility_type", "Invalid geometry value"));
    }
    Ok(Some(Bounds {
        x: point.x,
        y: point.y,
        width: extent.width,
        height: extent.height,
    }))
}

/// Checks via `CGWindowListCopyWindowInfo` that no layer-0 on-screen window
/// stacked above `window` overlaps its bounding rectangle.
fn unobscured(window: &Window) -> Result<()> {
    let options =
        CGWindowListOption::OptionOnScreenAboveWindow | CGWindowListOption::ExcludeDesktopElements;
    let Some(list) = CGWindowListCopyWindowInfo(options, window.window_id as u32) else {
        return Ok(());
    };
    let array = typed_array(list);
    let key_layer = CFString::from_str("kCGWindowLayer");
    let key_bounds = CFString::from_str("kCGWindowBounds");
    let mut above = Vec::new();
    for item in array.iter() {
        let Ok(dict) = item.downcast::<CFDictionary>() else {
            continue;
        };
        let layer_ptr = unsafe { dict.value(std::ptr::from_ref::<CFString>(&*key_layer).cast()) };
        if let Some(layer_ptr) = NonNull::new(layer_ptr.cast_mut()) {
            let layer_ref: &CFType = unsafe { layer_ptr.cast::<CFType>().as_ref() };
            if let Ok(num) = layer_ref.downcast_ref::<CFNumber>() {
                let mut layer = 0i32;
                if num.as_i32().is_some_and(|v| {
                    layer = v;
                    true
                }) && layer != 0
                {
                    continue;
                }
            }
        }
        let bounds_ptr = unsafe { dict.value(std::ptr::from_ref::<CFString>(&*key_bounds).cast()) };
        if let Some(bounds_ptr) = NonNull::new(bounds_ptr.cast_mut()) {
            let bounds_dict: &CFDictionary = unsafe { bounds_ptr.cast::<CFDictionary>().as_ref() };
            let mut rect = CGRect::ZERO;
            if unsafe { CGRectMakeWithDictionaryRepresentation(Some(bounds_dict), &mut rect) } {
                above.push(Bounds {
                    x: rect.origin.x,
                    y: rect.origin.y,
                    width: rect.size.width,
                    height: rect.size.height,
                });
            }
        }
    }
    check_window_unobscured(window.bounds, &above)
}

fn bounds(element: &AXUIElement) -> Result<Option<Bounds>> {
    let (Some(position), Some(size)) = (attr(element, "AXPosition")?, attr(element, "AXSize")?)
    else {
        return Ok(None);
    };
    let position = position
        .downcast::<AXValue>()
        .map_err(|_| err("accessibility_type", "Position is not an AXValue"))?;
    let size = size
        .downcast::<AXValue>()
        .map_err(|_| err("accessibility_type", "Size is not an AXValue"))?;
    let mut point = CGPoint::ZERO;
    let mut extent = CGSize::ZERO;
    // Pointers have the exact layouts specified by the requested AXValue types.
    if !unsafe { position.value(AXValueType::CGPoint, NonNull::from(&mut point).cast()) }
        || !unsafe { size.value(AXValueType::CGSize, NonNull::from(&mut extent).cast()) }
    {
        return Err(err("accessibility_type", "Invalid geometry value"));
    }
    Ok(Some(Bounds {
        x: point.x,
        y: point.y,
        width: extent.width,
        height: extent.height,
    }))
}
fn application(pid: u32) -> Result<CFRetained<AXUIElement>> {
    if pid == 0 || pid > i32::MAX as u32 {
        return Err(err("invalid_pid", "Invalid application process identifier"));
    }
    if !unsafe { AXIsProcessTrusted() } {
        return Err(err(
            "accessibility_permission",
            "Accessibility permission is not granted to the native helper",
        ));
    }
    let app = unsafe { AXUIElement::new_application(pid as i32) };
    let status = unsafe { app.set_messaging_timeout(0.75) };
    if status != AXError::Success {
        return Err(err(
            "accessibility_timeout",
            "Could not bound accessibility messaging timeout",
        ));
    }
    Ok(app)
}
fn process_identity(pid: u32) -> Result<String> {
    if pid == 0 || pid > i32::MAX as u32 {
        return Err(err("invalid_pid", "Invalid process identifier"));
    }
    // libproc's fixed-size structure is checked before assuming initialization.
    // Unlike NSRunningApplication.launchDate, this also identifies directly
    // launched Rust GUI executables that do not have a LaunchServices date.
    let mut info = std::mem::MaybeUninit::<libc::proc_bsdinfo>::uninit();
    let size = std::mem::size_of::<libc::proc_bsdinfo>();
    let count = unsafe {
        libc::proc_pidinfo(
            pid as i32,
            libc::PROC_PIDTBSDINFO,
            0,
            info.as_mut_ptr().cast(),
            size as i32,
        )
    };
    if count != size as i32 {
        return Err(err(
            "identity_unavailable",
            "Kernel process start time is unavailable",
        ));
    }
    let info = unsafe { info.assume_init() };
    let mut path = vec![0u8; libc::PROC_PIDPATHINFO_MAXSIZE as usize];
    let length =
        unsafe { libc::proc_pidpath(pid as i32, path.as_mut_ptr().cast(), path.len() as u32) };
    if length <= 0 {
        return Err(err(
            "identity_unavailable",
            "Kernel executable path is unavailable",
        ));
    }
    let end = path.iter().position(|b| *b == 0).unwrap_or(length as usize);
    let path = std::str::from_utf8(&path[..end])
        .map_err(|_| err("identity_unavailable", "Executable path is not UTF-8"))?;
    Ok(format!(
        "{pid}:{}:{}:{path}",
        info.pbi_start_tvsec, info.pbi_start_tvusec
    ))
}

/// ScreenCaptureKit enumerates metadata, then captures precisely the selected
/// window. No display-wide image or temporary image file is created.
fn capture(attach: &Attach, take_image: bool) -> Result<(Window, Option<Screenshot>)> {
    if !CGPreflightScreenCaptureAccess() {
        return Err(err(
            "capture_permission",
            "Screen Recording permission is not granted to the native helper",
        ));
    }
    let pid = attach.pid;
    let requested = attach.window_id;
    let identity = process_identity(pid)?;
    let (tx, rx) = mpsc::sync_channel(1);
    let block = RcBlock::new(
        move |content: *mut SCShareableContent, error: *mut NSError| {
            let result = (|| -> Result<()> {
                if !error.is_null() {
                    return Err(err(
                        "capture_unavailable",
                        "ScreenCaptureKit could not enumerate shareable windows",
                    ));
                }
                let content = unsafe { content.as_ref() }.ok_or_else(|| {
                    err(
                        "capture_unavailable",
                        "ScreenCaptureKit returned no content",
                    )
                })?;
                let windows = unsafe { content.windows() };
                let candidates: Vec<_> = windows
                    .iter()
                    .filter(|w| unsafe {
                        w.owningApplication()
                            .is_some_and(|a| a.processID() == pid as i32)
                            && w.windowLayer() == 0
                            && w.isOnScreen()
                            && requested.is_none_or(|id| u64::from(w.windowID()) == id)
                    })
                    .collect();
                if candidates.len() != 1 {
                    return Err(err(
                        if candidates.is_empty() {
                            "window_missing"
                        } else {
                            "window_ambiguous"
                        },
                        "An exact visible application window is required",
                    ));
                }
                let selected = &candidates[0];
                let frame = unsafe { selected.frame() };
                let filter = unsafe {
                    SCContentFilter::initWithDesktopIndependentWindow(
                        SCContentFilter::alloc(),
                        selected,
                    )
                };
                let scale = unsafe { filter.pointPixelScale() } as f64;
                let window = Window {
                    pid,
                    window_id: u64::from(unsafe { selected.windowID() }),
                    title: unsafe { selected.title() }.map_or_else(String::new, |s| s.to_string()),
                    process_identity: identity.clone(),
                    bounds: Bounds {
                        x: frame.origin.x,
                        y: frame.origin.y,
                        width: frame.size.width,
                        height: frame.size.height,
                    },
                    foreground: false,
                    scale,
                };
                if !window.bounds.valid() || !scale.is_finite() || scale <= 0.0 {
                    return Err(err(
                        "geometry_invalid",
                        "Invalid window dimensions or scale",
                    ));
                }
                if !take_image {
                    tx.send(Ok((window, None)))
                        .map_err(|_| err("cancelled", "Capture receiver closed"))?;
                    return Ok(());
                }
                let width = (frame.size.width * scale).ceil() as usize;
                let height = (frame.size.height * scale).ceil() as usize;
                if width
                    .checked_mul(height)
                    .is_none_or(|n| n > MAX_IMAGE_PIXELS)
                {
                    return Err(err(
                        "image_limit",
                        "Window screenshot exceeds the pixel limit",
                    ));
                }
                let config = unsafe { SCStreamConfiguration::new() };
                unsafe {
                    config.setWidth(width);
                    config.setHeight(height);
                    config.setShowsCursor(false);
                    config.setIgnoreShadowsSingleWindow(true);
                }
                let image_tx = tx.clone();
                let image_block = RcBlock::new(move |image: *mut CGImage, error: *mut NSError| {
                    let result = (|| -> Result<(Window, Option<Screenshot>)> {
                        if !error.is_null() {
                            return Err(err(
                                "capture_failed",
                                "ScreenCaptureKit could not capture the selected window",
                            ));
                        }
                        let image = unsafe { image.as_ref() }
                            .ok_or_else(|| err("capture_failed", "Capture returned no image"))?;
                        let rep =
                            NSBitmapImageRep::initWithCGImage(NSBitmapImageRep::alloc(), image);
                        let data = unsafe {
                            rep.representationUsingType_properties(
                                NSBitmapImageFileType::PNG,
                                &NSDictionary::new(),
                            )
                        }
                        .ok_or_else(|| err("image_encoding", "PNG encoding failed"))?;
                        let bytes = unsafe { data.as_bytes_unchecked() };
                        if bytes.len() > 12 * 1024 * 1024 {
                            return Err(err(
                                "image_limit",
                                "Encoded window screenshot exceeds the byte limit",
                            ));
                        }
                        Ok((
                            window.clone(),
                            Some(Screenshot {
                                mime_type: "image/png".into(),
                                base64: STANDARD.encode(bytes),
                                width: width as u32,
                                height: height as u32,
                            }),
                        ))
                    })();
                    let _closed = image_tx.send(result);
                });
                unsafe {
                    SCScreenshotManager::captureImageWithFilter_configuration_completionHandler(
                        &filter,
                        &config,
                        Some(&image_block),
                    );
                }
                Ok(())
            })();
            if let Err(error) = result {
                let _closed = tx.send(Err(error));
            }
        },
    );
    unsafe {
        SCShareableContent::getShareableContentExcludingDesktopWindows_onScreenWindowsOnly_completionHandler(true,true,&block);
    }
    rx.recv_timeout(Duration::from_secs(8))
        .map_err(|_| err("capture_timeout", "ScreenCaptureKit deadline exceeded"))?
}

fn matching_ax_window(app: &AXUIElement, window: &Window) -> Result<CFRetained<AXUIElement>> {
    let mut found = Vec::new();
    for ax in children(app, "AXWindows")? {
        if string_attr(&ax, "AXTitle")?.as_deref() == Some(&window.title)
            && bounds(&ax)?.is_some_and(|b| b.near(window.bounds, 2.0))
        {
            found.push(ax);
        }
    }
    if found.len() != 1 {
        return Err(err(
            "window_ambiguous",
            "The capture window cannot be uniquely associated with its accessibility window",
        ));
    }
    Ok(found.remove(0))
}
/// Stage Manager may expose a thumbnail frame for an inactive window. During
/// explicit admission focus only, correlate by unique exact title within the
/// already unique PID/window candidate, then recapture and require full geometry.
fn focus_window(window: &Window, admission: bool) -> Result<Window> {
    if process_identity(window.pid)? != window.process_identity {
        return Err(err("process_changed", "Application process changed"));
    }
    let app = application(window.pid)?;
    let root = if admission {
        let mut candidates = Vec::new();
        for ax in children(&app, "AXWindows")? {
            if string_attr(&ax, "AXTitle")?.as_deref() == Some(&window.title) {
                candidates.push(ax);
            }
        }
        if candidates.len() != 1 {
            return Err(err(
                "window_ambiguous",
                "Admission requires a unique exact accessibility window title",
            ));
        }
        candidates.remove(0)
    } else {
        matching_ax_window(&app, window)?
    };
    let running = NSRunningApplication::runningApplicationWithProcessIdentifier(window.pid as i32)
        .ok_or_else(|| err("application_missing", "Application no longer exists"))?;
    #[allow(deprecated)]
    if !running.activateWithOptions(NSApplicationActivationOptions::ActivateIgnoringOtherApps) {
        return Err(err(
            "foreground_denied",
            "macOS declined application activation",
        ));
    }
    if unsafe { root.perform_action(&CFString::from_str("AXRaise")) } != AXError::Success {
        return Err(err(
            "foreground_denied",
            "macOS declined raising the attached window",
        )
        .uncertain());
    }
    let mut prior: Option<Bounds> = None;
    let mut consecutive = 0;
    for _ in 0..25 {
        let (mut fresh, _) = capture(
            &Attach {
                pid: window.pid,
                window_id: Some(window.window_id),
                focus: false,
                read_only_targets: vec![],
                protected_regions: vec![],
            },
            false,
        )?;
        if fresh.process_identity != window.process_identity || fresh.title != window.title {
            return Err(err(
                "window_changed",
                "Window identity changed during focus",
            ));
        }
        if exact_foreground(&app, &fresh)? {
            matching_ax_window(&app, &fresh)?;
            if prior.is_some_and(|b| b.near(fresh.bounds, 0.0)) {
                consecutive += 1;
            } else {
                consecutive = 1;
            }
            prior = Some(fresh.bounds);
            if consecutive >= 3 {
                fresh.foreground = true;
                return Ok(fresh);
            }
        } else {
            prior = None;
            consecutive = 0;
        }
        std::thread::sleep(Duration::from_millis(50));
    }
    Err(err(
        "foreground_denied",
        "Exact window activation did not settle before deadline",
    ))
}
fn exact_foreground(app: &AXUIElement, window: &Window) -> Result<bool> {
    let front = NSWorkspace::sharedWorkspace().frontmostApplication();
    if front.is_none_or(|a| a.processIdentifier() != window.pid as i32) {
        return Ok(false);
    }
    let Some(focused) = element_attr(app, "AXFocusedWindow")? else {
        return Ok(false);
    };
    Ok(
        string_attr(&focused, "AXTitle")?.as_deref() == Some(&window.title)
            && bounds(&focused)?.is_some_and(|b| b.near(window.bounds, 2.0)),
    )
}
fn describe(
    element: &AXUIElement,
    path: Vec<u32>,
    id: String,
    parent: Option<String>,
) -> Result<Node> {
    // Batch all non-value metadata attributes in a single AX IPC round-trip.
    // AXValue is intentionally excluded from the batch so password fields are
    // NEVER read before the AXSecureTextField guard runs.
    let batched = batch_attrs(
        element,
        &[
            "AXRole",
            "AXSubrole",
            "AXTitle",
            "AXDescription",
            "AXIdentifier",
            "AXEnabled",
            "AXPosition",
            "AXSize",
        ],
    )?;
    let raw_role = cf_string(batched[0].as_ref())?.unwrap_or_default();
    let subrole = cf_string(batched[1].as_ref())?;
    let password = is_secure_text_field(&raw_role, subrole.as_deref());
    let mut name = cf_string(batched[2].as_ref())?.filter(|s| !s.is_empty());
    if name.is_none() {
        name = cf_string(batched[3].as_ref())?.filter(|s| !s.is_empty());
    }
    if name.is_none()
        && let Some(label) = element_attr(element, "AXTitleUIElement")?
    {
        name = string_attr(&label, "AXValue")?.or(string_attr(&label, "AXTitle")?);
    }
    let text_role = matches!(
        raw_role.as_str(),
        "AXTextField" | "AXTextArea" | "AXSecureTextField"
    );
    let mut settable = 0u8;
    let settable_status = unsafe {
        element.is_attribute_settable(&CFString::from_str("AXValue"), NonNull::from(&mut settable))
    };
    let editable = text_role && settable_status == AXError::Success && settable != 0;
    let mut actions = Vec::new();
    let mut raw_actions = std::ptr::null();
    let action_status = unsafe { element.copy_action_names(NonNull::from(&mut raw_actions)) };
    if action_status == AXError::Success {
        if let Some(raw) = NonNull::new(raw_actions.cast_mut()) {
            let array = typed_array(unsafe { CFRetained::from_raw(raw) });
            for action in array.iter() {
                let name = action
                    .downcast::<CFString>()
                    .map_err(|_| err("accessibility_type", "Expected action name"))?
                    .to_string();
                if name == "AXPress" {
                    actions.push("press".into());
                }
            }
        }
    } else if action_status != AXError::NotImplemented
        && action_status != AXError::ActionUnsupported
    {
        return Err(err(
            "accessibility_read",
            "Could not read target action names",
        ));
    }
    if editable {
        actions.extend(["set_value".into(), "type_text".into()]);
    }
    // Enforce password-never-read guard: AXValue is never requested for AXSecureTextField.
    let value = if should_read_ax_value(&raw_role, subrole.as_deref()) {
        string_attr(element, "AXValue")?
    } else {
        None
    };
    Ok(Node {
        id,
        role: normalized_role(&raw_role),
        name: name.unwrap_or_default(),
        value,
        identifier: cf_string(batched[4].as_ref())?,
        parent,
        bounds: cf_bounds(batched[6].as_ref(), batched[7].as_ref())?,
        enabled: cf_bool(batched[5].as_ref())?.unwrap_or(false),
        editable,
        actions,
        native_path: path,
        source: None,
        password,
    })
}
fn walk(
    element: &AXUIElement,
    path: Vec<u32>,
    parent: Option<String>,
    nodes: &mut Vec<Node>,
    complete: &mut bool,
) -> Result<()> {
    if nodes.len() >= MAX_NODES || path.len() > MAX_DEPTH {
        *complete = false;
        return Ok(());
    }
    let id = format!("n{}", nodes.len());
    nodes.push(describe(element, path.clone(), id.clone(), parent)?);
    for (index, child) in children(element, "AXChildren")?.into_iter().enumerate() {
        let mut child_path = path.clone();
        child_path.push(index as u32);
        walk(&child, child_path, Some(id.clone()), nodes, complete)?;
        if !*complete {
            break;
        }
    }
    Ok(())
}
fn tree(window: &Window) -> Result<(CFRetained<AXUIElement>, Vec<Node>, bool, bool)> {
    if process_identity(window.pid)? != window.process_identity {
        return Err(err(
            "process_changed",
            "Application process identity changed",
        ));
    }
    let app = application(window.pid)?;
    let root = matching_ax_window(&app, window)?;
    let foreground = exact_foreground(&app, window)?;
    let mut nodes = Vec::new();
    let mut complete = true;
    walk(&root, Vec::new(), None, &mut nodes, &mut complete)?;
    Ok((root, nodes, complete, foreground))
}
/// The live reads behind desktop_core's observe and attach-settle flows. The
/// order of the reads, and so the bracketing the masking depends on, is owned
/// by `desktop_core::capture_flow`; this only performs one read at a time.
struct LiveSource {
    pid: u32,
    window_id: u64,
}
impl LiveSource {
    fn attach(&self, window_id: Option<u64>) -> Attach {
        Attach {
            pid: self.pid,
            window_id,
            read_only_targets: vec![],
            focus: false,
            protected_regions: vec![],
        }
    }
}
impl CaptureSource for LiveSource {
    fn window(&mut self) -> Result<Window> {
        capture(&self.attach(Some(self.window_id)), false).map(|(window, _)| window)
    }
    fn tree(&mut self, window: &Window) -> Result<TreeRead> {
        let (_, nodes, complete, foreground) = tree(window)?;
        Ok(TreeRead {
            nodes,
            complete,
            foreground,
        })
    }
    fn image(&mut self, window: &Window) -> Result<(Window, Screenshot)> {
        unobscured(window)?;
        let (captured, image) = capture(&self.attach(Some(window.window_id)), true)?;
        let image = image.ok_or_else(|| err("capture_failed", "Missing screenshot"))?;
        Ok((captured, image))
    }
    fn now_ms(&self) -> u64 {
        now_ms()
    }
    fn pause_ms(&mut self, ms: u64) {
        std::thread::sleep(Duration::from_millis(ms));
    }
}

/// Attach waits for the target's tree to hold still: two walks 150 ms apart
/// must be equal. An attempt can run past three seconds (the deadline is checked
/// after a pause and a walk) and the broker allows its helper twelve. The host
/// (computer.AttachFocusedReady) starts attempts for ten seconds, retrying
/// `accessibility_pending`, and lets the attempt in flight at that point finish,
/// so a slow attempt ends as an answer rather than a cancelled attach.
const ATTACH_SETTLE: SettlePolicy = SettlePolicy {
    interval_ms: 150,
    deadline_ms: 3_000,
};

fn current_window(expected: &Window) -> Result<Window> {
    let (window, _) = capture(
        &Attach {
            pid: expected.pid,
            window_id: Some(expected.window_id),
            read_only_targets: vec![],
            focus: false,
            protected_regions: vec![],
        },
        false,
    )?;
    if window.process_identity != expected.process_identity
        || !window.bounds.near(expected.bounds, 1.0)
        || window.title != expected.title
    {
        return Err(DesktopError::new(
            "window_changed",
            format!(
                "Window identity or geometry changed; observe again (previous bounds {:?}; current bounds {:?})",
                expected.bounds, window.bounds
            ),
        ));
    }
    Ok(window)
}
fn visual_recipient(root: &AXUIElement, window: &Window, x: f64, y: f64) -> Result<()> {
    let app = application(window.pid)?;
    if !exact_foreground(&app, window)? {
        return Err(err(
            "foreground_mismatch",
            "Visual input requires the exact attached foreground window",
        ));
    }
    let mut raw = std::ptr::null();
    let system = unsafe { AXUIElement::new_system_wide() };
    if unsafe { system.copy_element_at_position(x as f32, y as f32, NonNull::from(&mut raw)) }
        != AXError::Success
    {
        return Err(err(
            "hit_test_unknown",
            "Visual input recipient could not be established",
        ));
    }
    let hit = NonNull::new(raw.cast_mut())
        .map(|p| unsafe { CFRetained::from_raw(p) })
        .ok_or_else(|| {
            err(
                "hit_test_unknown",
                "Visual input hit test returned no recipient",
            )
        })?;
    let mut pid = 0;
    if unsafe { hit.pid(NonNull::from(&mut pid)) } != AXError::Success || pid != window.pid as i32 {
        return Err(err(
            "target_occluded",
            "Visual click would reach another application",
        ));
    }
    if &*hit != root && element_attr(&hit, "AXWindow")?.as_deref() != Some(root) {
        return Err(err(
            "target_occluded",
            "Visual click would reach another window",
        ));
    }
    Ok(())
}

fn visual_act(
    window: &Window,
    visual: &VisualMatch,
    anchor: &VisualAnchor,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
) -> Result<Receipt> {
    input_guard::check(expected_input)?;
    let fresh = current_window(window)?;
    if !fresh.bounds.near(window.bounds, 0.0) || fresh.scale != window.scale {
        return Err(err("window_changed", "Visual window geometry changed"));
    }
    let (captured, image) = capture(
        &Attach {
            pid: window.pid,
            window_id: Some(window.window_id),
            focus: false,
            read_only_targets: vec![],
            protected_regions: vec![],
        },
        true,
    )?;
    if captured.process_identity != fresh.process_identity
        || !captured.bounds.near(fresh.bounds, 0.0)
        || captured.scale != fresh.scale
    {
        return Err(err(
            "window_changed",
            "Window changed during visual capture",
        ));
    }
    let (root, nodes, complete, foreground) = tree(&captured)?;
    if !complete || !foreground {
        return Err(err(
            "foreground_mismatch",
            "Visual action requires a complete observation of the foreground window",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let image = image.ok_or_else(|| {
        err(
            "capture_failed",
            "Visual revalidation requires scoped pixels",
        )
    })?;
    let (x, y) = revalidate_visual(&captured, &image, anchor, visual, action)?;
    visual_recipient(&root, &captured, x, y)?;
    let mut input = Enigo::new(&Settings {
        open_prompt_to_get_permissions: false,
        independent_of_keyboard_state: true,
        ..Settings::default()
    })
    .map_err(|e| DesktopError::new("input_unavailable", e.to_string()))?;
    let dispatched_at_ms = now_ms();
    input_guard::check(expected_input)?;
    input
        .move_mouse(x as i32, y as i32, Coordinate::Abs)
        .map_err(|e| DesktopError::new("input_failed", e.to_string()).uncertain())?;
    // Movement can trigger hover UI. Recheck the actual window recipient before
    // pressing; any failure after movement is explicitly uncertain delivery.
    let (after_move, image) = capture(
        &Attach {
            pid: window.pid,
            window_id: Some(window.window_id),
            focus: false,
            read_only_targets: vec![],
            protected_regions: vec![],
        },
        true,
    )
    .map_err(DesktopError::uncertain)?;
    let image =
        image.ok_or_else(|| err("capture_failed", "Post-movement frame missing").uncertain())?;
    revalidate_visual(&after_move, &image, anchor, visual, action)
        .map_err(DesktopError::uncertain)?;
    visual_recipient(&root, &after_move, x, y).map_err(DesktopError::uncertain)?;
    input_guard::check(expected_input).map_err(DesktopError::uncertain)?;
    input
        .button(Button::Left, Direction::Click)
        .map_err(|e| DesktopError::new("input_failed", e.to_string()).uncertain())?;
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms,
        verified: false,
        // Coordinate-addressed clicks refuse every counter change, motion
        // included, so a receipt from this path never reports motion.
        pointer_motion: false,
    })
}

fn act(
    window: &Window,
    expected: &Node,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
) -> Result<Receipt> {
    // Element-addressed AX actions do not depend on where the pointer is, so
    // bare motion is recorded and the target revalidated below instead of
    // aborting. Anything that could commit a change is still refused here, and
    // the coordinate-addressed kinds re-check strictly at their own dispatch.
    let mut pointer_motion =
        input_guard::check_semantic(expected_input)? == input_guard::Interference::PointerMotion;
    action.validate()?;
    let fresh = current_window(window)?;
    let (root, nodes, complete, foreground) = tree(&fresh)?;
    if expected.source.as_deref() == Some(OCR_TEXT_SOURCE) {
        if !matches!(action.kind, ActionKind::Click) {
            return Err(err(
                "unsupported_action",
                "OCR-synthesized targets only support click actions",
            ));
        }
        if !foreground {
            return Err(err(
                "foreground_mismatch",
                "OCR click requires the exact attached foreground window",
            ));
        }
        unobscured(&fresh)?;
        if ax_state_fingerprint(&nodes)? != expected_state {
            return Err(err(
                "state_changed",
                "Window state changed before OCR click",
            ));
        }
        let bounds = expected.bounds.filter(|b| b.valid()).ok_or_else(|| {
            err(
                "geometry_unavailable",
                "OCR click requires valid target bounds",
            )
        })?;
        let x = action.x.unwrap_or(bounds.x + bounds.width / 2.0);
        let y = action.y.unwrap_or(bounds.y + bounds.height / 2.0);
        if !bounds.contains(x, y) || !fresh.bounds.contains(x, y) {
            return Err(err(
                "outside_target",
                "Input point must lie inside the OCR target and attached window",
            ));
        }
        visual_recipient(&root, &fresh, x, y)?;
        let mut input = Enigo::new(&Settings {
            open_prompt_to_get_permissions: false,
            independent_of_keyboard_state: true,
            ..Settings::default()
        })
        .map_err(|e| DesktopError::new("input_unavailable", e.to_string()))?;
        let dispatch = now_ms();
        input_guard::check(expected_input)?;
        input
            .move_mouse(x.round() as i32, y.round() as i32, Coordinate::Abs)
            .map_err(|e| DesktopError::new("input_failed", e.to_string()).uncertain())?;
        input_guard::check(expected_input).map_err(DesktopError::uncertain)?;
        input
            .button(Button::Left, Direction::Click)
            .map_err(|e| DesktopError::new("input_failed", e.to_string()).uncertain())?;
        return Ok(Receipt {
            action_id: action.action_id.clone(),
            delivery: Delivery::Sent,
            dispatched_at_ms: dispatch,
            verified: false,
            pointer_motion: false,
        });
    }
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Cannot act on an incomplete accessibility tree",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let actual = nodes
        .iter()
        .find(|n| n.native_path == expected.native_path)
        .ok_or_else(|| err("target_missing", "Target path no longer exists"))?;
    if !same_target(expected, actual) {
        return Err(err(
            "target_changed",
            "Target identity, state, or geometry changed",
        ));
    }
    let mut element = root;
    for index in &expected.native_path {
        element = children(&element, "AXChildren")?
            .into_iter()
            .nth(*index as usize)
            .ok_or_else(|| err("target_missing", "Target disappeared during resolution"))?;
    }
    // A second direct read closes the traversal-to-action gap as far as AX allows.
    let final_node = describe(
        &element,
        expected.native_path.clone(),
        expected.id.clone(),
        expected.parent.clone(),
    )?;
    if !same_target(expected, &final_node) {
        return Err(err(
            "target_changed",
            "Target changed during action preparation",
        ));
    }
    let dispatch = now_ms();
    match action.kind {
        ActionKind::Press => {
            pointer_motion |= input_guard::check_semantic(expected_input)?
                == input_guard::Interference::PointerMotion;
            let status = unsafe { element.perform_action(&CFString::from_str("AXPress")) };
            if status != AXError::Success {
                return Err(DesktopError::new(
                    "action_failed",
                    format!("AXPress returned {}", status.0),
                )
                .uncertain());
            }
        }
        ActionKind::SetValue => {
            if !actual.editable {
                return Err(err("not_editable", "Target is not an editable field"));
            }
            let text = CFString::from_str(
                action
                    .text
                    .as_deref()
                    .ok_or_else(|| err("invalid_action", "Text required"))?,
            );
            let status = unsafe {
                pointer_motion |= input_guard::check_semantic(expected_input)?
                    == input_guard::Interference::PointerMotion;
                element.set_attribute_value(&CFString::from_str("AXValue"), text.as_ref())
            };
            if status != AXError::Success {
                return Err(DesktopError::new(
                    "action_failed",
                    format!("AXValue write returned {}", status.0),
                )
                .uncertain());
            }
        }
        ActionKind::TypeText | ActionKind::Click | ActionKind::Scroll => {
            if !foreground {
                return Err(err(
                    "foreground_mismatch",
                    "Physical input requires the exact target window in the foreground",
                ));
            }
            let bounds = actual.bounds.filter(|b| b.valid()).ok_or_else(|| {
                err(
                    "geometry_unavailable",
                    "Physical input requires target bounds",
                )
            })?;
            let x = action.x.unwrap_or(bounds.x + bounds.width / 2.0);
            let y = action.y.unwrap_or(bounds.y + bounds.height / 2.0);
            if !bounds.contains(x, y) || !window.bounds.contains(x, y) {
                return Err(err(
                    "outside_target",
                    "Input point must lie inside the target and attached window",
                ));
            }
            let mut hit = std::ptr::null();
            let system = unsafe { AXUIElement::new_system_wide() };
            let status = unsafe {
                system.copy_element_at_position(x as f32, y as f32, NonNull::from(&mut hit))
            };
            if status != AXError::Success {
                return Err(err(
                    "hit_test_unknown",
                    "Could not establish input recipient",
                ));
            }
            let hit = NonNull::new(hit.cast_mut())
                .map(|p| unsafe { CFRetained::from_raw(p) })
                .ok_or_else(|| err("hit_test_unknown", "No hit-test recipient"))?;
            if hit != element {
                return Err(err(
                    "target_occluded",
                    "Physical input would reach another element",
                ));
            }
            let settings = Settings {
                open_prompt_to_get_permissions: false,
                independent_of_keyboard_state: true,
                ..Settings::default()
            };
            let mut input = Enigo::new(&settings)
                .map_err(|e| DesktopError::new("input_unavailable", e.to_string()))?;
            match action.kind {
                ActionKind::TypeText => {
                    let focused = bool_attr(&element, "AXFocused")?.unwrap_or(false);
                    if !focused {
                        return Err(err(
                            "focus_required",
                            "Typing requires the target field already focused",
                        ));
                    }
                    input_guard::check(expected_input)?;
                    input
                        .text(
                            action
                                .text
                                .as_deref()
                                .ok_or_else(|| err("invalid_action", "Text required"))?,
                        )
                        .map_err(|e| {
                            DesktopError::new("input_failed", e.to_string()).uncertain()
                        })?;
                }
                ActionKind::Click => {
                    input_guard::check(expected_input)?;
                    input
                        .move_mouse(x.round() as i32, y.round() as i32, Coordinate::Abs)
                        .map_err(|e| {
                            DesktopError::new("input_failed", e.to_string()).uncertain()
                        })?;
                    input_guard::check(expected_input).map_err(DesktopError::uncertain)?;
                    input.button(Button::Left, Direction::Click).map_err(|e| {
                        DesktopError::new("input_failed", e.to_string()).uncertain()
                    })?;
                }
                ActionKind::Scroll => {
                    input_guard::check(expected_input)?;
                    input
                        .move_mouse(x.round() as i32, y.round() as i32, Coordinate::Abs)
                        .map_err(|e| {
                            DesktopError::new("input_failed", e.to_string()).uncertain()
                        })?;
                    input_guard::check(expected_input).map_err(DesktopError::uncertain)?;
                    input
                        .scroll(action.scroll_y.unwrap_or(0), Axis::Vertical)
                        .map_err(|e| {
                            DesktopError::new("input_failed", e.to_string()).uncertain()
                        })?;
                }
                _ => unreachable!(),
            }
        }
    }
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms: dispatch,
        verified: false,
        pointer_motion,
    })
}

pub fn execute(request: WorkerRequest) -> Result<Value> {
    // A fresh CLI helper has no AppKit/WindowServer connection. ScreenCaptureKit
    // otherwise aborts inside CGS_REQUIRE_INIT instead of returning an error.
    // Prohibited activation initializes that connection without focusing us.
    let mtm = MainThreadMarker::new().ok_or_else(|| {
        err(
            "thread_invalid",
            "Native helper must execute on its main thread",
        )
    })?;
    let helper_application = NSApplication::sharedApplication(mtm);
    if helper_application.activationPolicy() != NSApplicationActivationPolicy::Prohibited
        && !helper_application.setActivationPolicy(NSApplicationActivationPolicy::Prohibited)
    {
        return Err(err(
            "appkit_initialization",
            "Cannot prohibit helper activation",
        ));
    }
    match request.op.as_str() {
        "probe" => Ok(
            json!({"protocol_version":1,"platform":"macos","architecture":std::env::consts::ARCH,"accessibility":{"state":if unsafe { AXIsProcessTrusted() } {"granted"} else {"denied"}},"screen_capture":{"state":if CGPreflightScreenCaptureAccess() {"granted"} else {"denied"},"backend":"screencapturekit","scope":"window"},"ocr":{"backend":"vision","state":if VisionOcrEngine::is_available() {"available"} else {"unavailable"}},"external_input":{"implementation":"bounded_hid_counter","hardware_qualification":"not_tested","synthetic_sources":"unclassified","continuous":false,"stored_data":"counters_only"},"qualification":"not_tested"}),
        ),
        "attach" => {
            let attach = request
                .attach
                .ok_or_else(|| err("invalid_request", "Attach payload required"))?;
            let (mut window, _) = capture(&attach, false)?;
            if attach.focus {
                window = focus_window(&window, true)?;
            }
            let app = application(window.pid)?;
            matching_ax_window(&app, &window)?;
            settle_attach(
                &mut LiveSource {
                    pid: window.pid,
                    window_id: window.window_id,
                },
                &window,
                ATTACH_SETTLE,
                attach.focus,
            )?;
            window.foreground = exact_foreground(&app, &window)?;
            serde_json::to_value(window)
                .map_err(|e| DesktopError::new("serialization", e.to_string()))
        }
        "focus" => {
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            serde_json::to_value(focus_window(&window, false)?)
                .map_err(|e| DesktopError::new("serialization", e.to_string()))
        }

        "observe" => {
            let input_stamp = input_guard::snapshot();
            // Accessibility semantics do not depend on pointer position, so bare
            // motion is recorded on the observation rather than refused.
            let mut pointer_motion = false;
            if let Some(expected) = request.expected_input.as_ref() {
                pointer_motion = input_guard::classify(expected, &input_stamp)?
                    == input_guard::Interference::PointerMotion;
            }
            let expected = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            // Change-gated delta observation: skips OBSERVE_SETTLE_MS and
            // ScreenCaptureKit when the batched AX fingerprint is unchanged.
            let delta = observe_delta(
                &mut LiveSource {
                    pid: expected.pid,
                    window_id: expected.window_id,
                },
                &expected.process_identity,
                request.previous_state.as_deref(),
                request.previous_window.as_ref(),
                request.previous_complete,
            )?;
            pointer_motion |= input_guard::check_semantic(&input_stamp)?
                == input_guard::Interference::PointerMotion;
            let observation = match delta {
                DeltaObservation::Unchanged {
                    window,
                    complete,
                    tree_at_ms,
                    captured_at_ms,
                } => Observation {
                    observation_id: String::new(),
                    epoch: 0,
                    captured_at_ms,
                    tree_at_ms,
                    window,
                    nodes: Vec::new(),
                    screenshot: Screenshot {
                        mime_type: String::new(),
                        base64: String::new(),
                        width: 0,
                        height: 0,
                    },
                    complete,
                    pointer_motion,
                    input_stamp: Some(input_stamp),
                    truncated_reason: if complete {
                        None
                    } else {
                        Some("node_or_depth_limit".into())
                    },
                    unchanged: true,
                    delta_from_observation_id: None,
                },
                DeltaObservation::Changed(mut bracketed) => {
                    let complete = bracketed.complete;
                    if should_run_ocr(&bracketed.nodes, complete) {
                        let ocr_nodes = run_ocr_fallback(
                            &VisionOcrEngine,
                            &bracketed.window,
                            &bracketed.screenshot,
                            &bracketed.nodes,
                            &request.protected_regions,
                        )?;
                        bracketed.nodes.extend(ocr_nodes);
                    }
                    Observation {
                        observation_id: String::new(),
                        epoch: 0,
                        captured_at_ms: bracketed.captured_at_ms,
                        tree_at_ms: bracketed.tree_at_ms,
                        window: bracketed.window,
                        nodes: bracketed.nodes,
                        screenshot: bracketed.screenshot,
                        complete,
                        pointer_motion,
                        input_stamp: Some(input_stamp),
                        truncated_reason: if complete {
                            None
                        } else {
                            Some("node_or_depth_limit".into())
                        },
                        unchanged: false,
                        delta_from_observation_id: None,
                    }
                }
            };
            serde_json::to_value(observation)
                .map_err(|e| DesktopError::new("serialization", e.to_string()))
        }
        "act" => {
            let expected_input = request.expected_input.ok_or_else(|| {
                err(
                    "input_guard_missing",
                    "Hardware admission baseline required",
                )
            })?;
            let window = request
                .window
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let target = request
                .target
                .ok_or_else(|| err("invalid_request", "Target required"))?;
            let action = request
                .action
                .ok_or_else(|| err("invalid_request", "Action required"))?;
            let expected_nodes = request
                .expected_nodes
                .ok_or_else(|| err("invalid_request", "Expected nodes required"))?;
            let expected_state = request
                .expected_state
                .ok_or_else(|| err("invalid_request", "Expected observation state required"))?;
            let receipt = match target {
                ResolvedTarget::Semantic { node } => act(
                    &window,
                    &node,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                )?,
                ResolvedTarget::Visual { visual } => visual_act(
                    &window,
                    &visual,
                    &request
                        .visual_anchor
                        .ok_or_else(|| err("invalid_request", "Visual anchor required"))?,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                )?,
            };
            serde_json::to_value(receipt)
                .map_err(|e| DesktopError::new("serialization", e.to_string()))
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn directly_launched_process_has_stable_kernel_identity() {
        let a = super::process_identity(std::process::id()).unwrap();
        let b = super::process_identity(std::process::id()).unwrap();
        assert_eq!(a, b);
        assert!(a.contains("desktop_macos"));
    }
}
