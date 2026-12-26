// Prevents additional console window on Windows in release.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

fn apply_wayland_compat_env() {
    #[cfg(target_os = "linux")]
    {
        let is_wayland = std::env::var_os("WAYLAND_DISPLAY")
            .map(|v| !v.is_empty())
            .unwrap_or(false)
            || std::env::var("XDG_SESSION_TYPE")
                .map(|v| v.eq_ignore_ascii_case("wayland"))
                .unwrap_or(false);
        if is_wayland && std::env::var_os("WEBKIT_DISABLE_DMABUF_RENDERER").is_none() {
            // Avoid WebKitGTK 2.42+ DMA-BUF black-screen / EGL issues on GNOME Wayland.
            std::env::set_var("WEBKIT_DISABLE_DMABUF_RENDERER", "1");
            eprintln!(
                "[curia-desktop] Wayland session detected; setting WEBKIT_DISABLE_DMABUF_RENDERER=1 (set WEBKIT_DISABLE_DMABUF_RENDERER=0 to override)"
            );
        }
    }
}

fn main() {
    apply_wayland_compat_env();
    curia_desktop_lib::run();
}
