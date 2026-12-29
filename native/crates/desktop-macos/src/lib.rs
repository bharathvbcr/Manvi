#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(target_os = "macos")]
mod platform;
#[cfg(any(target_os = "macos", test))]
pub mod sandbox;
#[cfg(target_os = "macos")]
pub use platform::execute;
