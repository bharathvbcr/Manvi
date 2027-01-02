//! Supervised macOS `AXObserver` watcher helper.
//!
//! Runs a dedicated `CFRunLoop` thread observing the five lightweight
//! accessibility notifications (`kAXFocusedUIElementChangedNotification`,
//! `kAXFocusedWindowChangedNotification`, `kAXWindowCreatedNotification`,
//! `kAXSheetCreatedNotification`, and `kAXValueChangedNotification`) for one
//! target process PID, emitting compact metadata-only [`AXWatcherFrame`] NDJSON
//! lines to stdout.

use desktop_core::{AXEventKind, AXWatcherFrame, now_ms};
use std::collections::VecDeque;
use std::sync::{
    Condvar, Mutex,
    atomic::{AtomicU64, Ordering},
};

/// Maximum number of buffered AX events awaiting stdout flush before the oldest
/// unread event is dropped.
#[cfg_attr(not(target_os = "macos"), allow(dead_code))]
const MAX_QUEUED_EVENTS: usize = 64;

/// Bounded, non-blocking drop-oldest queue between the `AXObserver` callback
/// and the stdout writer thread.
struct BoundedEventQueue {
    state: Mutex<(VecDeque<AXWatcherFrame>, bool)>,
    cv: Condvar,
    cap: usize,
}

impl BoundedEventQueue {
    fn new(cap: usize) -> Self {
        Self {
            state: Mutex::new((VecDeque::with_capacity(cap), false)),
            cv: Condvar::new(),
            cap: cap.max(1),
        }
    }

    fn push(&self, frame: AXWatcherFrame) {
        let Ok(mut guard) = self.state.lock() else {
            return;
        };
        if guard.1 {
            return;
        }
        if guard.0.len() >= self.cap {
            guard.0.pop_front();
        }
        guard.0.push_back(frame);
        self.cv.notify_one();
    }

    fn pop_blocking(&self) -> Option<AXWatcherFrame> {
        let mut guard = self.state.lock().ok()?;
        loop {
            if let Some(frame) = guard.0.pop_front() {
                return Some(frame);
            }
            if guard.1 {
                return None;
            }
            guard = self.cv.wait(guard).ok()?;
        }
    }

    fn close(&self) {
        if let Ok(mut guard) = self.state.lock() {
            guard.1 = true;
            self.cv.notify_all();
        }
    }
}

/// Callback context shared with `AXObserverAddNotification` refcon.
struct WatcherContext {
    seq: AtomicU64,
    queue: BoundedEventQueue,
}

impl WatcherContext {
    fn new(cap: usize) -> Self {
        Self {
            seq: AtomicU64::new(0),
            queue: BoundedEventQueue::new(cap),
        }
    }

    fn record(&self, kind: AXEventKind) {
        let seq = self.seq.fetch_add(1, Ordering::Relaxed) + 1;
        self.queue.push(AXWatcherFrame {
            kind,
            seq,
            timestamp_ms: now_ms(),
        });
    }
}

#[cfg(target_os = "macos")]
mod macos {
    use super::{MAX_QUEUED_EVENTS, WatcherContext};
    use desktop_core::{AXEventKind, DesktopError, MACOS_AX_NOTIFICATIONS, Response, Result, err};
    use objc2_application_services::{AXError, AXIsProcessTrusted, AXObserver, AXUIElement};
    use objc2_core_foundation::{CFRetained, CFRunLoop, CFString, kCFRunLoopDefaultMode};
    use serde_json::json;
    use std::{
        ffi::c_void,
        io::{self, BufRead, BufReader, Write},
        ptr::NonNull,
        sync::{
            Arc,
            atomic::{AtomicBool, Ordering},
            mpsc,
        },
        thread,
    };

    /// Thread-safe wrapper around `CFRetained<CFRunLoop>` solely for invoking
    /// `CFRunLoopStop` / `CFRunLoopWakeUp` from the supervisor stdin thread.
    struct StoppableRunLoop(CFRetained<CFRunLoop>);

