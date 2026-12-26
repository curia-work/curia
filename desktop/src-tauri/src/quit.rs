use crate::daemon::{query_active_sub_workers, read_daemon_info, stop_active_sub_workers, stop_daemon, ActiveWorker};
use serde::Serialize;
use std::path::Path;
use std::sync::atomic::Ordering;
use tauri::{AppHandle, Manager};
use tauri_plugin_dialog::{DialogExt, MessageDialogButtons, MessageDialogKind, MessageDialogResult};

pub const BTN_QUIT_SHELL_ONLY: &str = "仅退出桌面壳（后台继续跑）";
pub const BTN_STOP_ALL_AND_QUIT: &str = "停止在跑任务并彻底退出";
pub const BTN_CANCEL: &str = "取消";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QuitChoice { Cancel, QuitShellOnly, StopWorkersAndQuit }

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QuitContext {
    pub daemon_running: bool,
    pub daemon_started_by_shell: bool,
    pub active_workers: Vec<ActiveWorker>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum QuitPlan {
    ImmediateExit { stop_daemon: bool },
    Confirm { title: String, message: String },
}

pub fn build_quit_plan(ctx: &QuitContext) -> QuitPlan {
    if ctx.active_workers.is_empty() {
        return QuitPlan::ImmediateExit { stop_daemon: ctx.daemon_running };
    }
    let lines: Vec<String> = ctx.active_workers.iter().map(|w| {
        if w.engine.is_empty() { format!("• {} ({})", w.name, w.status) } else { format!("• {} [{}/{}]", w.name, w.engine, w.status) }
    }).collect();
    let n = ctx.active_workers.len();
    QuitPlan::Confirm {
        title: format!("仍有 {n} 个正在进行的 Sub Worker"),
        message: format!(
            "当前有 {n} 个正在运行的后台任务：\n{}\n\n请选择退出方式：\n• {BTN_QUIT_SHELL_ONLY}：关闭桌面窗口，后台保留任务继续运行\n• {BTN_STOP_ALL_AND_QUIT}：先停止以上任务与本地 Daemon，再退出",
            lines.join("\n")
        ),
    }
}

pub fn map_dialog_result(res: &MessageDialogResult) -> QuitChoice {
    match res {
        MessageDialogResult::Yes => QuitChoice::QuitShellOnly,
        MessageDialogResult::No => QuitChoice::StopWorkersAndQuit,
        MessageDialogResult::Custom(s) if s == BTN_QUIT_SHELL_ONLY => QuitChoice::QuitShellOnly,
        MessageDialogResult::Custom(s) if s == BTN_STOP_ALL_AND_QUIT => QuitChoice::StopWorkersAndQuit,
        _ => QuitChoice::Cancel,
    }
}

pub fn collect_quit_context(home: &Path, daemon_started_by_shell: bool) -> QuitContext {
    let info = read_daemon_info(home);
    let active_workers = if info.found { query_active_sub_workers(&info.url, &info.token).unwrap_or_default() } else { Vec::new() };
    QuitContext { daemon_running: info.found, daemon_started_by_shell, active_workers }
}

pub fn execute_quit_choice(app: &AppHandle, home: &Path, choice: QuitChoice, workers: &[ActiveWorker]) {
    if choice == QuitChoice::Cancel { return; }
    if choice == QuitChoice::StopWorkersAndQuit {
        let info = read_daemon_info(home);
        if info.found {
            if !workers.is_empty() { stop_active_sub_workers(&info.url, &info.token, workers); }
            let _ = stop_daemon(home);
        }
    }
    if let Some(state) = app.try_state::<crate::AppState>() {
        state.quitting.store(true, Ordering::SeqCst);
        if let Some(win) = app.get_webview_window("main") { crate::window_state::save_window_state(&win, home); }
    }
    app.exit(0);
}

pub fn handle_quit_request(app: AppHandle) {
    std::thread::spawn(move || {
        let (home, started) = {
            let st = app.state::<crate::AppState>();
            (st.curia_home.clone(), st.daemon_started_by_shell.load(Ordering::SeqCst))
        };
        let ctx = collect_quit_context(&home, started);
        match build_quit_plan(&ctx) {
            QuitPlan::ImmediateExit { stop_daemon: stop } => {
                let choice = if stop { QuitChoice::StopWorkersAndQuit } else { QuitChoice::QuitShellOnly };
                execute_quit_choice(&app, &home, choice, &[]);
            }
            QuitPlan::Confirm { title, message } => {
                let res = app.dialog().message(message).title(title).kind(MessageDialogKind::Warning)
                    .buttons(MessageDialogButtons::YesNoCancelCustom(BTN_QUIT_SHELL_ONLY.into(), BTN_STOP_ALL_AND_QUIT.into(), BTN_CANCEL.into()))
                    .blocking_show_with_result();
                execute_quit_choice(&app, &home, map_dialog_result(&res), &ctx.active_workers);
            }
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn immediate_exit_when_no_active_sub_workers() {
        let running = QuitContext { daemon_running: true, daemon_started_by_shell: true, active_workers: vec![] };
        assert_eq!(build_quit_plan(&running), QuitPlan::ImmediateExit { stop_daemon: true });
        let stopped = QuitContext { daemon_running: false, daemon_started_by_shell: false, active_workers: vec![] };
        assert_eq!(build_quit_plan(&stopped), QuitPlan::ImmediateExit { stop_daemon: false });
    }
    #[test]
    fn confirms_and_maps_three_way_results() {
        let ctx = QuitContext {
            daemon_running: true, daemon_started_by_shell: true,
            active_workers: vec![ActiveWorker { name: "feat-auth".into(), status: "running".into(), raw_state: "WORKING".into(), engine: "claude".into() }],
        };
        match build_quit_plan(&ctx) {
            QuitPlan::Confirm { title, message } => assert!(title.contains("1") && message.contains("feat-auth") && message.contains(BTN_QUIT_SHELL_ONLY)),
            other => panic!("unexpected plan: {other:?}"),
        }
        assert_eq!(map_dialog_result(&MessageDialogResult::Yes), QuitChoice::QuitShellOnly);
        assert_eq!(map_dialog_result(&MessageDialogResult::No), QuitChoice::StopWorkersAndQuit);
        assert_eq!(map_dialog_result(&MessageDialogResult::Cancel), QuitChoice::Cancel);
        assert_eq!(map_dialog_result(&MessageDialogResult::Custom(BTN_STOP_ALL_AND_QUIT.into())), QuitChoice::StopWorkersAndQuit);
    }
}
