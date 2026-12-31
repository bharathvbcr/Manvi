#[cfg(any(target_os = "windows", test))]
mod capture_checks;
#[cfg(any(target_os = "windows", test))]
mod input_guard;
#[cfg(target_os = "windows")]
mod platform;
#[cfg(any(target_os = "windows", test))]
mod sandbox;
#[cfg(target_os = "windows")]
pub use platform::execute;
#[cfg(any(target_os = "windows", test))]
pub use sandbox::execute_sandboxed_script;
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