    // SAFETY: Apple's CoreFoundation explicitly documents `CFRunLoopStop` and
    // `CFRunLoopWakeUp` as thread-safe operations intended to wake or stop a
    // runloop running on another thread.
    unsafe impl Send for StoppableRunLoop {}
    unsafe impl Sync for StoppableRunLoop {}

    impl StoppableRunLoop {
        /// Takes `&self` so a closure captures this `Send` wrapper, not its field.
        fn stop(&self) {
            self.0.stop();
            self.0.wake_up();
        }
    }

    unsafe extern "C-unwind" fn ax_observer_callback(
        _observer: NonNull<AXObserver>,
        _element: NonNull<AXUIElement>,
        notification: NonNull<CFString>,
        refcon: *mut c_void,
    ) {
        if refcon.is_null() {
            return;
        }
        // The closure only reads the name and records into atomics and a mutex whose
        // poisoning is handled, so nothing is left half-changed by a panic.
        let _ = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            // SAFETY: `refcon` points to the pinned `Arc<WatcherContext>` raw
            // pointer registered on this runloop thread and reclaimed only after
            // all notifications and the runloop source are removed.
            let ctx = unsafe { &*(refcon as *const WatcherContext) };
            let name = unsafe { notification.as_ref() }.to_string();
            if let Some(kind) = AXEventKind::from_macos_notification(&name) {
                ctx.record(kind);
            }
        }));
    }

    fn write_json_line(bytes: &[u8]) -> io::Result<()> {
        let stdout = io::stdout();
        let mut lock = stdout.lock();
        lock.write_all(bytes)?;
        lock.write_all(b"\n")?;
        lock.flush()
    }

    fn emit_handshake(resp: Response) -> Result<()> {
        let raw = serde_json::to_vec(&resp)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
        write_json_line(&raw).map_err(|e| DesktopError::new("transport", e.to_string()))
    }

    /// Runs the supervised macOS `AXObserver` watcher for `target_pid` until
    /// stdin closes or stdout disconnects.
    pub fn run_ax_watcher(target_pid: u32) -> Result<()> {
        if target_pid == 0 || target_pid > i32::MAX as u32 {
            let e = err("invalid_pid", "Invalid target process identifier");
            let _ = emit_handshake(Response::failure("ax-watcher", e.clone()));
            return Err(e);
        }
        if !unsafe { AXIsProcessTrusted() } {
            let e = err(
                "accessibility_permission",
                "Accessibility permission is not granted to the native helper",
            );
            let _ = emit_handshake(Response::failure("ax-watcher", e.clone()));
            return Err(e);
        }

        let stop_flag = Arc::new(AtomicBool::new(false));
        let (init_tx, init_rx) = mpsc::sync_channel::<Result<StoppableRunLoop>>(1);
        let ctx = Arc::new(WatcherContext::new(MAX_QUEUED_EVENTS));

        let rl_stop = Arc::clone(&stop_flag);
        let rl_ctx = Arc::clone(&ctx);
        let runloop_handle = thread::Builder::new()
            .name("manvi-ax-runloop".into())
            .spawn(move || {
                let Some(run_loop) = CFRunLoop::current() else {
                    let _ = init_tx.send(Err(err(
                        "ax_observer_failed",
                        "Could not acquire CFRunLoop for AXObserver thread",
                    )));
                    return;
                };

                let app = unsafe { AXUIElement::new_application(target_pid as i32) };
                let _ = unsafe { app.set_messaging_timeout(0.75) };

                let mut raw_observer: *mut AXObserver = std::ptr::null_mut();
                let status = unsafe {
                    AXObserver::create(
                        target_pid as libc::pid_t,
                        Some(ax_observer_callback),
                        NonNull::from(&mut raw_observer),
                    )
                };
                if status != AXError::Success || raw_observer.is_null() {
                    let _ = init_tx.send(Err(DesktopError::new(
                        "ax_observer_failed",
                        format!("AXObserverCreate failed with AX error {}", status.0),
                    )));
                    return;
                }
                // SAFETY: `AXObserverCreate` returns a +1 retained `AXObserverRef`.
                let observer =
                    unsafe { CFRetained::from_raw(NonNull::new_unchecked(raw_observer)) };

                // Keep a raw pointer alive for the lifetime of the registered
                // notifications; reclaimed strictly after removing all
                // notifications and the runloop source below.
                let refcon_ptr = Arc::into_raw(rl_ctx) as *mut c_void;
                let mut registered: Vec<&'static str> =
                    Vec::with_capacity(MACOS_AX_NOTIFICATIONS.len());

                for &notif in MACOS_AX_NOTIFICATIONS {
                    let cf_notif = CFString::from_str(notif);
                    let add_status =
                        unsafe { observer.add_notification(&app, &cf_notif, refcon_ptr) };
                    if add_status == AXError::Success
                        || add_status == AXError::NotificationAlreadyRegistered
                    {
                        registered.push(notif);
                    }
                }

                if registered.is_empty() {
                    // Clean up before reclaiming refcon.
                    drop(observer);
                    drop(app);
                    // SAFETY: No notifications were registered, so refcon cannot be used.
                    unsafe { drop(Arc::from_raw(refcon_ptr as *const WatcherContext)) };
                    let _ = init_tx.send(Err(err(
                        "ax_observer_failed",
                        "Could not register any AXObserver notifications for target PID",
                    )));
                    return;
                }

                let source = unsafe { observer.run_loop_source() };
                run_loop.add_source(Some(&source), unsafe { kCFRunLoopDefaultMode });

                if init_tx
                    .send(Ok(StoppableRunLoop(run_loop.clone())))
                    .is_err()
                {
                    // Teardown invariant: remove notifications and runloop source
                    // before releasing callback context.
                    for notif in &registered {
                        let cf_notif = CFString::from_str(notif);
                        let _ = unsafe { observer.remove_notification(&app, &cf_notif) };
                    }
                    run_loop.remove_source(Some(&source), unsafe { kCFRunLoopDefaultMode });
                    drop(source);
                    drop(observer);
                    drop(app);
                    unsafe { drop(Arc::from_raw(refcon_ptr as *const WatcherContext)) };
                    return;
                }

                while !rl_stop.load(Ordering::Acquire) {
                    CFRunLoop::run_in_mode(unsafe { kCFRunLoopDefaultMode }, 0.05, false);
                }

                // Teardown invariant (matching Freefall AXWatcher.swift:L180-L202):
                // 1. Remove every registered AXObserver notification.
                for notif in &registered {
                    let cf_notif = CFString::from_str(notif);
                    let _ = unsafe { observer.remove_notification(&app, &cf_notif) };
                }
                // 2. Remove the runloop source from CFRunLoop.
                run_loop.remove_source(Some(&source), unsafe { kCFRunLoopDefaultMode });
                // 3. Drop CoreFoundation objects before releasing refcon.
                drop(source);
                drop(observer);
                drop(app);
                // 4. Reclaim callback context pointer only after observer teardown.
                unsafe { drop(Arc::from_raw(refcon_ptr as *const WatcherContext)) };
            })
            .map_err(|e| DesktopError::new("helper_start", e.to_string()))?;

        let stoppable = match init_rx.recv() {
            Ok(Ok(rl)) => rl,
            Ok(Err(e)) => {
                let _ = emit_handshake(Response::failure("ax-watcher", e.clone()));
                let _ = runloop_handle.join();
                return Err(e);
            }
            Err(_) => {
                let e = err(
                    "ax_observer_failed",
                    "AXObserver thread exited during setup",
                );
                let _ = emit_handshake(Response::failure("ax-watcher", e.clone()));
                let _ = runloop_handle.join();
                return Err(e);
            }
        };

        emit_handshake(Response::success(
            "ax-watcher",
            json!({
                "ready": true,
                "pid": target_pid,
                "notifications": MACOS_AX_NOTIFICATIONS,
            }),
        ))?;

        let emitter_ctx = Arc::clone(&ctx);
        let emitter_stop = Arc::clone(&stop_flag);
        let emitter_rl = StoppableRunLoop(stoppable.0.clone());
        let emitter_handle = thread::Builder::new()
            .name("manvi-ax-emitter".into())
            .spawn(move || {
                while let Some(frame) = emitter_ctx.queue.pop_blocking() {
                    if let Ok(raw) = serde_json::to_vec(&frame)
                        && write_json_line(&raw).is_err()
                    {
                        emitter_stop.store(true, Ordering::Release);
                        emitter_rl.stop();
                        break;
                    }
                }
            })
            .map_err(|e| DesktopError::new("helper_start", e.to_string()))?;

        // Wait until the broker closes stdin (or sends a stop line).
        let mut stdin_reader = BufReader::new(io::stdin());
        let mut line = String::new();
        loop {
            line.clear();
            match stdin_reader.read_line(&mut line) {
                Ok(0) => break,
                Ok(_) if line.trim() == "stop" => break,
                Ok(_) => {}
                Err(_) => break,
            }
        }

        stop_flag.store(true, Ordering::Release);
        stoppable.stop();
        let _ = runloop_handle.join();
        ctx.queue.close();
        let _ = emitter_handle.join();
        Ok(())
    }
}

