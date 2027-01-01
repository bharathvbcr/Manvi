#![forbid(unsafe_code)]

//! Internal continuous capture worker and bounded observation ring for `manvi-desktop`.
//!
//! Grabs raw RGB frames from an OS-neutral [`FrameSource`] (macOS ScreenCaptureKit,
//! Linux X11, or future Wayland/Windows backends), diffs them with [`RegionDelta`]
//! before encoding, skips PNG encoding when unchanged while advancing `verified_t`,
//! and emits a full heartbeat frame after 1 second with `changed_rect: []`.

use crate::region_delta::{DeltaDecision, RegionDelta, encode_rgb_png, encode_rgb_region_png};
use desktop_core::{Result, now_ms};
use image::RgbImage;
use std::{
    collections::VecDeque,
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
    thread::{self, JoinHandle},
    time::Duration,
};

const DEFAULT_RING_CAPACITY: usize = 4;

/// A raw RGB frame grabbed from a native OS capture backend.
#[derive(Debug, Clone)]
pub struct RawFrame {
    pub width: u32,
    pub height: u32,
    pub rgb: Vec<u8>,
    pub captured_at_ms: u64,
}

/// Platform-neutral source of raw RGB frames for the continuous capture worker.
pub trait FrameSource: Send + 'static {
    fn grab(&mut self) -> Result<RawFrame>;
}

/// One encoded entry stored in the broker's bounded observation ring.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CaptureRingEntry {
    pub sequence: u64,
    pub width: u32,
    pub height: u32,
    pub captured_at_ms: u64,
    pub verified_t: u64,
    /// `[x, y, w, h]` for keyframe/region, or empty `[]` for heartbeat.
    pub changed_rect: Vec<u32>,
    /// Present only when `png_bytes` is a cropped region rather than a full frame.
    pub delta_rect: Option<[u32; 4]>,
    pub heartbeat: bool,
    pub png_bytes: Vec<u8>,
}

/// Bounded ring buffer holding recent delta-encoded capture entries.
#[derive(Debug)]
pub struct CaptureRing {
    capacity: usize,
    entries: VecDeque<CaptureRingEntry>,
    next_sequence: u64,
}

impl CaptureRing {
    pub fn new(capacity: usize) -> Self {
        Self {
            capacity: capacity.max(1),
            entries: VecDeque::with_capacity(capacity.max(1)),
            next_sequence: 0,
        }
    }

    pub fn push(&mut self, mut entry: CaptureRingEntry) {
        self.next_sequence += 1;
        entry.sequence = self.next_sequence;
        if self.entries.len() >= self.capacity {
            self.entries.pop_front();
        }
        self.entries.push_back(entry);
    }

    pub fn update_verified_t(&mut self, verified_t: u64) {
        if let Some(newest) = self.entries.back_mut() {
            newest.verified_t = verified_t;
        }
    }

    pub fn latest(&self) -> Option<CaptureRingEntry> {
        self.entries.back().cloned()
    }
}

/// Runs one capture-and-diff step against `delta` and `ring`.
/// Skips PNG encoding entirely when `RegionDelta` reports `Unchanged`, updating
/// only the newest ring entry's `verified_t`.
pub fn step_capture(
    frame: RawFrame,
    delta: &mut RegionDelta,
    ring: &mut CaptureRing,
) -> Result<DeltaDecision> {
    let ts = if frame.captured_at_ms > 0 {
        frame.captured_at_ms
    } else {
        now_ms()
    };
    let decision = delta.diff_rgb(frame.width, frame.height, &frame.rgb, ts)?;
    match &decision {
        DeltaDecision::Unchanged { verified_t } => {
            ring.update_verified_t(*verified_t);
        }
        DeltaDecision::Keyframe {
            width,
            height,
            verified_t,
        } => {
            let img = RgbImage::from_raw(*width, *height, frame.rgb)
                .ok_or_else(|| desktop_core::err("invalid_image", "Invalid RGB frame buffer"))?;
            let png_bytes = encode_rgb_png(&img)?;
            ring.push(CaptureRingEntry {
                sequence: 0,
                width: *width,
                height: *height,
                captured_at_ms: ts,
                verified_t: *verified_t,
                changed_rect: vec![0, 0, *width, *height],
                delta_rect: None,
                heartbeat: false,
                png_bytes,
            });
        }
        DeltaDecision::Heartbeat {
            width,
            height,
            verified_t,
        } => {
            let img = RgbImage::from_raw(*width, *height, frame.rgb)
                .ok_or_else(|| desktop_core::err("invalid_image", "Invalid RGB frame buffer"))?;
            let png_bytes = encode_rgb_png(&img)?;
            ring.push(CaptureRingEntry {
                sequence: 0,
                width: *width,
                height: *height,
                captured_at_ms: ts,
                verified_t: *verified_t,
                changed_rect: Vec::new(),
                delta_rect: None,
                heartbeat: true,
                png_bytes,
            });
        }
        DeltaDecision::Region { rect, verified_t } => {
            let img = RgbImage::from_raw(frame.width, frame.height, frame.rgb)
                .ok_or_else(|| desktop_core::err("invalid_image", "Invalid RGB frame buffer"))?;
            let png_bytes = encode_rgb_region_png(&img, *rect)?;
            ring.push(CaptureRingEntry {
                sequence: 0,
                width: frame.width,
                height: frame.height,
                captured_at_ms: ts,
                verified_t: *verified_t,
                changed_rect: rect.to_vec(),
                delta_rect: Some(*rect),
                heartbeat: false,
                png_bytes,
            });
        }
    }
    Ok(decision)
}

/// Background continuous capture worker owned by a broker session.
#[allow(dead_code)]
pub struct CaptureWorker {
    stop: Arc<AtomicBool>,
    ring: Arc<Mutex<CaptureRing>>,
    handle: Option<JoinHandle<()>>,
}

