use serde::{Deserialize, Serialize};
use std::fs;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const DEFAULT_PORT: u16 = 17830;
const HEALTH_TIMEOUT: Duration = Duration::from_millis(1200);
const STATE_QUERY_TIMEOUT: Duration = Duration::from_secs(4);
const CONTROL_TIMEOUT: Duration = Duration::from_secs(10);
const STARTUP_WAIT: Duration = Duration::from_secs(12);

pub const SCRUBBED_ENV_VARS: &[&str] = &[
    "CURIA_WORKER", "CURIA_TASK_ID", "CURIA_SUBAGENT", "CURIA_BRIDGE_SOCK", "CURIA_BRIDGE_TOKEN",
    "TMUX", "TMUX_PANE", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID",
];

#[derive(Debug, Clone, Deserialize)]
struct DaemonJson {
    #[serde(default)] pid: u32,
    #[serde(default)] port: u16,
    #[serde(default)] url: String,
    #[serde(default)] token_file: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct LocalDaemonInfo {
    pub found: bool,
    pub url: String,
    pub port: u16,
    pub token: String,
    #[serde(skip_serializing_if = "Option::is_none")] pub pid: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct BootstrapState {
    pub phase: String,
    pub daemon_running: bool,
    pub secretary_running: bool,
    pub daemon_url: String,
    pub daemon_port: u16,
    pub token: String,
    #[serde(skip_serializing_if = "Option::is_none")] pub curia_bin: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")] pub curia_home: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")] pub started_daemon: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")] pub error: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")] pub detail: Option<String>,
    pub updated_at: u64,
}

impl BootstrapState {
    fn from_info(phase: &str, info: &LocalDaemonInfo, home: &str, bin: Option<String>) -> Self {
        let ready = phase == "ready";
        Self {
            phase: phase.into(), daemon_running: ready, secretary_running: ready,
            daemon_url: info.url.clone(), daemon_port: info.port, token: info.token.clone(),
            curia_bin: bin, curia_home: Some(home.into()), started_daemon: Some(false),
            error: None, detail: None, updated_at: now_millis(),
        }
    }
    fn fail(self, error: impl Into<String>, detail: impl Into<String>) -> Self {
        Self { phase: "error".into(), error: Some(error.into()), detail: Some(detail.into()), updated_at: now_millis(), ..self }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct ActiveWorker {
    pub name: String,
    pub status: String,
    #[serde(default)] pub raw_state: String,
    #[serde(default)] pub engine: String,
}

pub fn now_millis() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map(|d| d.as_millis() as u64).unwrap_or(0)
}

pub fn resolve_curia_home() -> PathBuf {
    if let Ok(raw) = std::env::var("CURIA_HOME") {
        if !raw.trim().is_empty() { return PathBuf::from(raw.trim()); }
    }
    std::env::var_os("HOME").or_else(|| std::env::var_os("USERPROFILE"))
        .map(|h| PathBuf::from(h).join(".curia"))
        .unwrap_or_else(|| PathBuf::from(".curia"))
}

fn read_token_file(path: &Path) -> String {
    fs::read_to_string(path).map(|s| s.trim().to_string()).unwrap_or_default()
}

pub fn probe_health(base_url: &str) -> bool {
    let url = format!("{}/api/health", base_url.trim_end_matches('/'));
    ureq::AgentBuilder::new().timeout(HEALTH_TIMEOUT).build().get(&url).call().map(|r| r.status() == 200).unwrap_or(false)
}

pub fn read_daemon_info(home: &Path) -> LocalDaemonInfo {
    let fallback = LocalDaemonInfo {
        found: false, url: format!("http://127.0.0.1:{DEFAULT_PORT}"),
        port: DEFAULT_PORT, token: read_token_file(&home.join("daemon.token")), pid: None,
    };
    let Ok(raw) = fs::read_to_string(home.join("daemon.json")) else { return fallback };
    let Ok(p) = serde_json::from_str::<DaemonJson>(&raw) else { return fallback };
    let port = if p.port > 0 { p.port } else { DEFAULT_PORT };
    let url = if p.url.trim().is_empty() { format!("http://127.0.0.1:{port}") } else { p.url.trim().trim_end_matches('/').to_string() };
    let tok_path = if p.token_file.trim().is_empty() { home.join("daemon.token") } else { PathBuf::from(p.token_file.trim()) };
    LocalDaemonInfo { found: probe_health(&url), url, port, token: read_token_file(&tok_path), pid: (p.pid > 0).then_some(p.pid) }
}

pub fn find_curia_bin() -> Option<PathBuf> {
    if let Ok(explicit) = std::env::var("CURIA_BIN") {
        let p = PathBuf::from(explicit.trim());
        if p.is_file() { return Some(p); }
    }
    let bin = if cfg!(windows) { "curia.exe" } else { "curia" };
    let mut cands = Vec::new();
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() { cands.push(dir.join(bin)); }
    }
    if let Some(home) = std::env::var_os("HOME") { cands.push(PathBuf::from(home).join(".local/bin").join(bin)); }
    cands.extend([PathBuf::from("/usr/local/bin").join(bin), PathBuf::from("/opt/homebrew/bin").join(bin)]);
    if let Some(path_var) = std::env::var_os("PATH") {
        cands.extend(std::env::split_paths(&path_var).map(|d| d.join(bin)));
    }
    cands.into_iter().find(|p| p.is_file())
}

