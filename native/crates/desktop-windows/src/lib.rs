#[cfg(target_os = "windows")]
mod platform;
pub mod policy;
#[cfg(target_os = "windows")]
pub use platform::execute;
