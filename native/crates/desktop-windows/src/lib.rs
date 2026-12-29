#[cfg(any(target_os = "windows", test))]
mod guards;
#[cfg(any(target_os = "windows", test))]
mod ocr;
#[cfg(target_os = "windows")]
mod platform;
#[cfg(target_os = "windows")]
pub use platform::execute;