pub fn build_curia_command(curia_bin: &Path, home: &Path, args: &[&str]) -> Command {
    let mut cmd = Command::new(curia_bin);
    for key in SCRUBBED_ENV_VARS { cmd.env_remove(key); }
    cmd.env("CURIA_HOME", home).args(args).args(["--home", &home.to_string_lossy()])
        .stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::piped());
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        unsafe { cmd.pre_exec(|| { libc::setsid(); Ok(()) }); }
    }
    cmd
}

pub fn ensure_daemon_ready<F: FnMut(&BootstrapState)>(home: &Path, mut emit: F) -> (BootstrapState, bool) {
    let home_s = home.to_string_lossy().to_string();
    let bin = find_curia_bin();
    let bin_s = bin.as_ref().map(|p| p.to_string_lossy().to_string());
    let existing = read_daemon_info(home);
    if existing.found {
        let ready = BootstrapState::from_info("ready", &existing, &home_s, bin_s);
        emit(&ready);
        return (ready, false);
    }
    let starting = BootstrapState::from_info("starting_daemon", &existing, &home_s, bin_s.clone());
    emit(&starting);

    let Some(curia_bin) = bin else {
        let err = starting.fail("未找到 curia 命令，请先安装 curia CLI 或设置 CURIA_BIN", "Searched CURIA_BIN, ~/.local/bin/curia, /usr/local/bin/curia, PATH");
        emit(&err);
        return (err, false);
    };
    let stderr_note = match build_curia_command(&curia_bin, home, &["daemon", "start"]).output() {
        Ok(o) if o.status.success() => String::new(),
        Ok(o) => String::from_utf8_lossy(&o.stderr).trim().to_string(),
        Err(e) => e.to_string(),
    };
    let deadline = Instant::now() + STARTUP_WAIT;
    while Instant::now() < deadline {
        let info = read_daemon_info(home);
        if info.found {
            let mut ready = BootstrapState::from_info("ready", &info, &home_s, bin_s);
            ready.started_daemon = Some(true);
            emit(&ready);
            return (ready, true);
        }
        std::thread::sleep(Duration::from_millis(120));
    }
    let detail = if stderr_note.is_empty() { format!("Check {}/daemon.log", home.display()) } else { stderr_note };
    let err = starting.fail("Curia Daemon 启动超时", detail);
    emit(&err);
    (err, false)
}

pub(crate) fn fallback_sigterm_pid(info: &LocalDaemonInfo) -> Option<u32> {
    if info.found { info.pid } else { None }
}