#[cfg(target_os = "macos")]
pub use macos::run_ax_watcher;

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::MACOS_AX_NOTIFICATIONS;

    #[test]
    fn bounded_queue_drops_oldest_when_full() {
        let ctx = WatcherContext::new(3);
        ctx.record(AXEventKind::FocusedElementChanged);
        ctx.record(AXEventKind::FocusedWindowChanged);
        ctx.record(AXEventKind::WindowCreated);
        ctx.record(AXEventKind::SheetCreated);
        ctx.record(AXEventKind::ValueChanged);
        ctx.queue.close();

        let mut drained = Vec::new();
        while let Some(frame) = ctx.queue.pop_blocking() {
            drained.push((frame.seq, frame.kind));
        }
        assert_eq!(
            drained,
            vec![
                (3, AXEventKind::WindowCreated),
                (4, AXEventKind::SheetCreated),
                (5, AXEventKind::ValueChanged),
            ]
        );
    }

    #[test]
    fn closed_queue_ignores_further_pushes() {
        let ctx = WatcherContext::new(2);
        ctx.queue.close();
        ctx.record(AXEventKind::ValueChanged);
        assert!(ctx.queue.pop_blocking().is_none());
    }

    #[test]
    fn watches_all_five_reference_notifications() {
        assert_eq!(MACOS_AX_NOTIFICATIONS.len(), 5);
        assert!(MACOS_AX_NOTIFICATIONS.contains(&"AXFocusedUIElementChanged"));
        assert!(MACOS_AX_NOTIFICATIONS.contains(&"AXFocusedWindowChanged"));
        assert!(MACOS_AX_NOTIFICATIONS.contains(&"AXWindowCreated"));
        assert!(MACOS_AX_NOTIFICATIONS.contains(&"AXSheetCreated"));
        assert!(MACOS_AX_NOTIFICATIONS.contains(&"AXValueChanged"));
    }

    #[test]
    fn classifies_sheet_and_window_notifications() {
        assert!(AXEventKind::WindowCreated.is_sheet_or_window());
        assert!(AXEventKind::SheetCreated.is_sheet_or_window());
        assert!(!AXEventKind::ValueChanged.is_sheet_or_window());
        assert!(!AXEventKind::FocusedElementChanged.is_sheet_or_window());
        assert!(!AXEventKind::FocusedWindowChanged.is_sheet_or_window());
    }

    #[test]
    fn watcher_event_round_trips_ndjson() {
        let frame = AXWatcherFrame {
            kind: AXEventKind::ValueChanged,
            seq: 1,
            timestamp_ms: 2,
        };
        let line = serde_json::to_string(&frame).unwrap();
        assert!(!line.contains('\n'));
        assert_eq!(
            serde_json::from_str::<AXWatcherFrame>(&line).unwrap(),
            frame
        );
    }
}
