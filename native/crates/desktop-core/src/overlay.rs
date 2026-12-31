//! The highlight a guide session draws over its window, and the loop of the
//! helper process that owns it. Each platform supplies the drawing.
use crate::{Bounds, DesktopError, MAX_REQUEST_BYTES, MAX_TEXT_BYTES, Response, Result, err};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::{
    io::{BufRead, BufReader, Read, Write},
    sync::mpsc::{self, RecvTimeoutError},
    thread,
    time::Duration,
};

/// How often a surface may handle its window events while no request arrives.
const PUMP_INTERVAL: Duration = Duration::from_millis(50);

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Overlay {
    #[serde(default)]
    pub bounds: Option<Bounds>,
    #[serde(default)]
    pub label: String,
    #[serde(default)]
    pub clear: bool,
}

impl Overlay {
    pub fn validate(&self) -> Result<()> {
        if self.label.len() > MAX_TEXT_BYTES || self.label.contains('\0') {
            return Err(err(
                "invalid_overlay",
                "Overlay label exceeds limit or contains a NUL",
            ));
        }
        if self.clear {
            return Ok(());
        }
        let bounds = self.bounds.ok_or_else(|| {
            err(
                "invalid_overlay",
                "Overlay bounds are required unless clearing",
            )
        })?;
        if !bounds.valid() {
            return Err(err(
                "invalid_overlay",
                "Overlay bounds must be finite and positive",
            ));
        }
        Ok(())
    }
}

/// A click-through window that marks a place on the desktop.
pub trait OverlaySurface {
    /// Draws a frame around `bounds` (desktop coordinates) with `label` at it,
    /// instead of what was drawn before.
    fn show(&mut self, bounds: Bounds, label: &str) -> Result<()>;
    fn clear(&mut self);
    /// Handles pending window events.
    fn pump(&mut self) {}
}

fn answer(surface: &mut impl OverlaySurface, line: &[u8]) -> Result<Value> {
    let overlay: Overlay = serde_json::from_slice(line)
        .map_err(|e| DesktopError::new("invalid_overlay", e.to_string()))?;
    overlay.validate()?;
    match overlay.bounds {
        Some(bounds) if !overlay.clear => {
            surface.show(bounds, &overlay.label)?;
            Ok(json!({"shown": true}))
        }
        _ => {
            surface.clear();
            Ok(json!({"cleared": true}))
        }
    }
}

/// Answers one [`Overlay`] per line of `input` until it ends, and keeps the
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
    loop {
        surface.pump();
        let line = match rx.recv_timeout(PUMP_INTERVAL) {
            Ok(line) => line,
            Err(RecvTimeoutError::Timeout) => continue,
            Err(RecvTimeoutError::Disconnected) => break,
        };
        let reply = match answer(surface, &line) {
            Ok(value) => Response::success("overlay", value),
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

    fn shown(label: &str) -> Overlay {
        Overlay {
            bounds: Some(Bounds {
                x: 10.0,
                y: 20.0,
                width: 120.0,
                height: 36.0,
            }),
            label: label.into(),
            clear: false,
        }
    }

    #[test]
    fn overlay_validation_requires_valid_bounds_unless_clearing() {
        shown("Click Submit").validate().unwrap();
        let clear = Overlay {
            bounds: None,
            label: String::new(),
            clear: true,
        };
        clear.validate().unwrap();
        let mut missing_bounds = shown("Click Submit");
        missing_bounds.bounds = None;
        let mut invalid_bounds = shown("Click Submit");
        invalid_bounds.bounds.as_mut().unwrap().width = 0.0;
        for overlay in [missing_bounds, invalid_bounds, shown("Click\0Submit")] {
            assert_eq!(overlay.validate().unwrap_err().code, "invalid_overlay");
        }
    }

    #[test]
    fn the_loop_answers_every_line_and_clears_at_the_end() {
        #[derive(Default)]
        struct Fake(Vec<String>);
        impl OverlaySurface for Fake {
            fn show(&mut self, _: Bounds, label: &str) -> Result<()> {
                self.0.push(label.into());
                if label == "refused" {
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
        input.extend(b"{\"clear\":true}\nnot json\n");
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