pub fn stop_daemon(home: &Path) -> Result<(), String> {
    if let Some(bin) = find_curia_bin() {
        if let Ok(out) = build_curia_command(&bin, home, &["daemon", "stop"]).output() {
            if out.status.success() { return Ok(()); }
        }
    }
    #[cfg(unix)]
    {
        let info = read_daemon_info(home);
        if let Some(pid) = fallback_sigterm_pid(&info) {
            unsafe { libc::kill(pid as libc::pid_t, libc::SIGTERM) };
        }
    }
    Ok(())
}

pub fn restart_daemon<F: FnMut(&BootstrapState)>(home: &Path, mut emit: F) -> (BootstrapState, bool) {
    let _ = stop_daemon(home);
    std::thread::sleep(Duration::from_millis(150));
    ensure_daemon_ready(home, &mut emit)
}

pub fn is_active_sub_worker(role: &str, name: &str, status: &str, raw_state: &str) -> bool {
    if role.eq_ignore_ascii_case("secretary") || name.eq_ignore_ascii_case("secretary") { return false; }
    let s = status.trim().to_ascii_lowercase();
    let r = raw_state.trim().to_ascii_lowercase();
    const INACTIVE: &[&str] = &["shelved", "done", "exited", "closed", "archived", "idle"];
    if INACTIVE.contains(&s.as_str()) || (s.is_empty() && (r.is_empty() || INACTIVE.contains(&r.as_str()))) {
        return false;
    }
    !matches!(r.as_str(), "shelved" | "done" | "exited" | "closed" | "archived")
}

pub fn parse_active_sub_workers(val: &serde_json::Value) -> Vec<ActiveWorker> {
    let mut out = Vec::new();
    let gf = |o: &serde_json::Value, k: &str| o.get(k).and_then(|v| v.as_str()).unwrap_or("").trim().to_string();
    if let Some(arr) = val.get("sessions").and_then(|v| v.as_array()) {
        for item in arr {
            let (name, role, status, raw_state) = (gf(item, "name"), gf(item, "role"), gf(item, "status"), gf(item, "raw_state"));
            if !name.is_empty() && is_active_sub_worker(&role, &name, &status, &raw_state) {
                out.push(ActiveWorker { name, status, raw_state, engine: gf(item, "engine") });
            }
        }
        return out;
    }
    if let Some(arr) = val.get("workers").and_then(|v| v.as_array()) {
        for item in arr {
            let (name, raw_state) = (gf(item, "name"), gf(item, "state"));
            let status = if item.get("alive").and_then(|v| v.as_bool()).unwrap_or(true) { raw_state.clone() } else { "idle".into() };
            if !name.is_empty() && is_active_sub_worker("worker", &name, &status, &raw_state) {
                out.push(ActiveWorker { name, status, raw_state, engine: gf(item, "agent") });
            }
        }
    }
    out
}

pub fn parse_secretary_running(val: &serde_json::Value) -> bool {
    let gf = |o: &serde_json::Value, k: &str| o.get(k).and_then(|v| v.as_str()).unwrap_or("").trim().to_ascii_lowercase();
    if let Some(arr) = val.get("sessions").and_then(|v| v.as_array()) {
        for item in arr {
            let name = gf(item, "name");
            let role = gf(item, "role");
            if role == "secretary" || name == "secretary" {
                let status = gf(item, "status");
                return !matches!(status.as_str(), "" | "exited" | "stopped" | "closed" | "archived");
            }
        }
    }
    false
}

pub fn query_quit_daemon_status(base_url: &str, token: &str) -> Result<(Vec<ActiveWorker>, bool), String> {
    let mut req = ureq::AgentBuilder::new().timeout(STATE_QUERY_TIMEOUT).build().get(&format!("{}/api/state", base_url.trim_end_matches('/')));
    if !token.trim().is_empty() { req = req.set("Authorization", &format!("Bearer {}", token.trim())); }
    let val: serde_json::Value = req.call().map_err(|e| e.to_string())?.into_json().map_err(|e| e.to_string())?;
    Ok((parse_active_sub_workers(&val), parse_secretary_running(&val)))
}

