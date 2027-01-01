//! Supervised macOS accessibility observer mode.
//!
//! Runs a dedicated `CFRunLoop` thread that registers `AXObserverCreate` and
//! `AXObserverAddNotification` for the five UI-change notifications, forwarding
//! notification names over stdout as NDJSON lines without blocking the run loop.

#[cfg(target_os = "macos")]
use desktop_core::{AX_WATCHER_NOTIFICATIONS, AxWatcherEvent, DesktopError, Result, err};
#[cfg(target_os = "macos")]
use objc2_application_services::{AXError, AXIsProcessTrusted, AXUIElement};
#[cfg(target_os = "macos")]
use objc2_core_foundation::{CFRetained, CFRunLoop, CFString, kCFRunLoopDefaultMode};
#[cfg(target_os = "macos")]
use std::{
    ffi::c_void,
    io::{self, BufRead, Write},
    ptr::NonNull,
    sync::mpsc,
    thread,
};

#[cfg(target_os = "macos")]
type AXObserverRef = *mut c_void;
#[cfg(target_os = "macos")]
type CFRunLoopSourceRef = *mut c_void;
#[cfg(target_os = "macos")]
type CFRunLoopRef = *mut c_void;
#[cfg(target_os = "macos")]
type CFStringRef = *const c_void;
#[cfg(target_os = "macos")]
type AXUIElementRef = *const c_void;

#[cfg(target_os = "macos")]
type AXObserverCallback = unsafe extern "C" fn(
    observer: AXObserverRef,
    element: AXUIElementRef,
    notification: CFStringRef,
    refcon: *mut c_void,
);

#[cfg(target_os = "macos")]
#[link(name = "ApplicationServices", kind = "framework")]
unsafe extern "C" {
    fn AXObserverCreate(
        application: i32,
        callback: AXObserverCallback,
        out_observer: *mut AXObserverRef,
    ) -> i32;
    fn AXObserverAddNotification(
        observer: AXObserverRef,
        element: AXUIElementRef,
        notification: CFStringRef,
        refcon: *mut c_void,
    ) -> i32;
    fn AXObserverRemoveNotification(
        observer: AXObserverRef,
        element: AXUIElementRef,
        notification: CFStringRef,
    ) -> i32;
    fn AXObserverGetRunLoopSource(observer: AXObserverRef) -> CFRunLoopSourceRef;
}

#[cfg(target_os = "macos")]
#[link(name = "CoreFoundation", kind = "framework")]
unsafe extern "C" {
    fn CFRunLoopAddSource(rl: CFRunLoopRef, source: CFRunLoopSourceRef, mode: CFStringRef);
    fn CFRunLoopRemoveSource(rl: CFRunLoopRef, source: CFRunLoopSourceRef, mode: CFStringRef);
    fn CFRunLoopStop(rl: CFRunLoopRef);
    fn CFRetain(cf: *const c_void) -> *const c_void;
    fn CFRelease(cf: *const c_void);
}

#[cfg(target_os = "macos")]
struct CallbackContext {
    tx: mpsc::SyncSender<String>,
}

/// Wrapper for sending a retained `CFRunLoopRef` across threads solely to call
/// `CFRunLoopStop` during teardown (Apple documents `CFRunLoopStop` as
/// thread-safe).
#[cfg(target_os = "macos")]
struct StopHandle(CFRunLoopRef);

#[cfg(target_os = "macos")]
unsafe impl Send for StopHandle {}

#[cfg(target_os = "macos")]
impl StopHandle {
    fn stop(&self) {
        if !self.0.is_null() {
            unsafe { CFRunLoopStop(self.0) };
        }
    }
}

#[cfg(target_os = "macos")]
impl Drop for StopHandle {
    fn drop(&mut self) {
        if !self.0.is_null() {
            unsafe { CFRelease(self.0.cast()) };
            self.0 = std::ptr::null_mut();
        }
    }
}

#[cfg(target_os = "macos")]
unsafe extern "C" fn ax_observer_callback(
    _observer: AXObserverRef,
    _element: AXUIElementRef,
    notification: CFStringRef,
    refcon: *mut c_void,
) {
    if refcon.is_null() || notification.is_null() {
        return;
    }
    let ctx = unsafe { &*(refcon as *const CallbackContext) };
    // Borrow the notification CFString without taking ownership (+0).
    let Some(ptr) = NonNull::new(notification.cast_mut().cast::<CFString>()) else {
        return;
    };
    let name = unsafe { ptr.as_ref().to_string() };
    // Non-blocking send: never stall the CFRunLoop if the broker is busy.
    let _ = ctx.tx.try_send(name);
}

