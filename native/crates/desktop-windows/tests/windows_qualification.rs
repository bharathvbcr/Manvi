//! Windows x64 and ARM64 qualification harness tests covering `PrintWindow`,
//! batched `IUIAutomationCacheRequest` walks (including password exclusion),
//! `PerMonitorV2` DPI awareness, window occlusion checks, and input delivery.
use desktop_windows::policy::{
    CACHED_UIA_PROPERTY_IDS, UIA_IS_PASSWORD_PROPERTY_ID, UIA_VALUE_VALUE_PROPERTY_ID,
    check_window_occlusion, should_read_windows_value,
};

#[test]
fn windows_policy_qualification_invariants() {
    // 1. Batched UIA cache request must include IsPassword and exclude Value.Value.
    assert!(CACHED_UIA_PROPERTY_IDS.contains(&UIA_IS_PASSWORD_PROPERTY_ID));
    assert!(!CACHED_UIA_PROPERTY_IDS.contains(&UIA_VALUE_VALUE_PROPERTY_ID));

    // 2. Password fields must never have their text value read.
    assert!(!should_read_windows_value(true, true));
    assert!(should_read_windows_value(true, false));

    // 3. Occlusion check must reject any overlapping window above the target.
    let target = desktop_core::Bounds {
        x: 100.0,
        y: 100.0,
        width: 240.0,
        height: 48.0,
    };
    let overlapping = desktop_core::Bounds {
        x: 150.0,
        y: 110.0,
        width: 120.0,
        height: 120.0,
    };
    let disjoint = desktop_core::Bounds {
        x: 500.0,
        y: 500.0,
        width: 100.0,
        height: 100.0,
    };
    assert!(check_window_occlusion(target, &[disjoint]).is_ok());
    assert_eq!(
        check_window_occlusion(target, &[disjoint, overlapping])
            .unwrap_err()
            .code,
        "target_occluded"
    );
}

#[cfg(target_os = "windows")]
mod live_windows {
    use desktop_core::{
        Action, ActionKind, Attach, Delivery, Effect, Observation, ObserveDelta, Receipt,
        ResolvedTarget, Window, WorkerRequest, state_fingerprint,
    };
    use desktop_windows::execute;
    use std::{
        sync::mpsc,
        thread,
        time::{Duration, Instant},
    };
    use windows::{
        Win32::{
            Foundation::{HINSTANCE, HWND, LPARAM, LRESULT, WPARAM},
            UI::WindowsAndMessaging::{
                CreateWindowExW, DefWindowProcW, DispatchMessageW, GetMessageW, MSG, PostMessageW,
                PostQuitMessage, RegisterClassW, SW_SHOW, SetWindowTextW, ShowWindow,
                TranslateMessage, UpdateWindow, WINDOW_EX_STYLE, WINDOW_STYLE, WM_CLOSE,
                WM_DESTROY, WNDCLASSW, WS_CHILD, WS_OVERLAPPEDWINDOW, WS_VISIBLE,
            },
        },
        core::PCWSTR,
    };

    const ES_PASSWORD: u32 = 0x0020;

    fn wide(s: &str) -> Vec<u16> {
        s.encode_utf16().chain(std::iter::once(0)).collect()
    }

    unsafe extern "system" fn wnd_proc(
        hwnd: HWND,
        msg: u32,
        wparam: WPARAM,
        lparam: LPARAM,
    ) -> LRESULT {
        match msg {
            WM_DESTROY => {
                unsafe { PostQuitMessage(0) };
                LRESULT(0)
            }
            _ => unsafe { DefWindowProcW(hwnd, msg, wparam, lparam) },
        }
    }

    struct TestWindow {
        hwnd_raw: u64,
        handle: Option<thread::JoinHandle<()>>,
    }

