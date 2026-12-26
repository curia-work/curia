use crate::daemon::{read_daemon_info, BootstrapState, LocalDaemonInfo};
use crate::quit::{collect_quit_context, execute_quit_choice, handle_quit_request, QuitChoice, QuitContext};
use crate::{run_daemon_bootstrap, AppState};
use base64::Engine;
use serde::Serialize;
use std::fs;
use std::path::Path;
use std::sync::atomic::Ordering;
use tauri::{AppHandle, Manager, State};
use tauri_plugin_clipboard_manager::ClipboardExt;
use tauri_plugin_dialog::DialogExt;
use tauri_plugin_notification::NotificationExt;
use tauri_plugin_opener::OpenerExt;

const MAX_PICKED_BYTES: u64 = 25 * 1024 * 1024;

#[derive(Debug, Clone, Serialize)]
pub struct ClipboardImageResult { pub filename: String, pub mime_type: String, pub data_base64: String, pub width: u32, pub height: u32 }
#[derive(Debug, Clone, Serialize)]
pub struct PickedFileAttachment { pub filename: String, pub mime_type: String, pub data_base64: String, pub size: u64 }
#[derive(Debug, Clone, Serialize)]
pub struct AppRuntimeInfo { pub platform: String, pub version: String, pub runtime: String }

#[tauri::command]
pub fn get_app_info(app: AppHandle) -> AppRuntimeInfo {
    let platform = match std::env::consts::OS { "macos" => "darwin", "windows" => "win32", other => other };
    AppRuntimeInfo { platform: platform.into(), version: app.package_info().version.to_string(), runtime: format!("tauri-{}", tauri::VERSION) }
}

#[tauri::command]
pub async fn get_daemon_info(state: State<'_, AppState>) -> Result<LocalDaemonInfo, String> {
    let home = state.curia_home.clone();
    tauri::async_runtime::spawn_blocking(move || read_daemon_info(&home)).await.map_err(|e| e.to_string())
}

#[tauri::command]
pub async fn ensure_daemon_ready_cmd(app: AppHandle) -> Result<BootstrapState, String> {
    tauri::async_runtime::spawn_blocking(move || run_daemon_bootstrap(&app, false)).await.map_err(|e| e.to_string())
}

#[tauri::command]
pub fn get_bootstrap_state(state: State<'_, AppState>) -> Option<BootstrapState> {
    state.last_bootstrap.lock().ok().and_then(|g| g.clone())
}

#[tauri::command]
pub async fn restart_daemon_cmd(app: AppHandle) -> Result<BootstrapState, String> {
    tauri::async_runtime::spawn_blocking(move || run_daemon_bootstrap(&app, true)).await.map_err(|e| e.to_string())
}

#[tauri::command]
pub async fn get_quit_context(state: State<'_, AppState>) -> Result<QuitContext, String> {
    let (home, started) = (state.curia_home.clone(), state.daemon_started_by_shell.load(Ordering::SeqCst));
    tauri::async_runtime::spawn_blocking(move || collect_quit_context(&home, started)).await.map_err(|e| e.to_string())
}

#[tauri::command]
pub fn request_quit(app: AppHandle) { handle_quit_request(app); }

#[tauri::command]
pub fn execute_quit(app: AppHandle, state: State<'_, AppState>, mode: String) {
    let choice = match mode.as_str() { "shell_only" => QuitChoice::QuitShellOnly, "stop_all" => QuitChoice::StopWorkersAndQuit, _ => return };
    let (home, started) = (state.curia_home.clone(), state.daemon_started_by_shell.load(Ordering::SeqCst));
    std::thread::spawn(move || {
        let ctx = collect_quit_context(&home, started);
        execute_quit_choice(&app, &home, choice, &ctx.active_workers);
    });
}

#[tauri::command]
pub fn show_native_notification(app: AppHandle, title: String, body: String) -> Result<bool, String> {
    app.notification().builder().title(&title).body(&body).show().map(|_| true).map_err(|e| e.to_string())
}

#[tauri::command]
pub fn read_clipboard_image(app: AppHandle) -> Result<Option<ClipboardImageResult>, String> {
    let Ok(img) = app.clipboard().read_image() else { return Ok(None) };
    let (width, height, rgba) = (img.width(), img.height(), img.rgba());
    if width == 0 || height == 0 || rgba.is_empty() { return Ok(None); }
    let mut png_bytes = Vec::new();
    {
        let mut enc = png::Encoder::new(&mut png_bytes, width, height);
        enc.set_color(png::ColorType::Rgba);
        enc.set_depth(png::BitDepth::Eight);
        enc.write_header().map_err(|e| e.to_string())?.write_image_data(rgba).map_err(|e| e.to_string())?;
    }
    Ok(Some(ClipboardImageResult {
        filename: format!("clipboard-{}.png", crate::daemon::now_millis()),
        mime_type: "image/png".into(),
        data_base64: base64::engine::general_purpose::STANDARD.encode(png_bytes),
        width, height,
    }))
}

#[tauri::command]
pub fn write_clipboard_text(app: AppHandle, text: String) -> Result<bool, String> {
    app.clipboard().write_text(text).map(|_| true).map_err(|e| e.to_string())
}

