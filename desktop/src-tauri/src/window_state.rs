use serde::{Deserialize, Serialize};
use std::fs;
use std::path::Path;
use tauri::{PhysicalPosition, PhysicalSize, WebviewWindow};

const STATE_FILE: &str = "desktop-window-state.json";
const MIN_W: u32 = 960;
const MIN_H: u32 = 620;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SavedWindowState {
    pub width: u32,
    pub height: u32,
    pub x: i32,
    pub y: i32,
    pub maximized: bool,
}

pub fn restore_window_state(win: &WebviewWindow, home: &Path) {
    let Ok(raw) = fs::read_to_string(home.join(STATE_FILE)) else { return };
    let Ok(s) = serde_json::from_str::<SavedWindowState>(&raw) else { return };
    if (MIN_W..=8192).contains(&s.width) && (MIN_H..=8192).contains(&s.height) {
        let _ = win.set_size(PhysicalSize::new(s.width, s.height));
    }
    if (-4000..=16000).contains(&s.x) && (-4000..=16000).contains(&s.y) {
        let _ = win.set_position(PhysicalPosition::new(s.x, s.y));
    }
    if s.maximized {
        let _ = win.maximize();
    }
}

pub fn save_window_state(win: &WebviewWindow, home: &Path) {
    if win.is_minimized().unwrap_or(false) {
        return;
    }
    let (Ok(size), Ok(pos)) = (win.outer_size(), win.outer_position()) else { return };
    if size.width < MIN_W || size.height < MIN_H {
        return;
    }
    let state = SavedWindowState {
        width: size.width,
        height: size.height,
        x: pos.x,
        y: pos.y,
        maximized: win.is_maximized().unwrap_or(false),
    };
    let _ = fs::create_dir_all(home);
    if let Ok(json) = serde_json::to_string_pretty(&state) {
        let _ = fs::write(home.join(STATE_FILE), json);
    }
}
