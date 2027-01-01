//! The highlight a guide session draws over its window, and the loop of the
//! helper process that owns it. Each platform supplies the drawing.
use crate::{Bounds, MAX_REQUEST_BYTES, Response, Result, err, now_ms};
use serde::{Deserialize, Serialize};
use std::{
    io::{BufRead, BufReader, Read, Write},
    sync::mpsc::{self, RecvTimeoutError},
    thread,
    time::{Duration, Instant},
};

/// How often a surface may handle its window events while no request arrives.
const PUMP_INTERVAL: Duration = Duration::from_millis(50);
/// The side of the box around a marked point.
const POINTER_SIZE: f64 = 24.0;
const AMBER: [u8; 3] = [0xFF, 0xB3, 0x00];

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum OverlayVerb {
    Highlight,
    Pointer,
    Callout,
    Clear,
}

/// What a guide session is asked to mark on the desktop. Every command takes
/// the place of what was shown before it.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct OverlayCommand {
    pub action_id: String,
    /// When given, the observation the geometry was read from, which must
    /// still be the current one.
    #[serde(default)]
    pub observation_id: Option<String>,
    pub verb: OverlayVerb,
    #[serde(default)]
    pub bounds: Option<Bounds>,
    #[serde(default)]
    pub x: Option<f64>,
    #[serde(default)]
    pub y: Option<f64>,
    #[serde(default)]
    pub label: Option<String>,
    /// The tint as `#RRGGBB`; anything else is drawn in the default amber.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub color: Option<String>,
    /// How long the mark stays; without it, or at 0, until the next command.
    #[serde(default)]
    pub duration_ms: Option<u64>,
}

impl OverlayCommand {
    pub fn validate(&self) -> Result<()> {
        if self.action_id.is_empty() || self.action_id.len() > 160 || self.action_id.contains('\0')
        {
            return Err(err(
                "invalid_overlay",
                "Overlay action_id must be nonempty, bounded, and contain no NUL",
            ));
        }
        if self
            .observation_id
            .as_deref()
            .is_some_and(|s| s.len() > 160 || s.contains('\0'))
        {
            return Err(err(
                "invalid_overlay",
                "Overlay observation_id must be bounded and contain no NUL",
            ));
        }
        if self
            .label
            .as_deref()
            .is_some_and(|s| s.len() > 1024 || s.contains('\0'))
        {
            return Err(err(
                "invalid_overlay",
                "Overlay label must be bounded and contain no NUL",
            ));
        }
        if self
            .color
            .as_deref()
            .is_some_and(|s| s.len() > 32 || s.contains('\0'))
        {
            return Err(err(
                "invalid_overlay",
                "Overlay color must be bounded and contain no NUL",
            ));
        }
        if let Some(b) = self.bounds
            && !b.valid()
        {
            return Err(err(
                "invalid_overlay",
                "Overlay bounds must be finite with positive width and height",
            ));
        }
        if self.x.is_some() != self.y.is_some() {
            return Err(err(
                "invalid_overlay",
                "Overlay x and y coordinates must be provided together",
            ));
        }
        if self.x.is_some_and(|v| !v.is_finite()) || self.y.is_some_and(|v| !v.is_finite()) {
            return Err(err("invalid_overlay", "Overlay coordinates must be finite"));
        }
        match self.verb {
            OverlayVerb::Highlight => {
                if self.bounds.is_none() {
                    return Err(err(
                        "invalid_overlay",
                        "Highlight overlay requires valid bounds",
                    ));
                }
            }
            OverlayVerb::Pointer => {
                if self.x.is_none() && self.bounds.is_none() {
                    return Err(err(
                        "invalid_overlay",
                        "Pointer overlay requires coordinates or bounds",
                    ));
                }
            }
            OverlayVerb::Callout => {
                if self.label.as_deref().is_none_or(|s| s.trim().is_empty()) {
                    return Err(err(
                        "invalid_overlay",
                        "Callout overlay requires a non-empty label",
                    ));
                }
                if self.bounds.is_none() && self.x.is_none() {
                    return Err(err(
                        "invalid_overlay",
                        "Callout overlay requires bounds or coordinates",
                    ));
                }
            }
            OverlayVerb::Clear => {}
        }
        Ok(())
    }

    /// The box to mark, or none to clear. A bare point gets a small box around
    /// it. A pointer prefers its exact point; anything else the bounds it names.
    pub fn frame(&self) -> Option<Bounds> {
        let point = self.x.zip(self.y).map(|(x, y)| Bounds {
            x: x - POINTER_SIZE / 2.0,
            y: y - POINTER_SIZE / 2.0,
            width: POINTER_SIZE,
            height: POINTER_SIZE,
        });
        match self.verb {
            OverlayVerb::Clear => None,
            OverlayVerb::Pointer => point.or(self.bounds),
            OverlayVerb::Highlight | OverlayVerb::Callout => self.bounds.or(point),
        }
    }

