use crate::daemon::{read_daemon_info, BootstrapState, LocalDaemonInfo};
use crate::quit::{collect_quit_context, execute_quit_choice, handle_quit_request, QuitChoice, QuitContext};
use crate::{run_daemon_bootstrap, AppState};
use base64::Engine;
use serde::Serialize;
use std::ffi::OsStr;
use std::fs;
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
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
#[derive(Debug, Clone, Serialize)]
pub struct OpenLocalPathResult {
    pub ok: bool,
    pub revealed: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub downgraded: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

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
pub async fn write_clipboard_text(app: AppHandle, text: String) -> Result<bool, String> {
    crate::clipboard::write_clipboard_text(app, text).await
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

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum LocalOpenAction {
    OpenFile(PathBuf),
    OpenDir(PathBuf),
    RevealItem { path: PathBuf, downgraded: bool },
}

fn contains_forbidden_control_chars(s: &str) -> bool {
    s.bytes().any(|b| b == 0 || b < 0x20 || b == 0x7f)
}

fn hex_val(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

fn percent_decode_utf8(input: &str) -> Result<String, String> {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            if i + 2 >= bytes.len() {
                return Err("URL contains truncated percent-encoding".into());
            }
            let hi = hex_val(bytes[i + 1])
                .ok_or_else(|| "URL contains invalid percent-encoding".to_string())?;
            let lo = hex_val(bytes[i + 2])
                .ok_or_else(|| "URL contains invalid percent-encoding".to_string())?;
            out.push((hi << 4) | lo);
            i += 3;
        } else {
            out.push(bytes[i]);
            i += 1;
        }
    }
    String::from_utf8(out).map_err(|_| "URL path is not valid UTF-8".to_string())
}

fn is_windows_drive_abs(s: &str) -> bool {
    let b = s.as_bytes();
    b.len() >= 3 && b[0].is_ascii_alphabetic() && b[1] == b':' && (b[2] == b'/' || b[2] == b'\\')
}

pub(crate) fn parse_local_path_input(raw: &str) -> Result<PathBuf, String> {
    if contains_forbidden_control_chars(raw) {
        return Err("Path contains forbidden control characters".into());
    }
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("Path must not be empty".into());
    }

    let candidate = if trimmed.len() >= 7 && trimmed[..7].eq_ignore_ascii_case("file://") {
        let after_scheme = &trimmed[7..];
        let raw_path_and_tail = if after_scheme.starts_with('/') {
            after_scheme
        } else if after_scheme.len() >= 10
            && after_scheme[..9].eq_ignore_ascii_case("localhost")
            && after_scheme.as_bytes()[9] == b'/'
        {
            &after_scheme[9..]
        } else {
            return Err("Only local file:// URLs without a remote host are allowed".into());
        };

        if raw_path_and_tail.starts_with("//") || raw_path_and_tail.starts_with("/\\") {
            return Err("UNC/network file:// paths are not allowed".into());
        }

        let without_hash = raw_path_and_tail
            .split_once('#')
            .map_or(raw_path_and_tail, |(before, _)| before);
        let raw_path = without_hash
            .split_once('?')
            .map_or(without_hash, |(before, _)| before);
        if raw_path.is_empty() {
            return Err("file:// URL path is empty".into());
        }

        let decoded = percent_decode_utf8(raw_path)?;
        if contains_forbidden_control_chars(&decoded) {
            return Err("Decoded path contains forbidden control characters".into());
        }

        let db = decoded.as_bytes();
        if db.len() >= 3
            && db[0] == b'/'
            && db[1].is_ascii_alphabetic()
            && db[2] == b':'
            && (db.len() == 3 || db[3] == b'/' || db[3] == b'\\')
        {
            decoded[1..].to_string()
        } else {
            decoded
        }
    } else {
        trimmed.to_string()
    };

    if candidate.is_empty() || contains_forbidden_control_chars(&candidate) {
        return Err("Invalid local path".into());
    }

    let is_unix_abs =
        candidate.starts_with('/') && !candidate.starts_with("//") && !candidate.starts_with("/\\");
    let is_win_abs = is_windows_drive_abs(&candidate);
    if !is_unix_abs && !is_win_abs {
        return Err("Only absolute local paths are allowed".into());
    }

