#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(target_os = "macos")]
mod keyboard;
#[cfg(any(target_os = "macos", test))]
mod ocr;
#[cfg(target_os = "macos")]
mod platform;
#[cfg(any(target_os = "macos", test))]
mod policy;
#[cfg(target_os = "macos")]
pub use platform::execute;
#[cfg(target_os = "macos")]
mod overlay;
#[cfg(target_os = "macos")]
pub use overlay::run_overlay_worker;
