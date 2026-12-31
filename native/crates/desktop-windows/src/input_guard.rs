//! Bounded Windows external-input admission guard backed by `GetLastInputInfo`.
//!
//! Stores only the 32-bit `LASTINPUTINFO.dwTime` tick count — never keycodes,
//! text, pointer coordinates, or persistent background hooks. It is not a
//! continuous listener and does not classify synthetic input from other
//! applications.
use desktop_core::{InputStamp, Result};

#[cfg(target_os = "windows")]
use desktop_core::err;
#[cfg(target_os = "windows")]
use std::mem::size_of;
#[cfg(target_os = "windows")]
use windows::Win32::UI::Input::KeyboardAndMouse::{GetLastInputInfo, LASTINPUTINFO};

#[cfg(target_os = "windows")]
pub(crate) fn snapshot() -> Result<InputStamp> {
    let mut info = LASTINPUTINFO {
        cbSize: size_of::<LASTINPUTINFO>() as u32,
        dwTime: 0,
    };
    if !unsafe { GetLastInputInfo(&mut info) }.as_bool() {
        return Err(err(
            "input_guard_unavailable",
            "Windows last-input timestamp is unavailable",
        ));
    }
    Ok(InputStamp::windows_last_input(info.dwTime))
}

pub(crate) fn compare(expected: &InputStamp, actual: &InputStamp) -> Result<()> {
    expected.compare_windows(actual)
}

#[cfg(target_os = "windows")]
pub(crate) fn check(expected: &InputStamp) -> Result<()> {
    compare(expected, &snapshot()?)
}

#[cfg(test)]
mod tests {
    use super::compare;
    use desktop_core::{
        Bounds, CaptureSource, Delivery, InputStamp, Node, NodeHandle, OBSERVE_SETTLE_MS, Result,
        Screenshot, SettlePolicy, TreeRead, Window, observe_bracketed, settle_attach,
    };
    use std::collections::VecDeque;

    #[test]
    fn compare_detects_tick_change_and_wraparound_without_leaking_ticks() {
        let baseline = InputStamp::windows_last_input(u32::MAX);
        compare(&baseline, &baseline).unwrap();

        let wrapped = InputStamp::windows_last_input(0);
        let err = compare(&baseline, &wrapped).unwrap_err();
        assert_eq!(err.code, "external_interaction");
        assert_eq!(err.delivery, Delivery::NotSent);
        assert!(!err.message.contains("4294967295"));
    }

    #[test]
    fn compare_rejects_non_windows_stamp_variant() {
        let win = InputStamp::windows_last_input(100);
        let mac = InputStamp::MacosHid { counters: [0; 15] };
        assert_eq!(
            compare(&win, &mac).unwrap_err().code,
            "input_guard_mismatch"
        );
    }

    struct MockWindowsSource {
        window: Window,
        trees: VecDeque<TreeRead>,
        last: Option<TreeRead>,
        clock: u64,
        walks: usize,
        images: usize,
        pauses: Vec<u64>,
    }

    impl MockWindowsSource {
        fn new(trees: Vec<TreeRead>) -> Self {
            Self {
                window: Window {
                    pid: 4242,
                    window_id: 0x0012_3456,
                    title: "Jarvis Bank".into(),
                    process_identity: r"4242:1337000000:C:\Program Files\Jarvis\jarvis-bank.exe"
                        .into(),
                    bounds: Bounds {
                        x: 100.0,
                        y: 100.0,
                        width: 1200.0,
                        height: 800.0,
                    },
                    foreground: true,
                    scale: 1.5,
                },
                trees: trees.into(),
                last: None,
                clock: 5_000,
                walks: 0,
                images: 0,
                pauses: Vec::new(),
            }
        }
    }

    impl CaptureSource for MockWindowsSource {
        fn window(&mut self) -> Result<Window> {
            Ok(self.window.clone())
        }
        fn tree(&mut self, _window: &Window) -> Result<TreeRead> {
            self.walks += 1;
            if let Some(next) = self.trees.pop_front() {
                self.last = Some(next);
            }
            Ok(self.last.clone().expect("scripted tree"))
        }
        fn image(&mut self, _window: &Window) -> Result<(Window, Screenshot)> {
            self.images += 1;
            Ok((
                self.window.clone(),
                Screenshot {
                    mime_type: "image/png".into(),
                    base64: "AAAA".into(),
                    width: 1200,
                    height: 800,
                    delta_rect: None,
                },
            ))
        }
        fn now_ms(&self) -> u64 {
            self.clock
        }
        fn pause_ms(&mut self, ms: u64) {
            self.pauses.push(ms);
            self.clock += ms;
        }
    }

    fn tree_read(count: usize) -> TreeRead {
        let nodes = (0..count)
            .map(|i| Node {
                id: format!("n{i}"),
                role: "button".into(),
                name: format!("Control {i}"),
                value: None,
                identifier: None,
                parent: None,
                bounds: Some(Bounds {
                    x: 120.0,
                    y: 120.0 + (i as f64) * 30.0,
                    width: 100.0,
                    height: 24.0,
                }),
                enabled: true,
                editable: false,
                actions: vec!["press".into()],
                handle: NodeHandle::os_path(vec![i as u32]),
                ..Node::default()
            })
            .collect();
        TreeRead {
            nodes,
            complete: true,
            foreground: true,
        }
    }

    #[test]
    fn windows_capture_source_settles_attach_and_brackets_observation() {
        let mut src = MockWindowsSource::new(vec![tree_read(4), tree_read(5), tree_read(5)]);
        let window = src.window.clone();
        let settled = settle_attach(
            &mut src,
            &window,
            SettlePolicy {
                interval_ms: 150,
                deadline_ms: 3_000,
                stable_intervals: 1,
            },
            true,
        )
        .unwrap();
        assert_eq!(settled.nodes.len(), 5);
        assert_eq!(src.walks, 3);
        assert_eq!(src.images, 0);

        let mut obs_src = MockWindowsSource::new(vec![tree_read(5)]);
        let expected_id = obs_src.window.process_identity.clone();
        let obs = observe_bracketed(&mut obs_src, &expected_id).unwrap();
        assert_eq!(obs.nodes.len(), 5);
        assert_eq!(obs_src.walks, 2);
        assert_eq!(obs_src.images, 1);
        assert_eq!(obs_src.pauses, vec![OBSERVE_SETTLE_MS]);
    }
}
