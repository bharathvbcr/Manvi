#[cfg(any(target_os = "linux", test))]
mod input_guard;
#[cfg(any(target_os = "linux", test))]
mod keyboard;
#[cfg(any(target_os = "linux", test))]
mod ocr;
#[cfg(target_os = "linux")]
mod overlay;
#[cfg(target_os = "linux")]
mod platform;
#[cfg(target_os = "linux")]
pub use overlay::run_overlay_worker;
#[cfg(target_os = "linux")]
pub use platform::execute;
#[cfg(any(target_os = "linux", test))]
pub mod portal;
#[cfg(any(target_os = "linux", test))]
pub mod pw;
#[cfg(any(target_os = "linux", test))]
#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
mod session;
#[cfg(any(target_os = "linux", test))]
#[cfg_attr(not(target_os = "linux"), allow(dead_code))]
mod wayland;
