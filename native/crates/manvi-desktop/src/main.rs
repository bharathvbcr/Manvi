mod broker;
mod capture_worker;
mod platform;
mod region_delta;
fn main() {
    if let Err(error) = broker::run() {
        eprintln!("manvi-desktop: {error}");
        std::process::exit(1);
    }
}