    /// The requested `#RRGGBB` tint, or the default amber.
    pub fn rgb(&self) -> [u8; 3] {
        self.color
            .as_deref()
            .and_then(|s| s.strip_prefix('#'))
            .filter(|s| s.len() == 6 && s.bytes().all(|b| b.is_ascii_hexdigit()))
            .and_then(|s| u32::from_str_radix(s, 16).ok())
            .map_or(AMBER, |v| {
                let [_, r, g, b] = v.to_be_bytes();
                [r, g, b]
            })
    }

    /// The answer to this command once it is carried out.
    pub fn receipt(&self) -> OverlayReceipt {
        OverlayReceipt {
            action_id: self.action_id.clone(),
            verb: self.verb,
            rendered: self.verb != OverlayVerb::Clear,
            click_through: true,
            focus_preserved: true,
            dispatched_at_ms: now_ms(),
        }
    }
}

/// Every [`OverlaySurface`] takes no input and no focus, which the receipt says.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OverlayReceipt {
    pub action_id: String,
    pub verb: OverlayVerb,
    /// Whether a mark is on the screen now.
    pub rendered: bool,
    pub click_through: bool,
    pub focus_preserved: bool,
    pub dispatched_at_ms: u64,
}

/// What an [`OverlaySurface`] has to put on the screen.
#[derive(Debug, Clone, PartialEq)]
pub struct OverlayFrame {
    /// The target, in desktop coordinates.
    pub bounds: Bounds,
    pub label: String,
    pub rgb: [u8; 3],
}

/// Where an overlay window and its two parts go: the box always exactly on the
/// target, the label wherever the screen has room for it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OverlayLayout {
    /// Screen position and size of the window that holds both parts.
    pub x: i32,
    pub y: i32,
    pub width: i32,
    pub height: i32,
    /// Offsets of the box and the label from the top of that window.
    pub box_y: i32,
    pub label_y: i32,
    pub box_height: i32,
    /// 0 without a label.
    pub label_height: i32,
}

impl OverlayFrame {
    /// Lays the label out above the target, below it when the screen between
    /// `screen_top` and `screen_bottom` ends first, and over its upper edge when
    /// neither side has room. The screen's top is negative on a monitor placed
    /// above the primary one.
    pub fn layout(&self, label_height: i32, screen_top: i32, screen_bottom: i32) -> OverlayLayout {
        let label_height = if self.label.is_empty() {
            0
        } else {
            label_height
        };
        let top = self.bounds.y.round() as i32;
        let box_height = (self.bounds.height.round() as i32).max(4);
        let above = top.saturating_sub(label_height) >= screen_top;
        let below = top.saturating_add(box_height).saturating_add(label_height) <= screen_bottom;
        let (y, height, box_y, label_y) = if above {
            let y = top.saturating_sub(label_height);
            (y, box_height.saturating_add(label_height), label_height, 0)
        } else if below {
            (top, box_height.saturating_add(label_height), 0, box_height)
        } else {
            (top, box_height.max(label_height), 0, 0)
        };
        OverlayLayout {
            x: self.bounds.x.round() as i32,
            y,
            width: (self.bounds.width.round() as i32).max(4),
            height,
            box_y,
            label_y,
            box_height,
            label_height,
        }
    }

    /// Whether text on the tint is readable in black rather than in white.
    pub fn dark_ink(&self) -> bool {
        let [r, g, b] = self.rgb.map(u32::from);
        r * 3 + g * 6 + b > 1_280
    }
}

/// A click-through window that marks a place on the desktop.
pub trait OverlaySurface {
    /// Draws `frame`, instead of what was drawn before.
    fn show(&mut self, frame: &OverlayFrame) -> Result<()>;
    fn clear(&mut self);
    /// Handles pending window events.
    fn pump(&mut self) {}
}

/// Carries out one command, and says when its mark is to go away.
fn answer(
    surface: &mut impl OverlaySurface,
    line: &[u8],
) -> Result<(OverlayReceipt, Option<Instant>)> {
    let command: OverlayCommand =
        serde_json::from_slice(line).map_err(|e| err("invalid_overlay", e.to_string()))?;
    command.validate()?;
    let Some(bounds) = command.frame() else {
        surface.clear();
        return Ok((command.receipt(), None));
    };
    surface.show(&OverlayFrame {
        bounds,
        label: command.label.clone().unwrap_or_default(),
        rgb: command.rgb(),
    })?;
    let expires = command
        .duration_ms
        .filter(|ms| *ms > 0)
        .and_then(|ms| Instant::now().checked_add(Duration::from_millis(ms)));
    Ok((command.receipt(), expires))
}

