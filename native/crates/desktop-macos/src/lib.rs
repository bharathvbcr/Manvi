#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(target_os = "macos")]
mod keyboard_layout;
#[cfg(target_os = "macos")]
mod platform;
#[cfg(any(target_os = "macos", test))]
mod rules;
#[cfg(target_os = "macos")]
pub use platform::{execute, run_overlay_worker};
