#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(any(target_os = "macos", test))]
mod ocr;
#[cfg(target_os = "macos")]
mod platform;
#[cfg(any(target_os = "macos", test))]
mod policy;
#[cfg(target_os = "macos")]
pub use platform::execute;
