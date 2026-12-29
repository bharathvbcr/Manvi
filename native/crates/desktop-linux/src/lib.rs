#[cfg(target_os = "linux")]
mod platform;
#[cfg(target_os = "linux")]
pub use platform::execute;
#[cfg(any(target_os = "linux", test))]
mod keyboard;
#[cfg(any(target_os = "linux", test))]
mod ocr;
#[cfg(target_os = "linux")]
mod wayland;