pub fn stop_active_sub_workers(base_url: &str, token: &str, workers: &[ActiveWorker]) {
    let agent = ureq::AgentBuilder::new().timeout(CONTROL_TIMEOUT).build();
    let root = base_url.trim_end_matches('/');
    for w in workers {
        let enc: String = w.name.bytes().map(|b| {
            if b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~') { (b as char).to_string() } else { format!("%{b:02X}") }
        }).collect();
        let mut req = agent.post(&format!("{root}/api/sessions/{enc}/control")).set("Content-Type", "application/json");
        if !token.trim().is_empty() { req = req.set("Authorization", &format!("Bearer {}", token.trim())); }
        if let Err(err) = req.send_json(serde_json::json!({"action": "close", "force": true, "kill_leftovers": true})) {
            eprintln!("[curia-desktop] failed to stop active sub-worker '{}': {err}", w.name);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn filters_active_sub_workers_excluding_secretary_shelved_and_done() {
        let payload = serde_json::json!({ "sessions": [
            {"name": "secretary", "role": "secretary", "status": "running", "raw_state": "WORKING"},
            {"name": "w-active", "role": "worker", "status": "running", "raw_state": "WORKING", "engine": "claude"},
            {"name": "w-perm", "role": "worker", "status": "waiting_permission", "raw_state": "WAITING", "engine": "codex"},
            {"name": "w-shelved", "role": "worker", "status": "shelved", "raw_state": "SHELVED"},
            {"name": "w-done", "role": "worker", "status": "done", "raw_state": "DONE"},
            {"name": "w-idle", "role": "worker", "status": "idle", "raw_state": "IDLE"},
            {"name": "w-raw-done", "role": "worker", "status": "running", "raw_state": "DONE"}
        ]});
        let names: Vec<_> = parse_active_sub_workers(&payload).into_iter().map(|w| w.name).collect();
        assert_eq!(names, vec!["w-active", "w-perm"]);
    }
    #[test]
    fn build_command_scrubs_worker_env_vars() {
        assert!(SCRUBBED_ENV_VARS.contains(&"CURIA_BRIDGE_TOKEN"));
        let cmd = build_curia_command(Path::new("/usr/local/bin/curia"), Path::new("/tmp/ch"), &["daemon", "start"]);
        let envs: Vec<_> = cmd.get_envs().collect();
        for key in SCRUBBED_ENV_VARS {
            assert!(envs.iter().any(|(k, v)| k == key && v.is_none()), "missing removal of {key}");
        }
        assert!(envs.iter().any(|(k, v)| *k == "CURIA_HOME" && v.and_then(|s| s.to_str()) == Some("/tmp/ch")));
    }

    #[test]
    fn fallback_sigterm_pid_requires_live_health_probe() {
        let stale = LocalDaemonInfo {
            found: false,
            url: "http://127.0.0.1:17830".into(),
            port: 17830,
            token: String::new(),
            pid: Some(42424),
        };
        assert_eq!(fallback_sigterm_pid(&stale), None);

        let live = LocalDaemonInfo { found: true, ..stale };
        assert_eq!(fallback_sigterm_pid(&live), Some(42424));
    }

    #[test]
    fn parse_secretary_running_detects_live_vs_exited_secretary() {
        let live = serde_json::json!({ "sessions": [
            {"name": "secretary", "role": "secretary", "status": "IDLE"}
        ]});
        assert!(parse_secretary_running(&live));

        let running = serde_json::json!({ "sessions": [
            {"name": "secretary", "role": "secretary", "status": "running"}
        ]});
        assert!(parse_secretary_running(&running));

        let exited = serde_json::json!({ "sessions": [
            {"name": "secretary", "role": "secretary", "status": "EXITED"}
        ]});
        assert!(!parse_secretary_running(&exited));

        let missing = serde_json::json!({ "sessions": [] });
        assert!(!parse_secretary_running(&missing));
    }

    #[test]
    fn timeouts_match_safety_budgets() {
        assert!(STATE_QUERY_TIMEOUT >= Duration::from_secs(3) && STATE_QUERY_TIMEOUT <= Duration::from_secs(4));
        assert_eq!(CONTROL_TIMEOUT, Duration::from_secs(10));
    }
}
