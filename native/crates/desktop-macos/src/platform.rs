//! macOS operations run only in a disposable helper process. All AX references are
//! retained locally, checked by CoreFoundation type ID, and dropped before exit.
use crate::{
    input_guard,
    ocr::VisionOcrEngine,
    policy,
    rules::{self, CharacterKey},
};
use base64::{Engine, engine::general_purpose::STANDARD};
use block2::RcBlock;
use desktop_core::{
    ATTACH_SETTLE, Action, ActionKind, Attach, Bounds, CaptureSource, Delivery, DesktopError,
    InputStamp, MAX_DEPTH, MAX_IMAGE_PIXELS, MAX_NODES, MAX_TEXT_BYTES, Node, NodeHandle, Receipt,
    ReceiptTimings, ResolvedTarget, Result, Screenshot, SessionMode, TreeRead, VisualAnchor,
    VisualMatch, Window, WorkerRequest, background_text, check_chord_scope, check_unobscured,
    chord_key, chord_recipient, elapsed_ms, err, now_ms, observe_requested, read_back,
    revalidate_visual, same_target, settle_attach, validate_state,
};
use enigo::{Axis, Button, Coordinate, Direction, Enigo, Key, Keyboard, Mouse, Settings};
use objc2::{AnyThread, MainThreadMarker};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationOptions, NSApplicationActivationPolicy,
    NSBitmapImageFileType, NSBitmapImageRep, NSRunningApplication, NSWorkspace,
};
use objc2_application_services::{
    AXCopyMultipleAttributeOptions, AXError, AXIsProcessTrusted, AXUIElement, AXValue, AXValueType,
};
use objc2_core_foundation::{
    CFArray, CFBoolean, CFDictionary, CFNumber, CFRetained, CFRunLoop, CFString, CFType, CGPoint,
    CGRect, CGSize, Type, kCFRunLoopDefaultMode,
};
use objc2_core_graphics::{
    CGImage, CGPreflightScreenCaptureAccess, CGRectMakeWithDictionaryRepresentation,
    CGWindowListCopyWindowInfo, CGWindowListOption, kCGWindowBounds, kCGWindowLayer,
};
use objc2_foundation::{NSDictionary, NSError};
use objc2_screen_capture_kit::{
    SCContentFilter, SCScreenshotManager, SCShareableContent, SCStreamConfiguration,
};
use serde_json::{Value, json};
use std::{
    ptr::NonNull,
    sync::mpsc,
    time::{Duration, Instant},
};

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
                                delta_rect: None,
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
                ..Attach::default()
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
    // AppKit refreshes the frontmost application only from the main run loop.
    // A pooled helper lives across operations and never runs one, so deliver
    // what is pending first; otherwise the answer of the first operation stays.
    CFRunLoop::run_in_mode(unsafe { kCFRunLoopDefaultMode }, 0.0, false);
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
fn normalized_role(role: &str, subrole: Option<&str>) -> String {
    match subrole {
        Some("AXTabButton") => return "tab".into(),
        Some("AXSwitch") => return "toggle".into(),
        _ => {}
    }
    match role {
        "AXButton" => "button",
        "AXTextField" | "AXTextArea" | "AXSecureTextField" => "text_field",
        "AXStaticText" => "text",
        "AXWindow" => "window",
        "AXCheckBox" => "checkbox",
        "AXRadioButton" => "radio",
        "AXSwitch" => "toggle",
        "AXComboBox" => "combo_box",
        "AXScrollArea" => "scroll_area",
        "AXTable" => "table",
        "AXRow" => "row",
        "AXMenuBar" => "menu_bar",
        "AXMenu" => "menu",
        "AXMenuItem" => "menu_item",
        "AXTabGroup" => "tab_list",
        _ => "group",
    }
    .into()
}
fn batch_attrs(element: &AXUIElement, names: &[&str]) -> Result<Vec<Option<CFRetained<CFType>>>> {
    let keys: Vec<CFRetained<CFString>> = names.iter().map(|n| CFString::from_str(n)).collect();
    let attr_array = CFArray::from_retained_objects(&keys);
    let mut raw = std::ptr::null();
    let status = unsafe {
        element.copy_multiple_attribute_values(
            attr_array.as_opaque(),
            AXCopyMultipleAttributeOptions::empty(),
            NonNull::from(&mut raw),
        )
    };
    if status != AXError::Success {
        return Err(DesktopError::new(
            "accessibility_read",
            format!(
                "AXUIElementCopyMultipleAttributeValues failed with AX error {}",
                status.0
            ),
        ));
    }
    let Some(ptr) = NonNull::new(raw.cast_mut()) else {
        return Err(err(
            "accessibility_read",
            "AXUIElementCopyMultipleAttributeValues returned no values",
        ));
    };
    let array = typed_array(unsafe { CFRetained::from_raw(ptr) });
    let mut out = Vec::with_capacity(names.len());
    for (item, name) in array.iter().zip(names) {
        // A value that could not be read is returned in place as an AXError.
        // Only "not there" may read as absent: a subrole lost to a timeout
        // would otherwise turn a password field into an ordinary one.
        if let Ok(ax_val) = item.clone().downcast::<AXValue>()
            && unsafe { ax_val.r#type() } == AXValueType::AXError
        {
            let mut status = AXError::Failure;
            let known =
                unsafe { ax_val.value(AXValueType::AXError, NonNull::from(&mut status).cast()) };
            if !known || (status != AXError::AttributeUnsupported && status != AXError::NoValue) {
                return Err(DesktopError::new(
                    "accessibility_read",
                    format!("{name} failed with AX error {}", status.0),
                ));
            }
            out.push(None);
            continue;
        }
        out.push(Some(item));
    }
    if out.len() != names.len() {
        return Err(err(
            "accessibility_read",
            "AXUIElementCopyMultipleAttributeValues returned too few values",
        ));
    }
    Ok(out)
}

fn cftype_to_string(value: Option<CFRetained<CFType>>) -> Result<Option<String>> {
    let Some(value) = value else {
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

fn cftype_to_bool(value: Option<CFRetained<CFType>>) -> Result<Option<bool>> {
    let Some(value) = value else {
        return Ok(None);
    };
    Ok(Some(
        value
            .downcast::<CFBoolean>()
            .map_err(|_| err("accessibility_type", "Expected a boolean attribute"))?
            .value(),
    ))
}

fn cftypes_to_bounds(
    position: Option<CFRetained<CFType>>,
    size: Option<CFRetained<CFType>>,
) -> Result<Option<Bounds>> {
    let (Some(position), Some(size)) = (position, size) else {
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

fn check_unoccluded(window: &Window, target_bounds: Bounds) -> Result<()> {
    let options =
        CGWindowListOption::OptionOnScreenAboveWindow | CGWindowListOption::ExcludeDesktopElements;
    let Some(list) = CGWindowListCopyWindowInfo(options, window.window_id as u32) else {
        return Err(err(
            "visibility_unknown",
            "Cannot establish window stacking order",
        ));
    };
    let array = typed_array(list);
    let mut above_bounds = Vec::new();
    for item in array.iter() {
        let Ok(dict) = item.downcast::<CFDictionary>() else {
            continue;
        };
        let layer_ptr =
            unsafe { dict.value(kCGWindowLayer as *const _ as *const std::ffi::c_void) };
        if !layer_ptr.is_null() {
            let layer_num = unsafe { &*(layer_ptr as *const CFNumber) };
            let mut layer: i32 = 0;
            if unsafe {
                layer_num.value(
                    objc2_core_foundation::CFNumberType::SInt32Type,
                    (&mut layer as *mut i32).cast(),
                )
            } && layer != 0
            {
                continue;
            }
        }
        let bounds_ptr =
            unsafe { dict.value(kCGWindowBounds as *const _ as *const std::ffi::c_void) };
        if bounds_ptr.is_null() {
            continue;
        }
        let bounds_dict = unsafe { &*(bounds_ptr as *const CFDictionary) };
        let mut rect = CGRect::ZERO;
        if unsafe { CGRectMakeWithDictionaryRepresentation(Some(bounds_dict), &mut rect) } {
            above_bounds.push(Bounds {
                x: rect.origin.x,
                y: rect.origin.y,
                width: rect.size.width,
                height: rect.size.height,
            });
        }
    }
    check_unobscured(target_bounds, above_bounds)
}

fn describe(
    element: &AXUIElement,
    path: Vec<u32>,
    id: String,
    parent: Option<String>,
) -> Result<Node> {
    // Batch all non-secret attributes in a single AX IPC call; AXValue is
    // deliberately excluded until AXSubrole confirms this is not AXSecureTextField.
    let mut values = batch_attrs(element, policy::BATCHED_AX_ATTRIBUTES)?;
    let raw_role = cftype_to_string(values[0].take())?.unwrap_or_default();
    let subrole = cftype_to_string(values[1].take())?;
    let mut name = cftype_to_string(values[2].take())?.filter(|s| !s.is_empty());
    if name.is_none() {
        name = cftype_to_string(values[3].take())?.filter(|s| !s.is_empty());
    }
    let identifier = cftype_to_string(values[4].take())?;
    let node_bounds = cftypes_to_bounds(values[5].take(), values[6].take())?;
    let enabled = cftype_to_bool(values[7].take())?.unwrap_or(false);
    let focused = cftype_to_bool(values[9].take())?.unwrap_or(false);
    let title_ui_element = values[8]
        .take()
        .map(|v| {
            v.downcast::<AXUIElement>()
                .map_err(|_| err("accessibility_type", "Expected an AX element"))
        })
        .transpose()?;
    if name.is_none()
        && let Some(label) = title_ui_element
    {
        name = string_attr(&label, "AXValue")?.or(string_attr(&label, "AXTitle")?);
    }
    let text_role =
        raw_role == "AXTextField" || raw_role == "AXTextArea" || raw_role == "AXSecureTextField";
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
    let value = if policy::should_read_macos_value(&raw_role, subrole.as_deref()) {
        string_attr(element, "AXValue")?
    } else {
        None
    };
    let toggle_state = if matches!(
        raw_role.as_str(),
        "AXCheckBox" | "AXRadioButton" | "AXSwitch"
    ) {
        // A boolean or, for a control with a third state, the number 0, 1 or 2.
        // Some toolkits write the same as text.
        attr(element, "AXValue")?.and_then(|v| {
            let v = match v.downcast::<CFString>() {
                Ok(text) => {
                    return policy::toggle_state_text(&text.to_string()).map(str::to_owned);
                }
                Err(v) => v,
            };
            let state = match v.downcast::<CFBoolean>() {
                Ok(on) => i32::from(on.value()),
                Err(v) => {
                    let mut state = -1;
                    let read = v.downcast::<CFNumber>().is_ok_and(|n| unsafe {
                        n.value(
                            objc2_core_foundation::CFNumberType::SInt32Type,
                            (&mut state as *mut i32).cast(),
                        )
                    });
                    if read { state } else { -1 }
                }
            };
            policy::toggle_state(state).map(str::to_owned)
        })
    } else {
        None
    };
    Ok(Node {
        id,
        role: normalized_role(&raw_role, subrole.as_deref()),
        name: name.unwrap_or_default(),
        value,
        identifier,
        parent,
        bounds: node_bounds,
        enabled,
        editable,
        actions,
        handle: NodeHandle::os_path(path),
        secure: policy::is_secure_text_field(&raw_role, subrole.as_deref()),
        source: None,
        toggle_state,
        focused,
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
            ..Attach::default()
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

fn current_window(expected: &Window) -> Result<Window> {
    let (window, _) = capture(
        &Attach {
            pid: expected.pid,
            window_id: Some(expected.window_id),
            ..Attach::default()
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

#[allow(clippy::too_many_arguments)]
fn visual_act(
    window: &Window,
    visual: &VisualMatch,
    anchor: &VisualAnchor,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
    mode: SessionMode,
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
            ..Attach::default()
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
    if !complete || (mode != SessionMode::DryRun && !foreground) {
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
    let (x, y) = revalidate_visual(&captured, &image, expected_nodes, anchor, visual, action)?;
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    check_unoccluded(&captured, visual.screen_bounds)?;
    visual_recipient(&root, &captured, x, y)?;
    let mut input = Enigo::new(&Settings {
        open_prompt_to_get_permissions: false,
        independent_of_keyboard_state: true,
        ..Settings::default()
    })
    .map_err(|e| DesktopError::new("input_unavailable", e.to_string()))?;
    let dispatched_at_ms = now_ms();
    let dispatch_started = Instant::now();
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
            ..Attach::default()
        },
        true,
    )
    .map_err(DesktopError::uncertain)?;
    let image =
        image.ok_or_else(|| err("capture_failed", "Post-movement frame missing").uncertain())?;
    revalidate_visual(&after_move, &image, expected_nodes, anchor, visual, action)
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
        input_stamp: None,
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
    })
}

/// Typing and scrolling through Accessibility alone; true when the pointer moved
/// meanwhile.
fn act_in_background(
    element: &AXUIElement,
    node: &Node,
    action: &Action,
    expected_input: &InputStamp,
) -> Result<bool> {
    let motion = || {
        Ok::<_, DesktopError>(
            input_guard::check_semantic(expected_input)?
                == input_guard::Interference::PointerMotion,
        )
    };
    match action.kind {
        ActionKind::TypeText => {
            if !node.editable || node.secure {
                return Err(err(
                    "foreground_mismatch",
                    "Background typing needs an editable field that is not a password",
                ));
            }
            let text = background_text(string_attr(element, "AXValue")?, action.text.as_deref())?;
            let moved = motion()?;
            let status = unsafe {
                element.set_attribute_value(
                    &CFString::from_str("AXValue"),
                    CFString::from_str(&text).as_ref(),
                )
            };
            if status != AXError::Success {
                return Err(DesktopError::new(
                    "action_failed",
                    format!("AXValue write returned {}", status.0),
                )
                .uncertain());
            }
            Ok(moved)
        }
        ActionKind::Scroll => {
            let moved = motion()?;
            scroll_in_background(element, action.scroll_y.unwrap_or(0))?;
            Ok(moved)
        }
        _ => Err(err(
            "foreground_mismatch",
            "A background session cannot use the pointer",
        )),
    }
}

/// Steps the vertical scroll bar of the nearest container that has one, or
/// scrolls the nearest one that can by a page. Positive is down, like the wheel.
fn scroll_in_background(element: &AXUIElement, lines: i32) -> Result<()> {
    if lines == 0 {
        return Err(err("invalid_action", "Scroll distance required"));
    }
    let (step, page) = rules::scroll_actions(lines);
    let (step, page) = (CFString::from_str(step), CFString::from_str(page));
    let mut cursor = Some(element.retain());
    for _ in 0..8 {
        let Some(current) = cursor else {
            break;
        };
        if let Some(bar) = element_attr(&current, "AXVerticalScrollBar")? {
            for done in 0..lines.unsigned_abs() {
                let status = unsafe { bar.perform_action(&step) };
                if status == AXError::Success {
                    continue;
                }
                let failed = err(
                    "action_failed",
                    format!("Scroll bar step returned {}", status.0),
                );
                // A bar at its end refuses further steps, as a wheel would do
                // nothing more.
                return if done == 0 {
                    Err(failed.uncertain())
                } else {
                    Ok(())
                };
            }
            return Ok(());
        }
        match unsafe { current.perform_action(&page) } {
            AXError::Success => return Ok(()),
            AXError::ActionUnsupported | AXError::NotImplemented => {}
            status => {
                return Err(err(
                    "action_failed",
                    format!("Page scroll returned {}", status.0),
                )
                .uncertain());
            }
        }
        cursor = element_attr(&current, "AXParent")?;
    }
    Err(err(
        "foreground_mismatch",
        "A background scroll needs an accessible scroll bar or page action",
    ))
}

#[allow(clippy::too_many_arguments)]
fn act(
    window: &Window,
    expected: &Node,
    action: &Action,
    expected_state: &str,
    expected_nodes: &[Node],
    expected_input: &InputStamp,
    mode: SessionMode,
) -> Result<Receipt> {
    // Element-addressed AX actions do not depend on where the pointer is, so
    // bare motion is recorded and the target revalidated below instead of
    // aborting. Anything that could commit a change is still refused here, and
    // the coordinate-addressed kinds re-check strictly at their own dispatch.
    let mut pointer_motion =
        input_guard::check_semantic(expected_input)? == input_guard::Interference::PointerMotion;
    action.validate()?;
    if matches!(action.kind, ActionKind::KeyChord) {
        check_chord_scope(
            action.modifiers.as_deref().unwrap_or_default(),
            chord_key(action.key.as_deref())?,
        )?;
    }
    let fresh = current_window(window)?;
    let (root, nodes, complete, foreground) = tree(&fresh)?;
    if !complete {
        return Err(err(
            "tree_incomplete",
            "Cannot act on an incomplete accessibility tree",
        ));
    }
    validate_state(expected_nodes, &nodes, expected_state)?;
    let expected_path = expected.handle.as_os_path().ok_or_else(|| {
        err(
            "invalid_target",
            "macOS desktop target requires an os_path handle",
        )
    })?;
    let actual = nodes
        .iter()
        .find(|n| n.handle == expected.handle)
        .ok_or_else(|| err("target_missing", "Target handle no longer exists"))?;
    if !same_target(expected, actual) {
        return Err(err(
            "target_changed",
            "Target identity, state, or geometry changed",
        ));
    }
    let mut element = root;
    for index in expected_path {
        element = children(&element, "AXChildren")?
            .into_iter()
            .nth(*index as usize)
            .ok_or_else(|| err("target_missing", "Target disappeared during resolution"))?;
    }
    // A second direct read closes the traversal-to-action gap as far as AX allows.
    let final_node = describe(
        &element,
        expected_path.to_vec(),
        expected.id.clone(),
        expected.parent.clone(),
    )?;
    if !same_target(expected, &final_node) {
        return Err(err(
            "target_changed",
            "Target changed during action preparation",
        ));
    }
    if mode == SessionMode::DryRun {
        return Ok(Receipt::dry_run(action));
    }
    let dispatch = now_ms();
    let dispatch_started = Instant::now();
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
        ActionKind::TypeText | ActionKind::Click | ActionKind::Scroll
            if mode == SessionMode::Background =>
        {
            pointer_motion |= act_in_background(&element, &final_node, action, expected_input)?;
        }
        ActionKind::DomQuery
        | ActionKind::DomWrite
        | ActionKind::DomReadback
        | ActionKind::DomFrameState => {
            return Err(err(
                "unsupported_action",
                "DOM actions require a browser DOM adapter",
            ));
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
            check_unoccluded(&fresh, bounds)?;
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
        ActionKind::RunCommand | ActionKind::RunScript | ActionKind::EvalBrowserScript => {
            return Err(err("invalid_action", "Scripts run in the sandbox only"));
        }
        ActionKind::KeyChord => {
            if mode == SessionMode::Background || !foreground {
                return Err(err(
                    "foreground_mismatch",
                    "A key chord requires the exact target window in the foreground",
                ));
            }
            let (key, shifted) = macos_enigo_key(chord_key(action.key.as_deref())?)?;
            let mut held = Vec::new();
            for m in action.modifiers.as_deref().unwrap_or_default() {
                held.push(macos_enigo_modifier(m)?);
            }
            if shifted && !held.contains(&Key::Shift) {
                held.push(Key::Shift);
            }
            let settings = Settings {
                open_prompt_to_get_permissions: false,
                independent_of_keyboard_state: true,
                ..Settings::default()
            };
            let mut input = Enigo::new(&settings)
                .map_err(|e| DesktopError::new("input_unavailable", e.to_string()))?;
            chord_recipient(actual, bool_attr(&element, "AXFocused")?.unwrap_or(false))?;
            input_guard::check(expected_input)?;
            let failed =
                |e: enigo::InputError| DesktopError::new("input_failed", e.to_string()).uncertain();
            let mut pressed = Vec::with_capacity(held.len());
            let mut result = Ok(());
            for m in held {
                // Released below even when the press reports a failure.
                pressed.push(m);
                result = input.key(m, Direction::Press).map_err(failed);
                if result.is_err() {
                    break;
                }
            }
            if result.is_ok() {
                result = input.key(key, Direction::Click).map_err(failed);
            }
            for m in pressed.into_iter().rev() {
                result = result.and(input.key(m, Direction::Release).map_err(failed));
            }
            result?;
        }
    }
    Ok(Receipt {
        action_id: action.action_id.clone(),
        delivery: Delivery::Sent,
        dispatched_at_ms: dispatch,
        verified: false,
        pointer_motion,
        input_stamp: None,
        script_result: None,
        timings: ReceiptTimings::dispatched(dispatch_started),
        readback: None,
    })
}

pub fn execute(request: WorkerRequest) -> Result<Value> {
    // One pool per operation: the helper process outlives the operation, so
    // autoreleased images and trees would otherwise pile up until it exits.
    objc2::rc::autoreleasepool(|_| execute_in_pool(request))
}
fn execute_in_pool(request: WorkerRequest) -> Result<Value> {
    let started = Instant::now();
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
            json!({"protocol_version":1,"action_readback":true,"sensitive_action_hint":true,"platform":"macos","architecture":std::env::consts::ARCH,"accessibility":{"state":if unsafe { AXIsProcessTrusted() } {"granted"} else {"denied"}},"screen_capture":{"state":if CGPreflightScreenCaptureAccess() {"granted"} else {"denied"},"backend":"screencapturekit","scope":"window","pre_encode_password_masking":true},"ocr":{"backend":"vision","state":if VisionOcrEngine::is_available() {"available"} else {"unavailable"}},"external_input":{"implementation":"bounded_hid_counter","hardware_qualification":"not_tested","synthetic_sources":"unclassified","continuous":false,"stored_data":"counters_only"},"qualification":"not_tested"}),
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
                .as_ref()
                .ok_or_else(|| err("invalid_request", "Window required"))?;
            let mut observation = observe_requested(
                &mut LiveSource {
                    pid: expected.pid,
                    window_id: expected.window_id,
                },
                &VisionOcrEngine,
                &request,
            )?;
            pointer_motion |= input_guard::check_semantic(&input_stamp)?
                == input_guard::Interference::PointerMotion;
            observation.input_stamp = Some(input_stamp);
            observation.pointer_motion = pointer_motion;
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
            request.mode.admit(&target)?;
            let mut receipt = match &target {
                ResolvedTarget::Semantic { node } => act(
                    &window,
                    node,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                    request.mode,
                )?,
                ResolvedTarget::Visual { visual } => visual_act(
                    &window,
                    visual,
                    &request
                        .visual_anchor
                        .ok_or_else(|| err("invalid_request", "Visual anchor required"))?,
                    &action,
                    &expected_state,
                    &expected_nodes,
                    &expected_input,
                    request.mode,
                )?,
            };
            read_back(
                &mut LiveSource {
                    pid: window.pid,
                    window_id: window.window_id,
                },
                &window,
                &expected_nodes,
                &target,
                &action,
                elapsed_ms(started),
                &mut receipt,
            );
            serde_json::to_value(receipt)
                .map_err(|e| DesktopError::new("serialization", e.to_string()))
        }
        _ => Err(err("unknown_operation", "Unknown native helper operation")),
    }
}

fn macos_enigo_modifier(token: &str) -> Result<Key> {
    match token {
        "ctrl" => Ok(Key::Control),
        "alt" => Ok(Key::Option),
        "shift" => Ok(Key::Shift),
        "meta" => Ok(Key::Meta),
        _ => Err(err(
            "invalid_action",
            "Unsupported key chord modifier token",
        )),
    }
}

/// The key of a token, and whether it takes shift on this keyboard.
fn macos_enigo_key(token: &str) -> Result<(Key, bool)> {
    if let [character] = token.as_bytes() {
        let CharacterKey { code, shift } = crate::keyboard::keycode(char::from(*character))
            .ok_or_else(|| {
                err(
                    "keyboard_mapping_unavailable",
                    "The current keyboard layout has no key for this chord",
                )
            })?;
        return Ok((Key::Other(u32::from(code)), shift));
    }
    let key = match token {
        "enter" => Key::Return,
        "tab" => Key::Tab,
        "escape" => Key::Escape,
        "space" => Key::Space,
        "backspace" => Key::Backspace,
        "delete" => Key::Delete,
        "up" => Key::UpArrow,
        "down" => Key::DownArrow,
        "left" => Key::LeftArrow,
        "right" => Key::RightArrow,
        "home" => Key::Home,
        "end" => Key::End,
        "page_up" => Key::PageUp,
        "page_down" => Key::PageDown,
        "f1" => Key::F1,
        "f2" => Key::F2,
        "f3" => Key::F3,
        "f4" => Key::F4,
        "f5" => Key::F5,
        "f6" => Key::F6,
        "f7" => Key::F7,
        "f8" => Key::F8,
        "f9" => Key::F9,
        "f10" => Key::F10,
        "f11" => Key::F11,
        "f12" => Key::F12,
        _ => return Err(err("invalid_action", "Unsupported key chord key token")),
    };
    Ok((key, false))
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