#[cfg(target_os = "macos")]
fn write_event(event: &AxWatcherEvent) -> Result<()> {
    let mut bytes =
        serde_json::to_vec(event).map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    bytes.push(b'\n');
    let stdout = io::stdout();
    let mut writer = stdout.lock();
    writer
        .write_all(&bytes)
        .and_then(|()| writer.flush())
        .map_err(|e| DesktopError::new("transport", e.to_string()))
}

/// Runs the supervised macOS `AXObserver` watcher for `target_pid` until stdin
/// closes or stdout fails.
#[cfg(target_os = "macos")]
pub fn run_ax_watcher(target_pid: u32) -> Result<()> {
    if target_pid == 0 || target_pid > i32::MAX as u32 {
        return Err(err("invalid_pid", "Invalid target process identifier"));
    }
    if !unsafe { AXIsProcessTrusted() } {
        return Err(err(
            "accessibility_permission",
            "Accessibility permission is not granted to the native AX watcher",
        ));
    }

    let (notif_tx, notif_rx) = mpsc::sync_channel::<String>(64);
    let (ready_tx, ready_rx) = mpsc::sync_channel::<Result<StopHandle>>(1);

    let runloop_thread = thread::Builder::new()
        .name("manvi-ax-runloop".into())
        .spawn(move || {
            let mut observer: AXObserverRef = std::ptr::null_mut();
            let status =
                unsafe { AXObserverCreate(target_pid as i32, ax_observer_callback, &mut observer) };
            if status != AXError::Success.0 || observer.is_null() {
                let _ = ready_tx.send(Err(DesktopError::new(
                    "ax_observer_failed",
                    format!("AXObserverCreate failed with AX error {status}"),
                )));
                return;
            }

            let app: CFRetained<AXUIElement> =
                unsafe { AXUIElement::new_application(target_pid as i32) };
            let app_ref: AXUIElementRef = CFRetained::as_ptr(&app).as_ptr().cast();
            let ctx = Box::new(CallbackContext { tx: notif_tx });
            let refcon = Box::into_raw(ctx).cast::<c_void>();

            let mut registered: Vec<CFRetained<CFString>> = Vec::new();
            for &name in AX_WATCHER_NOTIFICATIONS {
                let cf_name = CFString::from_str(name);
                let name_ref: CFStringRef = CFRetained::as_ptr(&cf_name).as_ptr().cast();
                let rc = unsafe { AXObserverAddNotification(observer, app_ref, name_ref, refcon) };
                if rc == AXError::Success.0 || rc == AXError::NotificationAlreadyRegistered.0 {
                    registered.push(cf_name);
                }
            }
            if registered.is_empty() {
                unsafe {
                    CFRelease(observer.cast());
                    drop(Box::from_raw(refcon.cast::<CallbackContext>()));
                }
                let _ = ready_tx.send(Err(err(
                    "ax_observer_failed",
                    "Could not register any macOS AXObserver notifications",
                )));
                return;
            }

            let source = unsafe { AXObserverGetRunLoopSource(observer) };
            let Some(current_rl) = CFRunLoop::current() else {
                for cf_name in &registered {
                    let name_ref: CFStringRef = CFRetained::as_ptr(cf_name).as_ptr().cast();
                    unsafe { AXObserverRemoveNotification(observer, app_ref, name_ref) };
                }
                unsafe {
                    CFRelease(observer.cast());
                    drop(Box::from_raw(refcon.cast::<CallbackContext>()));
                }
                let _ = ready_tx.send(Err(err(
                    "ax_observer_failed",
                    "No CFRunLoop available on watcher thread",
                )));
                return;
            };
            let rl_ref: CFRunLoopRef = CFRetained::as_ptr(&current_rl).as_ptr().cast();
            let mode_ref: CFStringRef = unsafe {
                kCFRunLoopDefaultMode
                    .map(|m| (m as *const CFString).cast::<c_void>())
                    .unwrap_or(std::ptr::null())
            };
            if source.is_null() || mode_ref.is_null() {
                for cf_name in &registered {
                    let name_ref: CFStringRef = CFRetained::as_ptr(cf_name).as_ptr().cast();
                    unsafe { AXObserverRemoveNotification(observer, app_ref, name_ref) };
                }
                unsafe {
                    CFRelease(observer.cast());
                    drop(Box::from_raw(refcon.cast::<CallbackContext>()));
                }
                let _ = ready_tx.send(Err(err(
                    "ax_observer_failed",
                    "Missing AXObserver run loop source or default mode",
                )));
                return;
            }

            unsafe {
                CFRunLoopAddSource(rl_ref, source, mode_ref);
                CFRetain(rl_ref.cast());
            }
            if ready_tx.send(Ok(StopHandle(rl_ref))).is_ok() {
                CFRunLoop::run();
            }

            // Teardown safety: remove notifications and run loop source before
            // releasing the observer and freeing the callback context.
            for cf_name in &registered {
                let name_ref: CFStringRef = CFRetained::as_ptr(cf_name).as_ptr().cast();
                unsafe { AXObserverRemoveNotification(observer, app_ref, name_ref) };
            }
            unsafe {
                CFRunLoopRemoveSource(rl_ref, source, mode_ref);
                CFRelease(observer.cast());
                drop(Box::from_raw(refcon.cast::<CallbackContext>()));
            }
        })
        .map_err(|e| DesktopError::new("ax_observer_failed", e.to_string()))?;

    let stop_handle = ready_rx.recv().map_err(|_| {
        err(
            "ax_observer_failed",
            "AX watcher runloop thread exited early",
        )
    })??;

    write_event(&AxWatcherEvent::Ready)?;

    // Stop the CFRunLoop when the broker closes stdin (on unsubscribe, detach, or exit).
    let stop_on_eof = std::sync::Arc::new(stop_handle);
    let eof_handle = std::sync::Arc::clone(&stop_on_eof);
    thread::spawn(move || {
        let stdin = io::stdin();
        let mut reader = stdin.lock();
        let mut line = String::new();
        while let Ok(n) = reader.read_line(&mut line) {
            if n == 0 {
                break;
            }
            line.clear();
        }
        eof_handle.stop();
    });

    while let Ok(notification) = notif_rx.recv() {
        if write_event(&AxWatcherEvent::AxNotification { notification }).is_err() {
            break;
        }
    }

    stop_on_eof.stop();
    let _ = runloop_thread.join();
    Ok(())
}

