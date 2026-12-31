//! The guide highlight on macOS: a borderless panel that ignores the mouse and
//! is left out of every capture.
use desktop_core::{Bounds, OverlaySurface, Result, err, serve_overlay};
use objc2::{MainThreadMarker, MainThreadOnly, rc::Retained};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationPolicy, NSBackingStoreType, NSColor,
    NSFloatingWindowLevel, NSScreen, NSTextField, NSView, NSWindow, NSWindowSharingType,
    NSWindowStyleMask,
};
use objc2_core_foundation::{CFRunLoop, CGPoint, CGRect, CGSize, kCFRunLoopDefaultMode};
use objc2_foundation::NSString;

const LABEL_HEIGHT: f64 = 24.0;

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
    fn show(&mut self, bounds: Bounds, label: &str) -> Result<()> {
        // Desktop coordinates grow downwards from the top of the first screen;
        // AppKit's grow upwards from its bottom.
        let screen_height = NSScreen::screens(self.main)
            .firstObject()
            .map(|s| s.frame().size.height)
            .ok_or_else(|| err("display_missing", "No screen to draw on"))?;
        let label_height = if label.is_empty() { 0.0 } else { LABEL_HEIGHT };
        let width = bounds.width.max(4.0);
        let height = bounds.height.max(4.0);
        let frame = CGRect::new(
            CGPoint::new(bounds.x, screen_height - (bounds.y + height)),
            CGSize::new(width, height + label_height),
        );
        let content = NSView::initWithFrame(
            NSView::alloc(self.main),
            CGRect::new(CGPoint::new(0.0, 0.0), frame.size),
        );
        // Only a tint, so that what a person has to act on stays readable.
        let tint = NSTextField::labelWithString(&NSString::new(), self.main);
        tint.setFrame(CGRect::new(
            CGPoint::new(0.0, 0.0),
            CGSize::new(width, height),
        ));
        tint.setBackgroundColor(Some(&NSColor::colorWithSRGBRed_green_blue_alpha(
            1.0, 0.7, 0.0, 0.22,
        )));
        tint.setDrawsBackground(true);
        content.addSubview(&tint);
        if !label.is_empty() {
            let bar = NSTextField::labelWithString(&NSString::from_str(label), self.main);
            bar.setFrame(CGRect::new(
                CGPoint::new(0.0, height),
                CGSize::new(width, label_height),
            ));
            bar.setTextColor(Some(&NSColor::blackColor()));
            bar.setBackgroundColor(Some(&NSColor::colorWithSRGBRed_green_blue_alpha(
                1.0, 0.75, 0.0, 0.92,
            )));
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