    if candidate.split(['/', '\\']).any(|seg| seg == "..") {
        return Err("Path must not contain parent directory traversal ('..')".into());
    }

    let path = PathBuf::from(&candidate);
    if path.components().any(|c| matches!(c, Component::ParentDir)) {
        return Err("Path must not contain parent directory traversal ('..')".into());
    }

    Ok(path)
}

fn has_dangerous_bundle_extension(path: &Path) -> bool {
    let Some(ext) = path
        .extension()
        .and_then(|e| e.to_str())
        .map(|s| s.to_ascii_lowercase())
    else {
        return false;
    };

    matches!(
        ext.as_str(),
        "app" | "pkg" | "action" | "workflow" | "prefpane" | "osax"
    )
}

fn has_dangerous_executable_extension(path: &Path) -> bool {
    if has_dangerous_bundle_extension(path) {
        return true;
    }

    let Some(ext) = path
        .extension()
        .and_then(|e| e.to_str())
        .map(|s| s.to_ascii_lowercase())
    else {
        return false;
    };

    matches!(
        ext.as_str(),
        "sh" | "bash"
            | "zsh"
            | "fish"
            | "ksh"
            | "csh"
            | "dash"
            | "command"
            | "desktop"
            | "appimage"
            | "run"
            | "exe"
            | "bat"
            | "cmd"
            | "msi"
            | "msp"
            | "com"
            | "scr"
            | "pif"
            | "ps1"
            | "psm1"
            | "vbs"
            | "vbe"
            | "wsf"
            | "wsh"
            | "hta"
            | "cpl"
            | "lnk"
            | "msc"
            | "url"
            | "reg"
            | "chm"
            | "jar"
            | "bin"
            | "elf"
            | "out"
    ) || (cfg!(target_os = "windows") && matches!(ext.as_str(), "js" | "jse"))
}

#[cfg(unix)]
fn has_executable_binary_magic(path: &Path) -> bool {
    use std::io::Read;
    let Ok(mut file) = fs::File::open(path) else {
        return false;
    };
    let mut magic = [0u8; 4];
    let mut n = 0;
    while n < magic.len() {
        match file.read(&mut magic[n..]) {
            Ok(0) => break,
            Ok(read) => n += read,
            Err(e) if e.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(_) => return false,
        }
    }
    // Shebang script (`#!`, e.g. `#!/usr/bin/env python3`)
    if n >= 2 && &magic[..2] == b"#!" {
        return true;
    }
    if n < 4 {
        return false;
    }
    // ELF binary (`\x7fELF`) or Mach-O / Fat Mach-O binary magic numbers
    magic == [0x7f, b'E', b'L', b'F']
        || magic == [0xfe, 0xed, 0xfa, 0xce]
        || magic == [0xfe, 0xed, 0xfa, 0xcf]
        || magic == [0xce, 0xfa, 0xed, 0xfe]
        || magic == [0xcf, 0xfa, 0xed, 0xfe]
        || magic == [0xca, 0xfe, 0xba, 0xbe]
        || magic == [0xbe, 0xba, 0xfe, 0xca]
}

pub(crate) fn is_dangerous_executable(path: &Path, meta: &fs::Metadata) -> bool {
    let canonical = fs::canonicalize(path).ok();
    if meta.is_dir() {
        return has_dangerous_bundle_extension(path)
            || canonical
                .as_deref()
                .is_some_and(has_dangerous_bundle_extension);
    }

    if has_dangerous_executable_extension(path)
        || canonical
            .as_deref()
            .is_some_and(has_dangerous_executable_extension)
    {
        return true;
    }

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if meta.is_file() && (meta.permissions().mode() & 0o111) != 0 {
            let extensionless = path.extension().is_none()
                || canonical
                    .as_deref()
                    .is_some_and(|p| p.extension().is_none());
            if extensionless || has_executable_binary_magic(path) {
                return true;
            }
        }
    }

    false
}

