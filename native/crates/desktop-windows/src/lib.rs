#[cfg(any(target_os = "windows", test))]
mod capture_checks;
#[cfg(any(target_os = "windows", test))]
mod input_guard;
#[cfg(target_os = "windows")]
mod platform;
#[cfg(target_os = "windows")]
pub use platform::execute;
#[cfg(target_os = "windows")]
mod overlay;
#[cfg(target_os = "windows")]
pub use overlay::run_overlay_worker;
#[cfg(target_os = "windows")]
mod frame;
#[cfg(target_os = "windows")]
mod gdi;
#[cfg(any(target_os = "windows", test))]
mod identity;
#[cfg(any(target_os = "windows", test))]
mod ocr;
#[cfg(any(target_os = "windows", test))]
mod uia;