#[allow(dead_code)]
impl CaptureWorker {
    pub fn spawn<S: FrameSource>(mut source: S, interval: Duration) -> Self {
        let stop = Arc::new(AtomicBool::new(false));
        let ring = Arc::new(Mutex::new(CaptureRing::new(DEFAULT_RING_CAPACITY)));
        let thread_stop = Arc::clone(&stop);
        let thread_ring = Arc::clone(&ring);

        let handle = thread::spawn(move || {
            let mut delta = RegionDelta::new();
            while !thread_stop.load(Ordering::Relaxed) {
                if let Ok(frame) = source.grab()
                    && let Ok(mut guard) = thread_ring.lock()
                {
                    let _ignored = step_capture(frame, &mut delta, &mut guard);
                }
                if !interval.is_zero() {
                    thread::sleep(interval);
                }
            }
        });

        Self {
            stop,
            ring,
            handle: Some(handle),
        }
    }

    pub fn latest(&self) -> Option<CaptureRingEntry> {
        self.ring.lock().ok().and_then(|g| g.latest())
    }

    pub fn stop(&mut self) {
        self.stop.store(true, Ordering::Relaxed);
        if let Some(handle) = self.handle.take() {
            let _joined = handle.join();
        }
    }
}

impl Drop for CaptureWorker {
    fn drop(&mut self) {
        self.stop();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn frame(width: u32, height: u32, color: [u8; 3], ts: u64) -> RawFrame {
        let mut rgb = vec![0u8; (width as usize) * (height as usize) * 3];
        for px in rgb.as_chunks_mut::<3>().0 {
            px.copy_from_slice(&color);
        }
        RawFrame {
            width,
            height,
            rgb,
            captured_at_ms: ts,
        }
    }

    #[test]
    fn worker_step_skips_unchanged_updates_verified_t_and_emits_heartbeat() {
        let mut delta = RegionDelta::new();
        let mut ring = CaptureRing::new(4);

        // 1. Keyframe
        let d1 = step_capture(frame(64, 64, [10, 20, 30], 1_000), &mut delta, &mut ring).unwrap();
        assert!(matches!(d1, DeltaDecision::Keyframe { .. }));
        let e1 = ring.latest().unwrap();
        assert_eq!(e1.sequence, 1);
        assert_eq!(e1.verified_t, 1_000);
        assert_eq!(e1.changed_rect, vec![0, 0, 64, 64]);
        assert!(!e1.heartbeat);
        assert!(!e1.png_bytes.is_empty());

        // 2. Unchanged -> no new ring entry, verified_t updated in place
        let d2 = step_capture(frame(64, 64, [10, 20, 30], 1_400), &mut delta, &mut ring).unwrap();
        assert!(matches!(d2, DeltaDecision::Unchanged { verified_t: 1_400 }));
        let e2 = ring.latest().unwrap();
        assert_eq!(e2.sequence, 1);
        assert_eq!(e2.verified_t, 1_400);

        // 3. Small region change -> cropped PNG smaller than full frame
        let mut patched = frame(64, 64, [10, 20, 30], 1_600);
        for y in 4..12 {
            for x in 4..12 {
                let idx = (y * 64 + x) * 3;
                patched.rgb[idx..idx + 3].copy_from_slice(&[240, 240, 240]);
            }
        }
        let d3 = step_capture(patched.clone(), &mut delta, &mut ring).unwrap();
        assert_eq!(
            d3,
            DeltaDecision::Region {
                rect: [4, 4, 8, 8],
                verified_t: 1_600,
            }
        );
        let e3 = ring.latest().unwrap();
        assert_eq!(e3.sequence, 2);
        assert_eq!(e3.delta_rect, Some([4, 4, 8, 8]));
        assert_eq!(e3.changed_rect, vec![4, 4, 8, 8]);
        assert!(!e3.heartbeat);

        // 4. Unchanged for 1 second -> heartbeat with changed_rect: []
        patched.captured_at_ms = 2_600;
        let d4 = step_capture(patched, &mut delta, &mut ring).unwrap();
        assert!(matches!(
            d4,
            DeltaDecision::Heartbeat {
                verified_t: 2_600,
                ..
            }
        ));
        let e4 = ring.latest().unwrap();
        assert_eq!(e4.sequence, 3);
        assert!(e4.changed_rect.is_empty());
        assert!(e4.delta_rect.is_none());
        assert!(e4.heartbeat);
        assert!(!e4.png_bytes.is_empty());
    }

    struct ScriptedSource {
        frames: VecDeque<RawFrame>,
    }

    impl FrameSource for ScriptedSource {
        fn grab(&mut self) -> Result<RawFrame> {
            self.frames
                .pop_front()
                .ok_or_else(|| desktop_core::err("eof", "No more scripted frames"))
        }
    }

    #[test]
    fn background_worker_populates_ring_and_stops_cleanly() {
        let source = ScriptedSource {
            frames: VecDeque::from(vec![
                frame(32, 32, [5, 5, 5], 100),
                frame(32, 32, [5, 5, 5], 500),
            ]),
        };
        let mut worker = CaptureWorker::spawn(source, Duration::from_millis(5));
        let deadline = std::time::Instant::now() + Duration::from_secs(2);
        while std::time::Instant::now() < deadline {
            if let Some(entry) = worker.latest()
                && entry.verified_t == 500
            {
                break;
            }
            thread::sleep(Duration::from_millis(5));
        }
        let latest = worker
            .latest()
            .expect("ring populated by background worker");
        assert_eq!(latest.sequence, 1);
        assert_eq!(latest.verified_t, 500);
        worker.stop();
    }
}