pub(crate) fn plan_local_path_open(raw: &str, reveal: bool) -> Result<LocalOpenAction, String> {
    let path = parse_local_path_input(raw)?;
    if !path.is_absolute() {
        return Err(format!(
            "Path is not an absolute path on this platform: {}",
            path.display()
        ));
    }
    let meta = fs::metadata(&path).map_err(|e| match e.kind() {
        std::io::ErrorKind::NotFound => format!("Local path does not exist: {}", path.display()),
        std::io::ErrorKind::PermissionDenied => {
            format!("Permission denied accessing local path: {}", path.display())
        }
        _ => format!("Cannot access local path '{}': {}", path.display(), e),
    })?;

    if reveal {
        return Ok(LocalOpenAction::RevealItem {
            path,
            downgraded: false,
        });
    }

    if is_dangerous_executable(&path, &meta) {
        return Ok(LocalOpenAction::RevealItem {
            path,
            downgraded: true,
        });
    }

    if meta.is_dir() {
        return Ok(LocalOpenAction::OpenDir(path));
    }

    Ok(LocalOpenAction::OpenFile(path))
}

#[cfg(any(target_os = "linux", test))]
pub(crate) fn encode_file_uri_for_dbus(path: &Path) -> String {
    let mut uri = String::from("file://");
    #[cfg(unix)]
    let bytes: &[u8] = {
        use std::os::unix::ffi::OsStrExt;
        path.as_os_str().as_bytes()
    };
    #[cfg(not(unix))]
    let owned = path.to_string_lossy().into_owned();
    #[cfg(not(unix))]
    let bytes: &[u8] = owned.as_bytes();

    for &b in bytes {
        if b.is_ascii_alphanumeric() || matches!(b, b'/' | b'-' | b'_' | b'.' | b'~') {
            uri.push(b as char);
        } else {
            use std::fmt::Write as _;
            let _ = write!(&mut uri, "%{b:02X}");
        }
    }
    uri
}

fn spawn_detached(program: &str, args: &[&OsStr]) -> Result<(), String> {
    let child = Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|e| format!("Failed to launch '{program}': {e}"))?;

    #[cfg(unix)]
    {
        let mut child = child;
        // Reap the spawned launcher asynchronously so short-lived helpers (`xdg-open` / `open`)
        // do not accumulate `<defunct>` zombie processes.
        let _ = std::thread::Builder::new()
            .name("curia-open-reaper".into())
            .spawn(move || {
                let _ = child.wait();
            });
    }
    #[cfg(not(unix))]
    {
        let _ = child;
    }

    Ok(())
}

fn dispatch_local_open_action(action: &LocalOpenAction) -> Result<(), String> {
    #[cfg(target_os = "linux")]
    {
        match action {
            LocalOpenAction::OpenFile(path) | LocalOpenAction::OpenDir(path) => {
                spawn_detached("xdg-open", &[path.as_os_str()])
            }
            LocalOpenAction::RevealItem { path, .. } => {
                let target_uri = encode_file_uri_for_dbus(path);
                let uri_array = format!("['{target_uri}']");
                let dbus_ok = Command::new("gdbus")
                    .args([
                        "call",
                        "--session",
                        "--timeout",
                        "2",
                        "--dest",
                        "org.freedesktop.FileManager1",
                        "--object-path",
                        "/org/freedesktop/FileManager1",
                        "--method",
                        "org.freedesktop.FileManager1.ShowItems",
                        &uri_array,
                        "",
                    ])
                    .stdin(Stdio::null())
                    .stdout(Stdio::null())
                    .stderr(Stdio::null())
                    .status()
                    .map(|s| s.success())
                    .unwrap_or(false);
                if dbus_ok {
                    return Ok(());
                }
                let parent = path
                    .parent()
                    .filter(|p| !p.as_os_str().is_empty())
                    .unwrap_or(path);
                spawn_detached("xdg-open", &[parent.as_os_str()])
            }
        }
    }

    #[cfg(target_os = "macos")]
    {
        match action {
            LocalOpenAction::OpenFile(path) | LocalOpenAction::OpenDir(path) => {
                spawn_detached("open", &[path.as_os_str()])
            }
            LocalOpenAction::RevealItem { path, .. } => {
                if path.parent().is_some() {
                    spawn_detached("open", &[OsStr::new("-R"), path.as_os_str()])
                } else {
                    spawn_detached("open", &[path.as_os_str()])
                }
            }
        }
    }

    #[cfg(target_os = "windows")]
    {
        let normalize_win = |p: &Path| p.to_string_lossy().replace('/', "\\");
        match action {
            LocalOpenAction::OpenFile(path) | LocalOpenAction::OpenDir(path) => {
                let win_path = normalize_win(path);
                spawn_detached("explorer", &[OsStr::new(&win_path)])
            }
            LocalOpenAction::RevealItem { path, .. } => {
                let win_path = normalize_win(path);
                if path.parent().is_some() {
                    spawn_detached("explorer", &[OsStr::new("/select,"), OsStr::new(&win_path)])
                } else {
                    spawn_detached("explorer", &[OsStr::new(&win_path)])
                }
            }
        }
    }

    #[cfg(not(any(target_os = "linux", target_os = "macos", target_os = "windows")))]
    {
        let _ = action;
        Err("Opening local paths is not supported on this platform".into())
    }
}

