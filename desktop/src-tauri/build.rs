use std::path::Path;

fn main() {
    let profile = std::env::var("PROFILE").unwrap_or_default();
    let is_dev = tauri_build::is_dev();

    if profile == "release" && is_dev {
        panic!(
            "ERROR: release build of curia-desktop MUST enable the `custom-protocol` feature \
             (e.g. `cargo build --release --features custom-protocol` or `tauri build`) so \
             frontendDist (`../dist`) is embedded instead of devUrl (`http://localhost:5173`)."
        );
    }

    if !is_dev {
        let dist_index = Path::new("../dist/index.html");
        if !dist_index.is_file() {
            panic!(
                "ERROR: custom-protocol build requires built frontend assets at `desktop/dist/index.html` \
                 (run `npm run build:renderer` in `desktop/` first)."
            );
        }
        println!("cargo:rerun-if-changed=../dist/index.html");
    }

    tauri_build::build()
}
