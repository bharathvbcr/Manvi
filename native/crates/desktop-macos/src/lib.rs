#[cfg(any(target_os = "macos", test))]
mod ax_watcher;
#[cfg(target_os = "macos")]
pub use ax_watcher::run_ax_watcher;
#[cfg(target_os = "macos")]
mod input_guard;
#[cfg(target_os = "macos")]
mod keyboard;
#[cfg(any(target_os = "macos", test))]
mod ocr;
#[cfg(target_os = "macos")]
mod platform;
#[cfg(any(target_os = "macos", test))]
mod policy;
#[cfg(any(target_os = "macos", test))]
mod rules;
#[cfg(target_os = "macos")]
pub use platform::execute;
#[cfg(target_os = "macos")]
mod overlay;
#[cfg(target_os = "macos")]
pub use overlay::run_overlay_worker;
#[cfg(any(target_os = "macos", all(test, unix)))]
mod sandbox;
#[cfg(any(target_os = "macos", all(test, unix)))]
pub use sandbox::execute_sandboxed_script;