#[tauri::command]
pub async fn pick_files(app: AppHandle) -> Result<Vec<PickedFileAttachment>, String> {
    tauri::async_runtime::spawn_blocking(move || {
        let Some(paths) = app.dialog().file().blocking_pick_files() else { return Ok(Vec::new()) };
        let mut out = Vec::new();
        for fp in paths {
            let Ok(path) = fp.into_path() else { continue };
            let Ok(meta) = fs::metadata(&path) else { continue };
            if !meta.is_file() || meta.len() > MAX_PICKED_BYTES { continue; }
            let Ok(bytes) = fs::read(&path) else { continue };
            let filename = path.file_name().map(|n| n.to_string_lossy().to_string()).unwrap_or_else(|| "attachment".into());
            out.push(PickedFileAttachment {
                mime_type: guess_mime(&path).into(), filename, size: bytes.len() as u64,
                data_base64: base64::engine::general_purpose::STANDARD.encode(bytes),
            });
        }
        Ok(out)
    }).await.map_err(|e| e.to_string())?
}

pub(crate) fn validate_external_http_url(raw: &str) -> Result<&str, String> {
    if raw.bytes().any(|b| b == b'\r' || b == b'\n' || b == 0 || b < 0x20 || b == 0x7f) {
        return Err("URL contains forbidden control characters".into());
    }
    let trimmed = raw.trim();
    let after_scheme = if trimmed.len() >= 7 && trimmed[..7].eq_ignore_ascii_case("http://") {
        &trimmed[7..]
    } else if trimmed.len() >= 8 && trimmed[..8].eq_ignore_ascii_case("https://") {
        &trimmed[8..]
    } else {
        return Err("only http/https URLs are allowed".into());
    };
    let authority = after_scheme.split(['/', '?', '#']).next().unwrap_or("");
    let host_port = authority.rsplit_once('@').map_or(authority, |(_, hp)| hp);
    let host = if let Some(rest) = host_port.strip_prefix('[') {
        let Some((ipv6, tail)) = rest.split_once(']') else {
            return Err("URL has malformed IPv6 host".into());
        };
        if !tail.is_empty() && !tail.starts_with(':') {
            return Err("URL has malformed host".into());
        }
        ipv6
    } else {
        host_port.split_once(':').map_or(host_port, |(h, _)| h)
    };
    if host.is_empty() || host.bytes().any(|b| b.is_ascii_whitespace()) {
        return Err("URL must include a valid non-empty host".into());
    }
    Ok(trimmed)
}

#[tauri::command]
pub fn open_external_url(app: AppHandle, url: String) -> Result<bool, String> {
    let valid = validate_external_http_url(&url)?;
    app.opener().open_url(valid, None::<&str>).map(|_| true).map_err(|e| e.to_string())
}

#[tauri::command]
pub fn set_window_title(app: AppHandle, title: String) -> Result<(), String> {
    if let Some(w) = app.get_webview_window("main") {
        if !title.trim().is_empty() { w.set_title(title.trim()).map_err(|e| e.to_string())?; }
    }
    Ok(())
}

#[tauri::command]
pub fn minimize_window(app: AppHandle) -> Result<bool, String> {
    app.get_webview_window("main").map_or(Ok(false), |w| w.minimize().map(|_| true).map_err(|e| e.to_string()))
}

#[tauri::command]
pub fn toggle_maximize_window(app: AppHandle) -> Result<bool, String> {
    let Some(w) = app.get_webview_window("main") else { return Ok(false) };
    if w.is_maximized().unwrap_or(false) { w.unmaximize().map(|_| false).map_err(|e| e.to_string()) }
    else { w.maximize().map(|_| true).map_err(|e| e.to_string()) }
}

#[tauri::command]
pub fn hide_window_to_tray(app: AppHandle, state: State<'_, AppState>) -> Result<bool, String> {
    let Some(w) = app.get_webview_window("main") else { return Ok(false) };
    crate::window_state::save_window_state(&w, &state.curia_home);
    w.hide().map(|_| true).map_err(|e| e.to_string())
}

#[tauri::command]
pub fn is_window_maximized(app: AppHandle) -> bool {
    app.get_webview_window("main").and_then(|w| w.is_maximized().ok()).unwrap_or(false)
}

fn guess_mime(path: &Path) -> &'static str {
    match path.extension().and_then(|e| e.to_str()).map(|s| s.to_ascii_lowercase()).as_deref() {
        Some("png") => "image/png", Some("jpg" | "jpeg") => "image/jpeg", Some("webp") => "image/webp",
        Some("gif") => "image/gif", Some("svg") => "image/svg+xml", Some("pdf") => "application/pdf",
        Some("json") => "application/json", Some("md") => "text/markdown", Some("txt" | "log") => "text/plain",
        _ => "application/octet-stream",
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn validate_external_http_url_accepts_case_insensitive_http_https_with_host() {
        for ok in [
            "https://curia.work",
            "HTTPS://CURIA.WORK/docs?q=1",
            "Http://127.0.0.1:17830/health",
            "  https://[::1]:8080/status  ",
            "hTtPs://example.com#top",
        ] {
            assert!(validate_external_http_url(ok).is_ok(), "expected valid URL: {ok:?}");
        }
    }

    #[test]
    fn validate_external_http_url_rejects_bad_schemes_control_chars_and_empty_host() {
        for bad in [
            "",
            "javascript:alert(1)",
            "file:///etc/passwd",
            "https://",
            "http://",
            "HTTPS:///only-path",
            "http://:8080/path",
            "https://user@/path",
            "https://[]/path",
            "https://curia.work\r\nX-Injected: 1",
            "https://curia.work/a\nb",
            "https://curia.work/a\0b",
            "https://bad host.example/path",
        ] {
            assert!(validate_external_http_url(bad).is_err(), "expected invalid URL: {bad:?}");
        }
    }
}
