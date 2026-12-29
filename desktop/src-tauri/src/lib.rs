mod clipboard;
mod commands;
mod daemon;
mod quit;
mod window_state;

use crate::daemon::{ensure_daemon_ready, resolve_curia_home, restart_daemon, BootstrapState};
use crate::quit::handle_quit_request;
use serde::Serialize;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Mutex;
use tauri::menu::{Menu, MenuItem, PredefinedMenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{AppHandle, Emitter, Manager, WindowEvent};

pub const EVENT_BOOTSTRAP_STATE: &str = "curia://bootstrap-state";
pub const EVENT_WINDOW_MAXIMIZED: &str = "curia://window-maximized";
pub const EVENT_WINDOW_ACTIVITY: &str = "curia://window-activity";

pub struct AppState {
    pub curia_home: PathBuf,
    pub daemon_started_by_shell: AtomicBool,
    pub quitting: AtomicBool,
    pub quit_in_progress: AtomicBool,
    pub bootstrap_lock: Mutex<()>,
    pub last_bootstrap: Mutex<Option<BootstrapState>>,
}

#[derive(Debug, Clone, Serialize)]
struct WindowActivity { focused: bool, minimized: bool, visible: bool }

pub fn run_daemon_bootstrap(app: &AppHandle, force_restart: bool) -> BootstrapState {
    let state = app.state::<AppState>();
    let _guard = state.bootstrap_lock.lock().ok();
    let emit = |s: &BootstrapState| { let _ = app.emit(EVENT_BOOTSTRAP_STATE, s); };
    let (bs, started) = if force_restart { restart_daemon(&state.curia_home, emit) } else { ensure_daemon_ready(&state.curia_home, emit) };
    if started { state.daemon_started_by_shell.store(true, Ordering::SeqCst); }
    if let Ok(mut last) = state.last_bootstrap.lock() { *last = Some(bs.clone()); };
    bs
}

fn show_main_window(app: &AppHandle) {
    if let Some(win) = app.get_webview_window("main") {
        let _ = win.unminimize();
        let _ = win.show();
        let _ = win.set_focus();
        let _ = app.emit(EVENT_WINDOW_ACTIVITY, WindowActivity { focused: true, minimized: false, visible: true });
    }
}

fn setup_tray(app: &tauri::App) -> tauri::Result<()> {
    let open = MenuItem::with_id(app, "open", "打开 Curia Workbench", true, None::<&str>)?;
    let sep1 = PredefinedMenuItem::separator(app)?;
    let restart = MenuItem::with_id(app, "restart_daemon", "重启 Daemon", true, None::<&str>)?;
    let sep2 = PredefinedMenuItem::separator(app)?;
    let quit = MenuItem::with_id(app, "quit", "退出 Curia", true, Some("CmdOrCtrl+Q"))?;
    let menu = Menu::with_items(app, &[&open, &sep1, &restart, &sep2, &quit])?;
    let mut builder = TrayIconBuilder::with_id("curia-tray")
        .tooltip("Curia Workbench").menu(&menu).show_menu_on_left_click(false)
        .on_menu_event(|app, ev| match ev.id().as_ref() {
            "open" => show_main_window(app),
            "restart_daemon" => { let h = app.clone(); std::thread::spawn(move || { let _ = run_daemon_bootstrap(&h, true); }); }
            "quit" => handle_quit_request(app.clone()),
            _ => {}
        })
        .on_tray_icon_event(|tray, ev| {
            if let TrayIconEvent::Click { button: MouseButton::Left, button_state: MouseButtonState::Up, .. } = ev {
                show_main_window(tray.app_handle());
            }
        });
    if let Some(icon) = app.default_window_icon().cloned() { builder = builder.icon(icon); }
    builder.build(app)?;
    Ok(())
}

pub fn run() {
    let app_state = AppState {
        curia_home: resolve_curia_home(), daemon_started_by_shell: AtomicBool::new(false),
        quitting: AtomicBool::new(false), quit_in_progress: AtomicBool::new(false),
        bootstrap_lock: Mutex::new(()), last_bootstrap: Mutex::new(None),
    };
    tauri::Builder::default()
        .manage(app_state)
        .plugin(tauri_plugin_single_instance::init(|app, _, _| show_main_window(app)))
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_clipboard_manager::init())
        .invoke_handler(tauri::generate_handler![
            commands::get_app_info, commands::get_daemon_info, commands::ensure_daemon_ready_cmd,
            commands::get_bootstrap_state, commands::restart_daemon_cmd, commands::get_quit_context,
            commands::request_quit, commands::execute_quit, commands::show_native_notification,
            commands::read_clipboard_image, commands::write_clipboard_text, commands::pick_files,
            commands::open_external_url, commands::open_local_path, commands::set_window_title,
            commands::minimize_window,
            commands::toggle_maximize_window, commands::hide_window_to_tray, commands::is_window_maximized,
        ])
        .setup(|app| {
            let st = app.state::<AppState>();
            if let Some(win) = app.get_webview_window("main") { window_state::restore_window_state(&win, &st.curia_home); }
            if let Err(err) = setup_tray(app) { eprintln!("[curia-desktop] tray init warning: {err}"); }
            let h = app.handle().clone();
            std::thread::spawn(move || { let _ = run_daemon_bootstrap(&h, false); });
            Ok(())
        })
        .on_window_event(|window, event| {
            let app = window.app_handle();
            match event {
                WindowEvent::CloseRequested { api, .. } => {
                    let st = app.state::<AppState>();
                    if !st.quitting.load(Ordering::SeqCst) {
                        api.prevent_close();
                        if let Some(win) = app.get_webview_window(window.label()) { window_state::save_window_state(&win, &st.curia_home); }
                        let _ = window.hide();
                        let _ = app.emit(EVENT_WINDOW_ACTIVITY, WindowActivity { focused: false, minimized: false, visible: false });
                    }
                }
                WindowEvent::Resized(_) => if let Ok(max) = window.is_maximized() { let _ = app.emit(EVENT_WINDOW_MAXIMIZED, max); },
                WindowEvent::Focused(focused) => {
                    let _ = app.emit(EVENT_WINDOW_ACTIVITY, WindowActivity {
                        focused: *focused, minimized: window.is_minimized().unwrap_or(false), visible: window.is_visible().unwrap_or(true),
                    });
                }
                _ => {}
            }
        })
        .run(tauri::generate_context!())
        .expect("error while running Curia Workbench");
}

#[cfg(test)]
mod tests {
    #[cfg(not(dev))]
    #[test]
    fn embedded_frontend_dist_contains_index_html() {
        use tauri::utils::assets::AssetKey;

        let ctx: tauri::Context<tauri::Wry> = tauri::generate_context!();
        let asset = ctx
            .assets()
            .get(&AssetKey::from("index.html"))
            .expect("custom-protocol build must embed frontendDist/index.html");
        let html = std::str::from_utf8(asset.as_ref())
            .expect("embedded index.html must be valid UTF-8");
        assert!(
            html.contains("Curia Workbench") && html.contains("id=\"root\""),
            "embedded index.html should be the built Curia Workbench SPA"
        );
    }
}
