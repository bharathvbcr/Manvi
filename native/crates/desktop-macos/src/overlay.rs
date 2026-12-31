//! The guide highlight on macOS: a borderless panel that ignores the mouse and
//! is left out of every capture.
use desktop_core::{OverlayFrame, OverlaySurface, Result, err, serve_overlay};
use objc2::{MainThreadMarker, MainThreadOnly, rc::Retained};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationPolicy, NSBackingStoreType, NSColor,
    NSFloatingWindowLevel, NSScreen, NSTextField, NSView, NSWindow, NSWindowSharingType,
    NSWindowStyleMask,
};
use objc2_core_foundation::{CFRunLoop, CGPoint, CGRect, CGSize, kCFRunLoopDefaultMode};
use objc2_foundation::NSString;

const LABEL_HEIGHT: i32 = 24;

struct Surface {
    main: MainThreadMarker,
    window: Option<Retained<NSWindow>>,
}

impl Surface {
    fn window(&self, frame: CGRect) -> Retained<NSWindow> {
        unsafe {
            let window = NSWindow::initWithContentRect_styleMask_backing_defer(
                NSWindow::alloc(self.main),
                frame,
                NSWindowStyleMask::Borderless,
                NSBackingStoreType::Buffered,
                false,
            );
            // `Retained` already owns it.
            window.setReleasedWhenClosed(false);
            window.setOpaque(false);
            window.setBackgroundColor(Some(&NSColor::clearColor()));
            window.setHasShadow(false);
            window.setIgnoresMouseEvents(true);
            window.setSharingType(NSWindowSharingType::None);
            window.setLevel(NSFloatingWindowLevel);
            window
        }
    }
}

impl OverlaySurface for Surface {
    fn show(&mut self, overlay: &OverlayFrame) -> Result<()> {
        // Desktop coordinates grow downwards from the top of the first screen;
        // AppKit's grow upwards from its bottom. The other screens lie above,
        // below or beside it.
        let screens = NSScreen::screens(self.main);
        let primary = screens
            .firstObject()
            .ok_or_else(|| err("display_missing", "No screen to draw on"))?
            .frame()
            .size
            .height;
        let bounds = overlay.bounds;
        let (middle_x, middle_y) = (
            bounds.x + bounds.width / 2.0,
            primary - (bounds.y + bounds.height / 2.0),
        );
        // A target between screens is laid out as on the first one.
        let screen = screens
            .iter()
            .map(|s| s.frame())
            .find(|f| {
                (f.origin.x..f.origin.x + f.size.width).contains(&middle_x)
                    && (f.origin.y..f.origin.y + f.size.height).contains(&middle_y)
            })
            .unwrap_or(CGRect::new(
                CGPoint::new(0.0, 0.0),
                CGSize::new(0.0, primary),
            ));
        let layout = overlay.layout(
            LABEL_HEIGHT,
            (primary - screen.origin.y - screen.size.height).ceil() as i32,
            (primary - screen.origin.y).floor() as i32,
        );
        let [r, g, b] = overlay.rgb.map(|c| f64::from(c) / 255.0);
        let color = |alpha| NSColor::colorWithSRGBRed_green_blue_alpha(r, g, b, alpha);
        let width = f64::from(layout.width);
        let height = f64::from(layout.height);
        let frame = CGRect::new(
            CGPoint::new(f64::from(layout.x), primary - f64::from(layout.y) - height),
            CGSize::new(width, height),
        );
        // A part's place in the window, whose own coordinates grow upwards too.
        let part = |top: i32, part_height: i32| {
            CGRect::new(
                CGPoint::new(0.0, height - f64::from(top) - f64::from(part_height)),
                CGSize::new(width, f64::from(part_height)),
            )
        };
        let content = NSView::initWithFrame(
            NSView::alloc(self.main),
            CGRect::new(CGPoint::new(0.0, 0.0), frame.size),
        );
        // Only a tint, so that what a person has to act on stays readable.
        let tint = NSTextField::labelWithString(&NSString::new(), self.main);
        tint.setFrame(part(layout.box_y, layout.box_height));
        tint.setBackgroundColor(Some(&color(0.22)));
        tint.setDrawsBackground(true);
        content.addSubview(&tint);
        if layout.label_height > 0 {
            let bar = NSTextField::labelWithString(&NSString::from_str(&overlay.label), self.main);
            bar.setFrame(part(layout.label_y, layout.label_height));
            let ink = if overlay.dark_ink() {
                NSColor::blackColor()
            } else {
                NSColor::whiteColor()
            };
            bar.setTextColor(Some(&ink));
            bar.setBackgroundColor(Some(&color(0.92)));
            bar.setDrawsBackground(true);
            content.addSubview(&bar);
        }
        let window = match self.window.take() {
            Some(window) => {
                window.setFrame_display(frame, false);
                window
            }
            None => self.window(frame),
        };
        window.setContentView(Some(&content));
        window.orderFrontRegardless();
        window.display();
        self.window = Some(window);
        Ok(())
    }

    fn clear(&mut self) {
        if let Some(window) = self.window.take() {
            window.orderOut(None);
            window.close();
        }
    }

    /// AppKit puts windows on the screen from the run loop, which this helper
    /// does not otherwise run.
    fn pump(&mut self) {
        CFRunLoop::run_in_mode(unsafe { kCFRunLoopDefaultMode }, 0.0, false);
    }
}

pub fn run_overlay_worker() -> Result<()> {
    let main = MainThreadMarker::new().ok_or_else(|| {
        err(
            "thread_invalid",
            "Native overlay helper must execute on its main thread",
        )
    })?;
    let app = NSApplication::sharedApplication(main);
    if app.activationPolicy() != NSApplicationActivationPolicy::Prohibited
        && !app.setActivationPolicy(NSApplicationActivationPolicy::Prohibited)
    {
        return Err(err(
            "appkit_initialization",
            "Cannot prohibit overlay helper activation",
        ));
    }
    serve_overlay(
        &mut Surface { main, window: None },
        std::io::stdin(),
        std::io::stdout(),
    )
}
