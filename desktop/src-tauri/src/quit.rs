use crate::daemon::{query_quit_daemon_status, read_daemon_info, stop_active_sub_workers, stop_daemon, ActiveWorker};
use serde::Serialize;
use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};
use tauri::{AppHandle, Manager};
use tauri_plugin_dialog::{DialogExt, MessageDialogButtons, MessageDialogKind, MessageDialogResult};

pub const BTN_QUIT_SHELL_ONLY: &str = "仅退出桌面壳（后台继续跑）";
pub const BTN_STOP_ALL_AND_QUIT: &str = "停止在跑任务并彻底退出";
pub const BTN_STOP_DAEMON_AND_QUIT: &str = "停止本地 Daemon 并彻底退出";
pub const BTN_CANCEL: &str = "取消";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum QuitChoice { Cancel, QuitShellOnly, StopWorkersAndQuit }

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QuitContext {
    pub daemon_running: bool,
    pub daemon_started_by_shell: bool,
    #[serde(default)]
    pub secretary_running: bool,
    pub active_workers: Vec<ActiveWorker>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub worker_query_error: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum QuitPlan {
    ImmediateExit { stop_daemon: bool },
    Confirm {
        title: String,
        message: String,
        stop_button_label: String,
    },
}

pub struct QuitInProgressGuard<F: FnOnce()> {
    on_drop: Option<F>,
}

impl<F: FnOnce()> Drop for QuitInProgressGuard<F> {
    fn drop(&mut self) {
        if let Some(release) = self.on_drop.take() {
            release();
        }
    }
}

pub fn try_begin_quit<F: FnOnce()>(flag: &AtomicBool, on_drop: F) -> Option<QuitInProgressGuard<F>> {
    flag.compare_exchange(false, true, Ordering::SeqCst, Ordering::SeqCst)
        .ok()
        .map(|_| QuitInProgressGuard { on_drop: Some(on_drop) })
}

pub fn build_quit_plan(ctx: &QuitContext) -> QuitPlan {
    if !ctx.daemon_running && ctx.worker_query_error.is_none() {
        return QuitPlan::ImmediateExit { stop_daemon: false };
    }
    if let Some(err) = ctx.worker_query_error.as_deref() {
        let detail = if err.trim().is_empty() { "查询超时或连接失败" } else { err.trim() };
        return QuitPlan::Confirm {
            title: "无法确认后台 Sub Worker 状态".into(),
            message: format!(
                "查询本地 Daemon 在跑任务状态失败或超时（状态未知）：\n{detail}\n\n为避免误杀正在运行的后台任务，请选择退出方式：\n• {BTN_QUIT_SHELL_ONLY}：仅退出桌面界面，保留本地 Daemon 继续运行\n• {BTN_STOP_ALL_AND_QUIT}：强制停止本地 Daemon 并彻底退出\n• {BTN_CANCEL}：取消退出"
            ),
            stop_button_label: BTN_STOP_ALL_AND_QUIT.into(),
        };
    }
    if !ctx.active_workers.is_empty() {
        let lines: Vec<String> = ctx.active_workers.iter().map(|w| {
            if w.engine.is_empty() { format!("• {} ({})", w.name, w.status) } else { format!("• {} [{}/{}]", w.name, w.engine, w.status) }
        }).collect();
        let n = ctx.active_workers.len();
        return QuitPlan::Confirm {
            title: format!("仍有 {n} 个正在进行的 Sub Worker"),
            message: format!(
                "当前有 {n} 个正在运行的后台任务：\n{}\n\n请选择退出方式：\n• {BTN_QUIT_SHELL_ONLY}：关闭桌面窗口，后台保留任务继续运行\n• {BTN_STOP_ALL_AND_QUIT}：先停止以上任务与本地 Daemon，再退出\n• {BTN_CANCEL}：取消退出",
                lines.join("\n")
            ),
            stop_button_label: BTN_STOP_ALL_AND_QUIT.into(),
        };
    }
    let (title, summary) = if ctx.secretary_running {
        (
            "本地 Daemon 与秘书仍在后台运行",
            "本地 Curia Daemon 及终端秘书会话仍在后台运行（停止 Daemon 会中断秘书监听与事件投递）。",
        )
    } else {
        (
            "本地 Daemon 仍在后台运行",
            "本地 Curia Daemon 仍在后台运行，退出桌面壳不会自动影响终端中的会话。",
        )
    };
    QuitPlan::Confirm {
        title: title.into(),
        message: format!(
            "{summary}\n\n请选择退出方式：\n• {BTN_QUIT_SHELL_ONLY}：仅关闭桌面窗口，保留本地 Daemon 继续运行\n• {BTN_STOP_DAEMON_AND_QUIT}：停止本地 Daemon 并彻底退出\n• {BTN_CANCEL}：取消退出"
        ),
        stop_button_label: BTN_STOP_DAEMON_AND_QUIT.into(),
    }
}

pub fn map_dialog_result(res: &MessageDialogResult) -> QuitChoice {
    match res {
        MessageDialogResult::Yes => QuitChoice::QuitShellOnly,
        MessageDialogResult::No => QuitChoice::StopWorkersAndQuit,
        MessageDialogResult::Custom(s) if s == BTN_QUIT_SHELL_ONLY => QuitChoice::QuitShellOnly,
        MessageDialogResult::Custom(s)
            if s == BTN_STOP_ALL_AND_QUIT || s == BTN_STOP_DAEMON_AND_QUIT =>
        {
            QuitChoice::StopWorkersAndQuit
        }
        _ => QuitChoice::Cancel,
    }
}

pub fn collect_quit_context(home: &Path, daemon_started_by_shell: bool) -> QuitContext {
    let info = read_daemon_info(home);
    if !info.found {
        return QuitContext {
            daemon_running: false,
            daemon_started_by_shell,
            secretary_running: false,
            active_workers: Vec::new(),
            worker_query_error: None,
        };
    }
    match query_quit_daemon_status(&info.url, &info.token) {
        Ok((active_workers, secretary_running)) => QuitContext {
            daemon_running: true,
            daemon_started_by_shell,
            secretary_running,
            active_workers,
            worker_query_error: None,
        },
        Err(err) => {
            eprintln!("[curia-desktop] failed to query active sub-workers before quit: {err}");
            QuitContext {
                daemon_running: true,
                daemon_started_by_shell,
                secretary_running: false,
                active_workers: Vec::new(),
                worker_query_error: Some(err),
            }
        }
    }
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
    let guard = {
        let st = app.state::<crate::AppState>();
        if st.quitting.load(Ordering::SeqCst) {
            return;
        }
        let app_for_drop = app.clone();
        match try_begin_quit(&st.quit_in_progress, move || {
            if let Some(s) = app_for_drop.try_state::<crate::AppState>() {
                s.quit_in_progress.store(false, Ordering::SeqCst);
            }
        }) {
            Some(g) => g,
            None => return,
        }
    };
    std::thread::spawn(move || {
        let _guard = guard;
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
            QuitPlan::Confirm { title, message, stop_button_label } => {
                let res = app.dialog().message(message).title(title).kind(MessageDialogKind::Warning)
                    .buttons(MessageDialogButtons::YesNoCancelCustom(BTN_QUIT_SHELL_ONLY.into(), stop_button_label, BTN_CANCEL.into()))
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
    fn immediate_exit_only_when_daemon_is_not_running() {
        let stopped = QuitContext {
            daemon_running: false,
            daemon_started_by_shell: false,
            secretary_running: false,
            active_workers: vec![],
            worker_query_error: None,
        };
        assert_eq!(build_quit_plan(&stopped), QuitPlan::ImmediateExit { stop_daemon: false });
    }

    #[test]
    fn confirms_three_way_when_daemon_running_even_without_active_sub_workers() {
        let daemon_only = QuitContext {
            daemon_running: true,
            daemon_started_by_shell: true,
            secretary_running: false,
            active_workers: vec![],
            worker_query_error: None,
        };
        match build_quit_plan(&daemon_only) {
            QuitPlan::Confirm { title, message, stop_button_label } => {
                assert!(title.contains("Daemon"), "unexpected title: {title}");
                assert!(message.contains(BTN_QUIT_SHELL_ONLY));
                assert!(message.contains(BTN_STOP_DAEMON_AND_QUIT));
                assert!(message.contains(BTN_CANCEL));
                assert_eq!(stop_button_label, BTN_STOP_DAEMON_AND_QUIT);
            }
            other => panic!("expected Confirm when daemon is running, got: {other:?}"),
        }

        let with_secretary = QuitContext {
            daemon_running: true,
            daemon_started_by_shell: false,
            secretary_running: true,
            active_workers: vec![],
            worker_query_error: None,
        };
        match build_quit_plan(&with_secretary) {
            QuitPlan::Confirm { title, message, stop_button_label } => {
                assert!(title.contains("秘书"), "unexpected title: {title}");
                assert!(message.contains("秘书"));
                assert!(message.contains(BTN_QUIT_SHELL_ONLY));
                assert!(message.contains(BTN_STOP_DAEMON_AND_QUIT));
                assert!(message.contains(BTN_CANCEL));
                assert_eq!(stop_button_label, BTN_STOP_DAEMON_AND_QUIT);
            }
            other => panic!("expected Confirm when secretary & daemon running, got: {other:?}"),
        }
    }

    #[test]
    fn fail_closed_confirm_when_worker_query_fails_or_times_out() {
        let ctx = QuitContext {
            daemon_running: true,
            daemon_started_by_shell: true,
            secretary_running: false,
            active_workers: vec![],
            worker_query_error: Some("request timed out after 4s".into()),
        };
        match build_quit_plan(&ctx) {
            QuitPlan::Confirm { title, message, stop_button_label } => {
                assert!(title.contains("无法确认"), "unexpected title: {title}");
                assert!(message.contains("状态未知"));
                assert!(message.contains("request timed out after 4s"));
                assert!(message.contains(BTN_QUIT_SHELL_ONLY));
                assert!(message.contains(BTN_STOP_ALL_AND_QUIT));
                assert!(message.contains(BTN_CANCEL));
                assert_eq!(stop_button_label, BTN_STOP_ALL_AND_QUIT);
            }
            other => panic!("expected fail-closed Confirm, got: {other:?}"),
        }

        // Even an empty error string must fail closed (never silently kill daemon).
        let empty_err = QuitContext {
            worker_query_error: Some(String::new()),
            ..ctx
        };
        assert!(matches!(build_quit_plan(&empty_err), QuitPlan::Confirm { .. }));
    }

    #[test]
    fn confirms_and_maps_three_way_results() {
        let ctx = QuitContext {
            daemon_running: true,
            daemon_started_by_shell: true,
            secretary_running: true,
            active_workers: vec![ActiveWorker { name: "feat-auth".into(), status: "running".into(), raw_state: "WORKING".into(), engine: "claude".into() }],
            worker_query_error: None,
        };
        match build_quit_plan(&ctx) {
            QuitPlan::Confirm { title, message, stop_button_label } => {
                assert!(title.contains("1") && message.contains("feat-auth") && message.contains(BTN_QUIT_SHELL_ONLY));
                assert_eq!(stop_button_label, BTN_STOP_ALL_AND_QUIT);
            }
            other => panic!("unexpected plan: {other:?}"),
        }
        assert_eq!(map_dialog_result(&MessageDialogResult::Yes), QuitChoice::QuitShellOnly);
        assert_eq!(map_dialog_result(&MessageDialogResult::No), QuitChoice::StopWorkersAndQuit);
        assert_eq!(map_dialog_result(&MessageDialogResult::Cancel), QuitChoice::Cancel);
        assert_eq!(map_dialog_result(&MessageDialogResult::Custom(BTN_QUIT_SHELL_ONLY.into())), QuitChoice::QuitShellOnly);
        assert_eq!(map_dialog_result(&MessageDialogResult::Custom(BTN_STOP_ALL_AND_QUIT.into())), QuitChoice::StopWorkersAndQuit);
        assert_eq!(map_dialog_result(&MessageDialogResult::Custom(BTN_STOP_DAEMON_AND_QUIT.into())), QuitChoice::StopWorkersAndQuit);
    }

    #[test]
    fn quit_in_progress_guard_blocks_reentry_and_resets_on_drop_and_panic() {
        let flag = AtomicBool::new(false);
        {
            let _g1 = try_begin_quit(&flag, || flag.store(false, Ordering::SeqCst))
                .expect("first acquire must succeed");
            assert!(flag.load(Ordering::SeqCst));
            // Re-entrant acquire while dialog is open must be rejected.
            assert!(try_begin_quit(&flag, || flag.store(false, Ordering::SeqCst)).is_none());
        }
        // After guard drops (e.g. user clicked Cancel), flag is reset to false and next quit succeeds.
        assert!(!flag.load(Ordering::SeqCst));
        {
            let _g2 = try_begin_quit(&flag, || flag.store(false, Ordering::SeqCst))
                .expect("acquire after cancel must succeed");
            assert!(flag.load(Ordering::SeqCst));
        }
        assert!(!flag.load(Ordering::SeqCst));

        // Even on panic inside guarded scope, RAII Drop restores flag to false.
        let res = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let _g = try_begin_quit(&flag, || flag.store(false, Ordering::SeqCst))
                .expect("acquire before panic");
            panic!("simulated dialog failure");
        }));
        assert!(res.is_err());
        assert!(!flag.load(Ordering::SeqCst));
    }
}