    impl TestWindow {
        fn spawn(title: &str) -> Self {
            let (tx, rx) = mpsc::channel::<u64>();
            let title = title.to_owned();
            let handle = thread::spawn(move || unsafe {
                let class_name = wide("ManviQualifyWindowClass");
                let wc = WNDCLASSW {
                    lpfnWndProc: Some(wnd_proc),
                    hInstance: HINSTANCE(std::ptr::null_mut()),
                    lpszClassName: PCWSTR(class_name.as_ptr()),
                    ..Default::default()
                };
                let _ = RegisterClassW(&wc);

                let win_title = wide(&title);
                let hwnd = CreateWindowExW(
                    WINDOW_EX_STYLE(0),
                    PCWSTR(class_name.as_ptr()),
                    PCWSTR(win_title.as_ptr()),
                    WS_OVERLAPPEDWINDOW | WS_VISIBLE,
                    80,
                    80,
                    480,
                    320,
                    None,
                    None,
                    None,
                    None,
                )
                .expect("CreateWindowExW for qualification window");

                // Child 1: Standard button
                let btn_class = wide("BUTTON");
                let btn_title = wide("QualifyButton");
                let _ = CreateWindowExW(
                    WINDOW_EX_STYLE(0),
                    PCWSTR(btn_class.as_ptr()),
                    PCWSTR(btn_title.as_ptr()),
                    WS_CHILD | WS_VISIBLE,
                    20,
                    20,
                    160,
                    36,
                    Some(hwnd),
                    None,
                    None,
                    None,
                );

                // Child 2: Editable text field
                let edit_class = wide("EDIT");
                let edit_title = wide("initial");
                let _ = CreateWindowExW(
                    WINDOW_EX_STYLE(0),
                    PCWSTR(edit_class.as_ptr()),
                    PCWSTR(edit_title.as_ptr()),
                    WS_CHILD | WS_VISIBLE,
                    20,
                    72,
                    220,
                    28,
                    Some(hwnd),
                    None,
                    None,
                    None,
                );

                // Child 3: Password field with ES_PASSWORD pre-populated with a secret
                let pass_hwnd = CreateWindowExW(
                    WINDOW_EX_STYLE(0),
                    PCWSTR(edit_class.as_ptr()),
                    PCWSTR(wide("").as_ptr()),
                    WS_CHILD | WS_VISIBLE | WINDOW_STYLE(ES_PASSWORD),
                    20,
                    116,
                    220,
                    28,
                    Some(hwnd),
                    None,
                    None,
                    None,
                )
                .expect("CreateWindowExW for password edit");
                let secret = wide("TopSecretPass123!");
                let _ = SetWindowTextW(pass_hwnd, PCWSTR(secret.as_ptr()));

                let _ = ShowWindow(hwnd, SW_SHOW);
                let _ = UpdateWindow(hwnd);
                let _ = tx.send(hwnd.0 as usize as u64);

                let mut msg = MSG::default();
                while GetMessageW(&mut msg, None, 0, 0).as_bool() {
                    let _ = TranslateMessage(&msg);
                    DispatchMessageW(&msg);
                }
            });

            let hwnd_raw = rx
                .recv_timeout(Duration::from_secs(5))
                .expect("qualification window creation timed out");
            // Give DWM/UIA a brief moment to register the new window.
            thread::sleep(Duration::from_millis(120));
            Self {
                hwnd_raw,
                handle: Some(handle),
            }
        }
    }

    impl Drop for TestWindow {
        fn drop(&mut self) {
            unsafe {
                let _ = PostMessageW(
                    Some(HWND(self.hwnd_raw as usize as *mut core::ffi::c_void)),
                    WM_CLOSE,
                    WPARAM(0),
                    LPARAM(0),
                );
            }
            if let Some(handle) = self.handle.take() {
                let _ = handle.join();
            }
        }
    }

    fn base_request(op: &str) -> WorkerRequest {
        WorkerRequest {
            op: op.into(),
            broker_pid: None,
            attach: None,
            window: None,
            action: None,
            target: None,
            visual_anchor: None,
            capture: None,
            observation_id: None,
            expected_state: None,
            expected_nodes: None,
            expected_input: None,
            delta: false,
            force_full: false,
            previous_observation_id: None,
            previous_state: None,
            previous_complete: None,
        }
    }

    #[test]
    fn probe_reports_windows_architecture_and_batched_uia_backend() {
        let value = execute(base_request("probe")).expect("Windows probe must succeed");
        assert_eq!(value["platform"], "windows");
        assert!(
            matches!(value["architecture"].as_str(), Some("x86_64" | "aarch64")),
            "unexpected Windows architecture: {:?}",
            value["architecture"]
        );
        assert_eq!(value["screen_capture"]["backend"], "print_window");
        assert_eq!(value["accessibility"]["backend"], "uia");
        assert_eq!(value["accessibility"]["cache_request"], "batched");
    }

