#[cfg(target_os = "windows")]
mod platform;
#[cfg(any(target_os = "windows", test))]
pub mod sandbox;
#[cfg(target_os = "windows")]
pub use platform::execute;