/// Returns true for macOS AX notifications that represent structural sheet or
/// window creation and therefore require the extended 250ms grace window.
pub fn is_sheet_or_window_notification(notification: &str) -> bool {
    matches!(notification, "AXWindowCreated" | "AXSheetCreated")
}

#[cfg(test)]
mod tests {
    use super::is_sheet_or_window_notification;
    use desktop_core::{AX_WATCHER_NOTIFICATIONS, AxWatcherEvent};

    #[test]
    fn watches_all_five_reference_notifications() {
        assert_eq!(AX_WATCHER_NOTIFICATIONS.len(), 5);
        assert!(AX_WATCHER_NOTIFICATIONS.contains(&"AXFocusedUIElementChanged"));
        assert!(AX_WATCHER_NOTIFICATIONS.contains(&"AXFocusedWindowChanged"));
        assert!(AX_WATCHER_NOTIFICATIONS.contains(&"AXWindowCreated"));
        assert!(AX_WATCHER_NOTIFICATIONS.contains(&"AXSheetCreated"));
        assert!(AX_WATCHER_NOTIFICATIONS.contains(&"AXValueChanged"));
    }

    #[test]
    fn classifies_sheet_and_window_notifications() {
        assert!(is_sheet_or_window_notification("AXWindowCreated"));
        assert!(is_sheet_or_window_notification("AXSheetCreated"));
        assert!(!is_sheet_or_window_notification("AXValueChanged"));
        assert!(!is_sheet_or_window_notification(
            "AXFocusedUIElementChanged"
        ));
        assert!(!is_sheet_or_window_notification("AXFocusedWindowChanged"));
    }

    #[test]
    fn watcher_event_round_trips_ndjson() {
        let ready = serde_json::to_string(&AxWatcherEvent::Ready).unwrap();
        assert_eq!(
            serde_json::from_str::<AxWatcherEvent>(&ready).unwrap(),
            AxWatcherEvent::Ready
        );
        let notif = serde_json::to_string(&AxWatcherEvent::AxNotification {
            notification: "AXValueChanged".into(),
        })
        .unwrap();
        assert_eq!(
            serde_json::from_str::<AxWatcherEvent>(&notif).unwrap(),
            AxWatcherEvent::AxNotification {
                notification: "AXValueChanged".into()
            }
        );
    }
}