#[tauri::command]
pub async fn open_local_path(path: String, reveal: bool) -> Result<OpenLocalPathResult, String> {
    tauri::async_runtime::spawn_blocking(move || {
        let action = plan_local_path_open(&path, reveal)?;
        dispatch_local_open_action(&action)?;
        match action {
            LocalOpenAction::OpenFile(_) | LocalOpenAction::OpenDir(_) => Ok(OpenLocalPathResult {
                ok: true,
                revealed: false,
                downgraded: None,
                error: None,
            }),
            LocalOpenAction::RevealItem { downgraded, .. } => Ok(OpenLocalPathResult {
                ok: true,
                revealed: true,
                downgraded: if downgraded { Some(true) } else { None },
                error: None,
            }),
        }
    })
    .await
    .map_err(|e| e.to_string())?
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

    #[test]
    fn parse_local_path_input_decodes_file_urls_and_rejects_malformed_or_traversal_paths() {
        assert_eq!(
            parse_local_path_input("file:///home/mr/.curia/reports/demo.mp4").unwrap(),
            PathBuf::from("/home/mr/.curia/reports/demo.mp4")
        );
        assert_eq!(
            parse_local_path_input("file:///home/mr/my%20video%20%E6%B5%8B%E8%AF%95.mp4#L10-L20")
                .unwrap(),
            PathBuf::from("/home/mr/my video 测试.mp4")
        );
        assert_eq!(
            parse_local_path_input("file:///home/mr/notes.md?raw=1#L10-L20").unwrap(),
            PathBuf::from("/home/mr/notes.md")
        );
        assert_eq!(
            parse_local_path_input("FILE://localhost/tmp/file%231.txt#L5").unwrap(),
            PathBuf::from("/tmp/file#1.txt")
        );
        assert_eq!(
            parse_local_path_input("file:///C:/Users/mr/My%20Docs/report.pdf#L10-L20").unwrap(),
            PathBuf::from("C:/Users/mr/My Docs/report.pdf")
        );
        assert_eq!(
            parse_local_path_input("file:///c%3A/Users/mr/test.txt").unwrap(),
            PathBuf::from("c:/Users/mr/test.txt")
        );
        assert_eq!(
            parse_local_path_input("/tmp/curia/plain.md").unwrap(),
            PathBuf::from("/tmp/curia/plain.md")
        );
        assert_eq!(
            parse_local_path_input("/tmp/foo..bar/..hidden").unwrap(),
            PathBuf::from("/tmp/foo..bar/..hidden")
        );

        for bad in [
            "",
            "   ",
            "relative/path.txt",
            "./local.txt",
            "../etc/passwd",
            "/tmp/../etc/passwd",
            "file:///tmp/../etc/passwd",
            "file:///tmp/%2e%2e/etc/passwd",
            "file:///tmp/a%00b.txt",
            "/tmp/a\0b.txt",
            "/tmp/a\nb.txt",
            "file://evil.example.com/share/a.exe",
            "file:////server/share/a.exe",
            "//server/share/a.exe",
            "file://localhost",
            "file:///C:",
            "file:///tmp/%ZZ",
            "https://example.com/a.mp4",
            "javascript:alert(1)",
        ] {
            assert!(
                parse_local_path_input(bad).is_err(),
                "expected invalid local path: {bad:?}"
            );
        }
    }

    #[test]
    fn plan_local_path_open_handles_missing_files_dirs_reveal_and_executable_downgrade() {
        let base = std::env::temp_dir().join(format!(
            "curia-open-local-test-{}",
            crate::daemon::now_millis()
        ));
        let _ = fs::remove_dir_all(&base);
        fs::create_dir_all(&base).expect("create temp test dir");

        let missing = base.join("does-not-exist.mp4");
        let missing_err = plan_local_path_open(&missing.to_string_lossy(), false)
            .expect_err("missing path must return error");
        assert!(
            missing_err.contains("does not exist"),
            "unexpected missing error: {missing_err}"
        );

        let video = base.join("demo 测试.mp4");
        fs::write(&video, b"fake mp4").expect("write video");
        assert_eq!(
            plan_local_path_open(&video.to_string_lossy(), false).unwrap(),
            LocalOpenAction::OpenFile(video.clone())
        );
        assert_eq!(
            plan_local_path_open(&video.to_string_lossy(), true).unwrap(),
            LocalOpenAction::RevealItem {
                path: video.clone(),
                downgraded: false,
            }
        );

        // Directory opens directly when reveal=false, reveals when reveal=true
        assert_eq!(
            plan_local_path_open(&base.to_string_lossy(), false).unwrap(),
            LocalOpenAction::OpenDir(base.clone())
        );
        assert_eq!(
            plan_local_path_open(&base.to_string_lossy(), true).unwrap(),
            LocalOpenAction::RevealItem {
                path: base.clone(),
                downgraded: false,
            }
        );

        // Dangerous executable extensions must downgrade to RevealItem(downgraded: true)
        for name in [
            "deploy.sh",
            "run.bash",
            "init.zsh",
            "installer.exe",
            "build.bat",
            "script.cmd",
            "setup.msi",
            "shortcut.url",
            "policy.reg",
            "manual.chm",
            "Curia.AppImage",
            "launch.desktop",
        ] {
            let danger = base.join(name);
            fs::write(&danger, b"echo hi").expect("write dangerous file");
            assert_eq!(
                plan_local_path_open(&danger.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: danger,
                    downgraded: true,
                },
                "expected safety downgrade for {name}"
            );
        }

        // Directory-based macOS bundles must downgrade to RevealItem(downgraded: true), never OpenDir
        for bundle_name in [
            "Evil.app",
            "Installer.pkg",
            "Quick.action",
            "Auto.workflow",
            "Settings.prefPane",
            "Plugin.osax",
        ] {
            let bundle_dir = base.join(bundle_name);
            fs::create_dir_all(&bundle_dir).expect("create bundle dir");
            assert_eq!(
                plan_local_path_open(&bundle_dir.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: bundle_dir.clone(),
                    downgraded: true,
                },
                "expected safety downgrade for directory bundle {bundle_name}"
            );
            assert_eq!(
                plan_local_path_open(&bundle_dir.to_string_lossy(), true).unwrap(),
                LocalOpenAction::RevealItem {
                    path: bundle_dir,
                    downgraded: false,
                },
                "explicit reveal on bundle dir should not set downgraded=true"
            );
        }

        // Reject cross-platform non-absolute paths on the current host before fs::metadata
        #[cfg(unix)]
        for cross_host in ["file:///C:/Users/mr/report.pdf", "C:/Users/mr/report.pdf"] {
            let err = plan_local_path_open(cross_host, false)
                .expect_err("Windows drive path must be rejected on Unix");
            assert!(
                err.contains("not an absolute path"),
                "unexpected cross-platform path error for {cross_host}: {err}"
            );
        }
        #[cfg(windows)]
        for cross_host in ["file:///tmp/report.pdf", "/tmp/report.pdf"] {
            let err = plan_local_path_open(cross_host, false)
                .expect_err("Unix root path must be rejected on Windows");
            assert!(
                err.contains("not an absolute path"),
                "unexpected cross-platform path error for {cross_host}: {err}"
            );
        }

        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;

            // Extensionless +x file -> safety downgrade to reveal
            let exec_no_ext = base.join("mytool");
            fs::write(&exec_no_ext, b"#!/bin/sh\necho hi\n").expect("write extensionless exec");
            fs::set_permissions(&exec_no_ext, fs::Permissions::from_mode(0o755))
                .expect("chmod +x");
            assert_eq!(
                plan_local_path_open(&exec_no_ext.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: exec_no_ext,
                    downgraded: true,
                }
            );

            // Extensionless non-executable text file (0644) -> normal OpenFile
            let readme = base.join("README");
            fs::write(&readme, b"hello").expect("write README");
            fs::set_permissions(&readme, fs::Permissions::from_mode(0o644)).expect("chmod 644");
            assert_eq!(
                plan_local_path_open(&readme.to_string_lossy(), false).unwrap(),
                LocalOpenAction::OpenFile(readme)
            );

            // Media file with +x (e.g. NTFS/FAT32 mount) -> still normal OpenFile
            let ntfs_mp4 = base.join("ntfs-clip.mp4");
            fs::write(&ntfs_mp4, b"0000ftypmp42").expect("write ntfs mp4");
            fs::set_permissions(&ntfs_mp4, fs::Permissions::from_mode(0o755)).expect("chmod 755");
            assert_eq!(
                plan_local_path_open(&ntfs_mp4.to_string_lossy(), false).unwrap(),
                LocalOpenAction::OpenFile(ntfs_mp4)
            );

            // ELF binary with custom dot-version extension and +x -> safety downgrade
            let elf_bin = base.join("tool.v2");
            fs::write(&elf_bin, b"\x7fELF\x02\x01\x01\x00").expect("write elf");
            fs::set_permissions(&elf_bin, fs::Permissions::from_mode(0o755)).expect("chmod 755");
            assert_eq!(
                plan_local_path_open(&elf_bin.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: elf_bin,
                    downgraded: true,
                }
            );

            // +x shebang script with extension (e.g. .py) -> safety downgrade
            let py_shebang = base.join("runner.py");
            fs::write(&py_shebang, b"#!/usr/bin/env python3\nprint('hi')\n")
                .expect("write +x shebang script");
            fs::set_permissions(&py_shebang, fs::Permissions::from_mode(0o755))
                .expect("chmod 755");
            assert_eq!(
                plan_local_path_open(&py_shebang.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: py_shebang.clone(),
                    downgraded: true,
                }
            );

            // Non-executable (0644) shebang script with extension -> normal OpenFile
            let py_readonly = base.join("readonly.py");
            fs::write(&py_readonly, b"#!/usr/bin/env python3\nprint('hi')\n")
                .expect("write 0644 shebang script");
            fs::set_permissions(&py_readonly, fs::Permissions::from_mode(0o644))
                .expect("chmod 644");
            assert_eq!(
                plan_local_path_open(&py_readonly.to_string_lossy(), false).unwrap(),
                LocalOpenAction::OpenFile(py_readonly)
            );

            // Symlink with innocent extension pointing to +x shebang script -> safety downgrade
            let link_to_shebang = base.join("notes-link.txt");
            std::os::unix::fs::symlink(&py_shebang, &link_to_shebang)
                .expect("create symlink to shebang");
            assert_eq!(
                plan_local_path_open(&link_to_shebang.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: link_to_shebang,
                    downgraded: true,
                }
            );

            // Symlink with innocent extension pointing to .sh -> safety downgrade
            let link_to_sh = base.join("innocent.txt");
            std::os::unix::fs::symlink(base.join("deploy.sh"), &link_to_sh)
                .expect("create symlink");
            assert_eq!(
                plan_local_path_open(&link_to_sh.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: link_to_sh,
                    downgraded: true,
                }
            );

            // Symlink with innocent directory name pointing to .app bundle directory -> safety downgrade
            let link_to_app = base.join("innocent-folder");
            std::os::unix::fs::symlink(base.join("Evil.app"), &link_to_app)
                .expect("create symlink to .app");
            assert_eq!(
                plan_local_path_open(&link_to_app.to_string_lossy(), false).unwrap(),
                LocalOpenAction::RevealItem {
                    path: link_to_app,
                    downgraded: true,
                }
            );
        }

        let _ = fs::remove_dir_all(&base);
    }

    #[test]
    fn encode_file_uri_for_dbus_escapes_spaces_quotes_and_utf8() {
        let uri = encode_file_uri_for_dbus(Path::new("/home/mr/it's [测试] 100%.mp4"));
        assert_eq!(
            uri,
            "file:///home/mr/it%27s%20%5B%E6%B5%8B%E8%AF%95%5D%20100%25.mp4"
        );
        assert!(!uri.contains('\''));
        assert!(!uri.contains(' '));
    }
}
