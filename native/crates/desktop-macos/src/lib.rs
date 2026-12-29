#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(target_os = "macos")]
mod platform;
pub mod policy;
#[cfg(target_os = "macos")]
pub use platform::execute;