    #[test]
    fn live_windows_qualification_print_window_uia_cache_password_and_input() {
        let fixture = TestWindow::spawn("Manvi Windows Qualification Fixture");
        let pid = std::process::id();

        // 1. Attach & verify PerMonitorV2 DPI scale and geometry.
        let mut attach_req = base_request("attach");
        attach_req.attach = Some(Attach {
            pid,
            window_id: Some(fixture.hwnd_raw),
            focus: false,
            read_only_targets: Vec::new(),
        });
        let window: Window =
            serde_json::from_value(execute(attach_req).expect("attach to fixture window"))
                .expect("decode attached Window");
        assert_eq!(window.pid, pid);
        assert_eq!(window.window_id, fixture.hwnd_raw);
        assert!(window.bounds.valid());
        assert!(
            window.scale >= 0.5 && window.scale <= 8.0,
            "unexpected PerMonitorV2 scale: {}",
            window.scale
        );

        // 2. Full bracketed observe: verifies PrintWindow PNG + batched UIA cache request + password exclusion.
        let mut obs_req = base_request("observe");
        obs_req.window = Some(window.clone());
        let obs: Observation =
            serde_json::from_value(execute(obs_req).expect("full observe on fixture window"))
                .expect("decode Observation");
        assert_eq!(obs.screenshot.mime_type, "image/png");
        assert!(!obs.screenshot.base64.is_empty());
        assert!(obs.screenshot.width > 0 && obs.screenshot.height > 0);
        assert!(!obs.nodes.is_empty());
        for node in &obs.nodes {
            assert_ne!(
                node.value.as_deref(),
                Some("TopSecretPass123!"),
                "password field value must never be exposed in UIA observation"
            );
        }

        // 3. Delta observe when unchanged: must return ObserveDelta with unchanged=true
        //    and skip the 150ms settle sleep + duplicate PNG capture.
        let fp = state_fingerprint(&obs.nodes).expect("fingerprint");
        let mut delta_req = base_request("observe");
        delta_req.window = Some(obs.window.clone());
        delta_req.delta = true;
        delta_req.previous_state = Some(fp.clone());
        delta_req.previous_observation_id = Some("obs_qualify_1".into());
        delta_req.previous_complete = Some(obs.complete);
        let started = Instant::now();
        let delta_val = execute(delta_req).expect("delta observe on unchanged fixture");
        let delta: ObserveDelta = serde_json::from_value(delta_val).expect("decode ObserveDelta");
        assert!(delta.unchanged);
        assert_eq!(delta.fingerprint, fp);
        assert_eq!(delta.observation_id, "obs_qualify_1");
        assert!(
            started.elapsed() < Duration::from_secs(2),
            "delta observe took unexpectedly long: {:?}",
            started.elapsed()
        );

        // 4. Semantic input delivery via UIA ValuePattern::SetValue on the editable text field.
        if let Some(edit_node) = obs
            .nodes
            .iter()
            .find(|n| n.role == "text_field" && n.editable && n.value.as_deref() == Some("initial"))
            .cloned()
        {
            let mut act_req = base_request("act");
            act_req.window = Some(obs.window.clone());
            act_req.action = Some(Action {
                action_id: "qualify-set-value".into(),
                observation_id: "obs_qualify_1".into(),
                target_id: edit_node.id.clone(),
                kind: ActionKind::SetValue,
                text: Some("qualified".into()),
                x: None,
                y: None,
                scroll_y: None,
                effect: Effect::Change,
                approval_id: None,
                recovery_scope: None,
            });
            act_req.target = Some(ResolvedTarget::Semantic { node: edit_node });
            act_req.expected_nodes = Some(obs.nodes.clone());
            act_req.expected_state = Some(fp);
            let receipt: Receipt =
                serde_json::from_value(execute(act_req).expect("semantic SetValue action"))
                    .expect("decode Receipt");
            assert_eq!(receipt.delivery, Delivery::Sent);

            // Re-observe to confirm the text field updated.
            let mut verify_req = base_request("observe");
            verify_req.window = Some(obs.window);
            let after: Observation =
                serde_json::from_value(execute(verify_req).expect("re-observe after SetValue"))
                    .expect("decode post-act Observation");
            assert!(
                after
                    .nodes
                    .iter()
                    .any(|n| n.value.as_deref() == Some("qualified")),
                "expected edit field value to update to 'qualified'"
            );
        }
    }
}
