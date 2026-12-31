//! The guide highlight on X11: an override-redirect window that is shaped to a
//! frame and takes no input.
use crate::session::SessionKind;
use desktop_core::{Bounds, DesktopError, OverlaySurface, Result, err, serve_overlay};
use x11rb::{
    connection::Connection,
    protocol::{
        shape::{ConnectionExt as ShapeExt, SK, SO},
        xproto::{
            AtomEnum, ClipOrdering, ConfigureWindowAux, ConnectionExt, CreateGCAux,
            CreateWindowAux, PropMode, Rectangle, StackMode, WindowClass,
        },
    },
    rust_connection::RustConnection,
};

/// Marks the highlight, so that a guide session does not take it for a window
/// that hides its own.
pub(crate) const GUIDE_OVERLAY_ATOM: &str = "_MANVI_GUIDE_OVERLAY";

const FRAME: u16 = 3;
const LABEL_HEIGHT: u16 = 22;

fn native(e: impl std::fmt::Display) -> DesktopError {
    err("native_api", e.to_string())
}

struct X11Overlay {
    connection: RustConnection,
    window: u32,
    gc: u32,
}

impl X11Overlay {
    fn new() -> Result<Self> {
        let (connection, screen) = x11rb::connect(None).map_err(native)?;
        let screen = &connection.setup().roots[screen];
        let window = connection.generate_id().map_err(native)?;
        connection
            .create_window(
                screen.root_depth,
                window,
                screen.root,
                0,
                0,
                1,
                1,
                0,
                WindowClass::INPUT_OUTPUT,
                screen.root_visual,
                &CreateWindowAux::new()
                    .override_redirect(1)
                    .background_pixel(0x00FF_B300)
                    .border_pixel(0x00FF_B300),
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        let atom = connection
            .intern_atom(false, GUIDE_OVERLAY_ATOM.as_bytes())
            .map_err(native)?
            .reply()
            .map_err(native)?
            .atom;
        connection
            .change_property(
                PropMode::REPLACE,
                window,
                atom,
                AtomEnum::CARDINAL,
                32,
                1,
                &1u32.to_ne_bytes(),
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        // With no input region at all, clicks go to what is below.
        connection
            .shape_rectangles(
                SO::SET,
                SK::INPUT,
                ClipOrdering::UNSORTED,
                window,
                0,
                0,
                &[],
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        let gc = connection.generate_id().map_err(native)?;
        connection
            .create_gc(
                gc,
                window,
                &CreateGCAux::new()
                    .foreground(0x0011_1111)
                    .background(0x00FF_B300),
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        Ok(Self {
            connection,
            window,
            gc,
        })
    }

    fn show(&self, bounds: Bounds, label: &str) -> Result<()> {
        let layout = Layout::new(bounds, !label.is_empty());
        self.connection
            .configure_window(
                self.window,
                &ConfigureWindowAux::new()
                    .x(layout.x)
                    .y(layout.y)
                    .width(u32::from(layout.width))
                    .height(u32::from(layout.height))
                    .stack_mode(StackMode::ABOVE),
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        self.connection
            .shape_rectangles(
                SO::SET,
                SK::BOUNDING,
                ClipOrdering::UNSORTED,
                self.window,
                0,
                0,
                &layout.shape(),
            )
            .map_err(native)?
            .check()
            .map_err(native)?;
        self.connection
            .map_window(self.window)
            .map_err(native)?
            .check()
            .map_err(native)?;
        self.connection
            .clear_area(false, self.window, 0, 0, 0, 0)
            .map_err(native)?
            .check()
            .map_err(native)?;
        // The core font only has Latin letters; the frame alone still points.
        let text: Vec<u8> = label
            .bytes()
            .filter(|b| (0x20..=0x7E).contains(b))
            .take(128)
            .collect();
        if !text.is_empty() {
            self.connection
                .image_text8(self.window, self.gc, 6, 15, &text)
                .map_err(native)?
                .check()
                .map_err(native)?;
        }
        Ok(())
    }
}

/// Where the overlay window lies and which of its pixels exist.
#[derive(Debug, PartialEq, Eq)]
struct Layout {
    x: i32,
    y: i32,
    width: u16,
    height: u16,
    label: u16,
}

impl Layout {
    fn new(bounds: Bounds, label: bool) -> Self {
        // X11 window sizes and shape offsets must fit 15 bits.
        let side = |v: f64| v.round().clamp(2.0 * f64::from(FRAME), 16_000.0) as u16;
        let place = |v: f64| v.round().clamp(-32_000.0, 32_000.0) as i32;
        // At the top of the screen the label is cut off; the frame must not move.
        let y = place(bounds.y);
        let label = if label { LABEL_HEIGHT } else { 0 };
        Self {
            x: place(bounds.x),
            y: y - i32::from(label),
            width: side(bounds.width),
            height: side(bounds.height) + label,
            label,
        }
    }

    fn shape(&self) -> Vec<Rectangle> {
        let (w, top) = (self.width, self.label);
        let h = self.height - top;
        let rect = |x: u16, y: u16, width, height| Rectangle {
            x: x as i16,
            y: y as i16,
            width,
            height,
        };
        let mut shape = vec![
            rect(0, top, w, FRAME),
            rect(0, top + h - FRAME, w, FRAME),
            rect(0, top, FRAME, h),
            rect(w - FRAME, top, FRAME, h),
        ];
        if top > 0 {
            shape.push(rect(0, 0, w, top));
        }
        shape
    }
}

/// The server removes the window with the connection.
#[derive(Default)]
struct Surface(Option<X11Overlay>);

impl OverlaySurface for Surface {
    fn show(&mut self, bounds: Bounds, label: &str) -> Result<()> {
        if self.0.is_none() {
            if SessionKind::detect() == SessionKind::Wayland {
                return Err(err(
                    "wayland_unsupported",
                    "Guide overlays need an X11 session",
                ));
            }
            self.0 = Some(X11Overlay::new()?);
        }
        match &self.0 {
            Some(overlay) => overlay.show(bounds, label),
            None => Ok(()),
        }
    }

    fn clear(&mut self) {
        self.0 = None;
    }
}

pub fn run_overlay_worker() -> Result<()> {
    serve_overlay(&mut Surface::default(), std::io::stdin(), std::io::stdout())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_frame_surrounds_the_target_and_leaves_its_middle_open() {
        let bounds = Bounds {
            x: 40.0,
            y: 10.0,
            width: 100.0,
            height: 30.0,
        };
        let layout = Layout::new(bounds, true);
        // The label may leave the screen at the top; the frame never moves.
        assert_eq!((layout.x, layout.y), (40, -12));
        let covers = |x: i16, y: i16| {
            layout.shape().iter().any(|r| {
                x >= r.x && y >= r.y && x < r.x + r.width as i16 && y < r.y + r.height as i16
            })
        };
        assert!(covers(0, 22) && covers(99, 51), "corners of the target");
        assert!(covers(50, 5), "label");
        assert!(!covers(50, 37), "middle of the target");
    }

    /// Needs a display, as CI gives with xvfb-run; says so when it has none.
    #[test]
    fn overlay_takes_no_input_and_carries_its_mark() {
        if std::env::var_os("DISPLAY").is_none() {
            eprintln!("no DISPLAY: X11 overlay not exercised");
            return;
        }
        let overlay = X11Overlay::new().unwrap();
        let bounds = Bounds {
            x: 40.0,
            y: 60.0,
            width: 100.0,
            height: 30.0,
        };
        overlay.show(bounds, "Click Search").unwrap();
        let c = &overlay.connection;
        let input = c
            .shape_get_rectangles(overlay.window, SK::INPUT)
            .unwrap()
            .reply()
            .unwrap();
        assert!(input.rectangles.is_empty());
        let shape = c
            .shape_get_rectangles(overlay.window, SK::BOUNDING)
            .unwrap()
            .reply()
            .unwrap();
        assert!(!shape.rectangles.is_empty());
        let geometry = c.get_geometry(overlay.window).unwrap().reply().unwrap();
        assert_eq!((geometry.x, geometry.y), (40, 38));
        let atom = c
            .intern_atom(false, GUIDE_OVERLAY_ATOM.as_bytes())
            .unwrap()
            .reply()
            .unwrap()
            .atom;
        let mark = c
            .get_property(false, overlay.window, atom, AtomEnum::CARDINAL, 0, 1)
            .unwrap()
            .reply()
            .unwrap();
        assert_eq!(mark.value32().unwrap().next(), Some(1));
    }
}
