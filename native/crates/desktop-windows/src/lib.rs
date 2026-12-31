#[cfg(any(target_os = "windows", test))]
mod capture_checks;
#[cfg(any(target_os = "windows", test))]
mod input_guard;
#[cfg(target_os = "windows")]
mod platform;
#[cfg(target_os = "windows")]
pub use platform::execute;