/// Answers one [`OverlayCommand`] per line of `input` until it ends, and keeps the
/// surface's events flowing in between.
pub fn serve_overlay(
    surface: &mut impl OverlaySurface,
    input: impl Read + Send + 'static,
    mut output: impl Write,
) -> Result<()> {
    let (tx, rx) = mpsc::sync_channel::<Vec<u8>>(1);
    // A read cannot be interrupted, so it has a thread that ends with the input.
    let _reader = thread::spawn(move || {
        let mut input = BufReader::new(input);
        loop {
            let mut line = Vec::new();
            let limit = MAX_REQUEST_BYTES as u64;
            match input.by_ref().take(limit).read_until(b'\n', &mut line) {
                Ok(read) if read > 0 && line.ends_with(b"\n") => {
                    if tx.send(line).is_err() {
                        return;
                    }
                }
                _ => return,
            }
        }
    });
    let mut expires: Option<Instant> = None;
    loop {
        if expires.is_some_and(|at| Instant::now() >= at) {
            surface.clear();
            expires = None;
        }
        surface.pump();
        let line = match rx.recv_timeout(PUMP_INTERVAL) {
            Ok(line) => line,
            Err(RecvTimeoutError::Timeout) => continue,
            Err(RecvTimeoutError::Disconnected) => break,
        };
        let reply = match answer(surface, &line) {
            Ok((receipt, until)) => {
                expires = until;
                let value = serde_json::to_value(receipt)
                    .map_err(|e| err("serialization", e.to_string()))?;
                Response::success("overlay", value)
            }
            Err(e) => Response::failure("overlay", e),
        };
        surface.pump();
        let mut bytes =
            serde_json::to_vec(&reply).map_err(|e| err("serialization", e.to_string()))?;
        bytes.push(b'\n');
        output
            .write_all(&bytes)
            .and_then(|()| output.flush())
            .map_err(|e| err("transport", e.to_string()))?;
    }
    surface.clear();
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn shown(label: &str) -> OverlayCommand {
        OverlayCommand {
            action_id: "guide:1".into(),
            observation_id: None,
            verb: OverlayVerb::Highlight,
            bounds: Some(Bounds {
                x: 10.0,
                y: 20.0,
                width: 120.0,
                height: 36.0,
            }),
            x: None,
            y: None,
            label: Some(label.into()),
            color: None,
            duration_ms: None,
        }
    }

    #[test]
    fn overlay_command_validation_enforces_verb_contracts() {
        let highlight = shown("Click Submit");
        let bare = OverlayCommand {
            bounds: None,
            label: None,
            ..highlight.clone()
        };
        let verb = |verb, base: &OverlayCommand| OverlayCommand {
            verb,
            ..base.clone()
        };
        let at = OverlayCommand {
            x: Some(5.0),
            y: Some(6.0),
            ..bare.clone()
        };
        for valid in [
            highlight.clone(),
            verb(OverlayVerb::Clear, &bare),
            verb(OverlayVerb::Pointer, &at),
            verb(OverlayVerb::Callout, &highlight),
        ] {
            valid.validate().unwrap();
        }
        let mut flat = highlight.clone();
        flat.bounds.as_mut().unwrap().width = 0.0;
        let mut half = verb(OverlayVerb::Pointer, &at);
        half.y = None;
        let mut unnamed = highlight.clone();
        unnamed.action_id.clear();
        for invalid in [
            bare.clone(),
            verb(OverlayVerb::Pointer, &bare),
            verb(OverlayVerb::Callout, &at),
            verb(OverlayVerb::Callout, &shown("  ")),
            shown("Click\0Submit"),
            shown(&"a".repeat(1025)),
            flat,
            half,
            unnamed,
        ] {
            assert_eq!(invalid.validate().unwrap_err().code, "invalid_overlay");
        }
    }

    #[test]
    fn a_point_is_marked_by_a_box_around_it() {
        let pointer = OverlayCommand {
            verb: OverlayVerb::Pointer,
            bounds: None,
            x: Some(100.0),
            y: Some(50.0),
            ..shown("")
        };
        let frame = pointer.frame().unwrap();
        assert_eq!((frame.x, frame.y), (88.0, 38.0));
        assert_eq!((frame.width, frame.height), (POINTER_SIZE, POINTER_SIZE));
        // With both given, a pointer goes to its point and a highlight to its box.
        let both = OverlayCommand {
            bounds: shown("").bounds,
            ..pointer
        };
        assert_eq!(both.frame(), Some(frame));
        let highlight = OverlayCommand {
            verb: OverlayVerb::Highlight,
            ..both
        };
        assert_eq!(highlight.frame(), highlight.bounds);
    }

    #[test]
    fn a_color_tints_the_mark_and_anything_else_is_amber() {
        let tinted = |color: &str| OverlayCommand {
            color: Some(color.into()),
            ..shown("")
        };
        assert_eq!(shown("").rgb(), AMBER);
        assert_eq!(tinted("#0a80fF").rgb(), [0x0A, 0x80, 0xFF]);
        for odd in ["blue", "#0a80f", "#0a80fff", "#+a80ff", "0a80ff"] {
            tinted(odd).validate().unwrap();
            assert_eq!(tinted(odd).rgb(), AMBER, "{odd}");
        }
        for bad in ["#0a80f\0".to_string(), "#".repeat(33)] {
            assert_eq!(tinted(&bad).validate().unwrap_err().code, "invalid_overlay");
        }
    }

    #[test]
    fn overlay_box_stays_on_its_target_wherever_the_label_goes() {
        let at = |y: f64, height: f64, label: &str| OverlayFrame {
            bounds: Bounds {
                x: 40.0,
                y,
                width: 200.0,
                height,
            },
            label: label.into(),
            rgb: AMBER,
        };
        // (frame, screen top, window y, box offset, label offset)
        for (frame, screen_top, y, box_y, label_y) in [
            (at(300.0, 30.0, "Press"), 0, 278, 22, 0),
            // No room above: the label goes below and the box does not move.
            (at(4.0, 30.0, "Press"), 0, 4, 0, 30),
            // A monitor above the primary one has room at negative coordinates.
            (at(-500.0, 30.0, "Press"), -1080, -522, 22, 0),
            (at(-1078.0, 30.0, "Press"), -1080, -1078, 0, 30),
            // A target as tall as the screen gets its label over the upper edge.
            (at(0.0, 1080.0, "Press"), 0, 0, 0, 0),
            (at(4.0, 30.0, ""), 0, 4, 0, 0),
        ] {
            let layout = frame.layout(22, screen_top, screen_top + 1080);
            assert_eq!(
                (layout.y, layout.box_y, layout.label_y),
                (y, box_y, label_y),
                "{frame:?}"
            );
            assert_eq!(f64::from(layout.y + layout.box_y), frame.bounds.y);
            assert_eq!(f64::from(layout.box_height), frame.bounds.height);
            assert!(layout.height >= layout.box_y + layout.box_height);
            assert!(layout.height >= layout.label_y + layout.label_height);
            let label = layout.y + layout.label_y;
            assert!(label >= screen_top && label + layout.label_height <= screen_top + 1080);
        }
    }

    #[test]
    fn a_mark_goes_away_after_its_duration() {
        struct Timed(mpsc::Sender<()>);
        impl OverlaySurface for Timed {
            fn show(&mut self, _: &OverlayFrame) -> Result<()> {
                Ok(())
            }
            fn clear(&mut self) {
                let _ = self.0.send(());
            }
        }
        let (tx, rx) = mpsc::channel();
        let (input, mut request) = std::io::pipe().unwrap();
        let loop_ = thread::spawn(move || {
            serve_overlay(&mut Timed(tx), input, std::io::sink()).unwrap();
        });
        let brief = OverlayCommand {
            duration_ms: Some(1),
            ..shown("brief")
        };
        let mut line = serde_json::to_vec(&brief).unwrap();
        line.push(b'\n');
        request.write_all(&line).unwrap();
        // The input is still open, so only the duration can have cleared it.
        rx.recv_timeout(Duration::from_secs(10)).unwrap();
        drop(request);
        loop_.join().unwrap();
    }

    #[test]
    fn the_loop_answers_every_line_and_clears_at_the_end() {
        #[derive(Default)]
        struct Fake(Vec<String>);
        impl OverlaySurface for Fake {
            fn show(&mut self, frame: &OverlayFrame) -> Result<()> {
                self.0.push(frame.label.clone());
                if frame.label == "refused" {
                    return Err(err("native_api", "no"));
                }
                Ok(())
            }
            fn clear(&mut self) {
                self.0.push("cleared".into());
            }
        }
        let mut input = Vec::new();
        for overlay in [shown("one"), shown("refused")] {
            input.extend(serde_json::to_vec(&overlay).unwrap());
            input.push(b'\n');
        }
        input.extend(b"{\"action_id\":\"guide:2\",\"verb\":\"clear\"}\nnot json\n");
        let mut surface = Fake::default();
        let mut output = Vec::new();
        serve_overlay(&mut surface, std::io::Cursor::new(input), &mut output).unwrap();
        assert_eq!(surface.0, ["one", "refused", "cleared", "cleared"]);
        let codes: Vec<_> = String::from_utf8(output)
            .unwrap()
            .lines()
            .map(|l| serde_json::from_str::<Response>(l).unwrap())
            .map(|r| r.error.map_or_else(|| "ok".into(), |e| e.code))
            .collect();
        assert_eq!(codes, ["ok", "native_api", "ok", "invalid_overlay"]);
    }
}
