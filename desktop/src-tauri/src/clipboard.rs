use tauri::AppHandle;
use tauri_plugin_clipboard_manager::ClipboardExt;

#[cfg(target_os = "linux")]
use std::borrow::Cow;
#[cfg(target_os = "linux")]
use std::io::{ErrorKind, Write};
#[cfg(target_os = "linux")]
use std::os::unix::io::AsRawFd;
#[cfg(target_os = "linux")]
use std::process::{ChildStdin, Command, Stdio};
#[cfg(target_os = "linux")]
use std::time::{Duration, Instant};

#[cfg(target_os = "linux")]
const GTK_CLIPBOARD_TIMEOUT: Duration = Duration::from_secs(2);
#[cfg(target_os = "linux")]
const CLI_CLIPBOARD_TIMEOUT: Duration = Duration::from_millis(1500);

#[cfg(target_os = "linux")]
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum LinuxDisplaySession {
    Wayland,
    X11,
    Headless,
}

#[cfg(target_os = "linux")]
pub(crate) fn detect_linux_display_session_from_env(
    wayland_display: Option<&str>,
    display: Option<&str>,
) -> LinuxDisplaySession {
    if wayland_display.is_some_and(|v| !v.trim().is_empty()) {
        LinuxDisplaySession::Wayland
    } else if display.is_some_and(|v| !v.trim().is_empty()) {
        LinuxDisplaySession::X11
    } else {
        LinuxDisplaySession::Headless
    }
}

#[cfg(target_os = "linux")]
pub(crate) fn detect_linux_display_session() -> LinuxDisplaySession {
    let wayland = std::env::var("WAYLAND_DISPLAY").ok();
    let display = std::env::var("DISPLAY").ok();
    detect_linux_display_session_from_env(wayland.as_deref(), display.as_deref())
}

#[cfg(target_os = "linux")]
pub(crate) fn sanitize_gtk_text(text: &str) -> Cow<'_, str> {
    if text.contains('\0') {
        Cow::Owned(text.replace('\0', ""))
    } else {
        Cow::Borrowed(text)
    }
}

#[cfg(target_os = "linux")]
pub(crate) fn linux_cli_candidates(
    session: LinuxDisplaySession,
    is_empty: bool,
) -> &'static [(&'static str, &'static [&'static str])] {
    match session {
        LinuxDisplaySession::Wayland => {
            if is_empty {
                &[("wl-copy", &["--clear"])]
            } else {
                &[("wl-copy", &[])]
            }
        }
        LinuxDisplaySession::X11 => &[
            ("xclip", &["-selection", "clipboard"]),
            ("xsel", &["--clipboard", "--input"]),
        ],
        LinuxDisplaySession::Headless => &[],
    }
}

#[cfg(target_os = "linux")]
enum StdinWriteOutcome {
    Complete,
    TimedOut { written: usize },
    IoError { err: std::io::Error, written: usize },
}

/// Writes `bytes` to `stdin` in non-blocking chunks using `poll(POLLOUT)` bounded by `deadline`.
///
/// Prevents large clipboard payloads (>64 KiB Linux pipe capacity) from blocking `write(2)`
/// indefinitely when the child process hangs without draining stdin.
#[cfg(target_os = "linux")]
fn write_stdin_with_deadline(
    stdin: &mut ChildStdin,
    bytes: &[u8],
    deadline: Instant,
) -> StdinWriteOutcome {
    if bytes.is_empty() {
        return StdinWriteOutcome::Complete;
    }

    let fd = stdin.as_raw_fd();
    // SAFETY: `fd` is a valid open pipe file descriptor owned by `stdin` for the
    // duration of this function; `F_GETFL`/`F_SETFL` only mutates the parent's
    // write-end file status flags.
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
    if flags == -1 {
        return StdinWriteOutcome::IoError {
            err: std::io::Error::last_os_error(),
            written: 0,
        };
    }
    if unsafe { libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) } == -1 {
        return StdinWriteOutcome::IoError {
            err: std::io::Error::last_os_error(),
            written: 0,
        };
    }

    let mut written = 0usize;
    while written < bytes.len() {
        let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
            return StdinWriteOutcome::TimedOut { written };
        };
        if remaining.is_zero() {
            return StdinWriteOutcome::TimedOut { written };
        }

        let timeout_ms = remaining
            .as_nanos()
            .div_ceil(1_000_000)
            .min(i32::MAX as u128) as libc::c_int;
        let mut pfd = libc::pollfd {
            fd,
            events: libc::POLLOUT,
            revents: 0,
        };

        // SAFETY: `pfd` points to a valid single `libc::pollfd` element.
        let rc = unsafe { libc::poll(&mut pfd, 1, timeout_ms) };
        if rc == 0 {
            return StdinWriteOutcome::TimedOut { written };
        }
        if rc < 0 {
            let err = std::io::Error::last_os_error();
            if err.kind() == ErrorKind::Interrupted {
                continue;
            }
            return StdinWriteOutcome::IoError { err, written };
        }
        if (pfd.revents & libc::POLLNVAL) != 0 {
            return StdinWriteOutcome::IoError {
                err: std::io::Error::from_raw_os_error(libc::EBADF),
                written,
            };
        }

        match stdin.write(&bytes[written..]) {
            Ok(0) => {
                return StdinWriteOutcome::IoError {
                    err: std::io::Error::new(
                        ErrorKind::WriteZero,
                        "stdin pipe accepted zero bytes",
                    ),
                    written,
                };
            }
            Ok(n) => {
                written += n;
            }
            Err(err)
                if err.kind() == ErrorKind::Interrupted
                    || err.kind() == ErrorKind::WouldBlock =>
            {
                continue;
            }
            Err(err) => {
                return StdinWriteOutcome::IoError { err, written };
            }
        }
    }

    StdinWriteOutcome::Complete
}

/// Writes clipboard text via an external Linux clipboard utility over stdin.
///
/// Key invariants:
/// - Clipboard text is always sent via stdin, never CLI arguments (no ARG_MAX limits,
///   no leading-`-` option injection, no secret leak via `/proc/<pid>/cmdline`).
/// - `stdout` and `stderr` are redirected to `Stdio::null()` so forked background
///   selection-holder daemons (both `wl-copy` and `xclip` fork a child to serve paste
///   requests) never hold open pipe FDs that would deadlock waiting on the parent.
/// - A single shared `deadline` bounds BOTH non-blocking stdin writes and child exit
///   polling; on timeout the child is ALWAYS killed and reaped so no blocked writers,
///   leaked threads, or zombie processes are ever left behind.
#[cfg(target_os = "linux")]
pub(crate) fn write_via_command_with_timeout(
    program: &str,
    args: &[&str],
    text: &str,
    timeout: Duration,
) -> Result<(), String> {
    let mut child = Command::new(program)
        .args(args)
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .map_err(|e| format!("failed to spawn {program}: {e}"))?;

    let deadline = Instant::now() + timeout;
    let bytes = text.as_bytes();
    let mut write_err: Option<String> = None;

    if let Some(mut stdin) = child.stdin.take() {
        if !bytes.is_empty() {
            match write_stdin_with_deadline(&mut stdin, bytes, deadline) {
                StdinWriteOutcome::Complete => {}
                StdinWriteOutcome::TimedOut { written } => {
                    drop(stdin);
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err(format!(
                        "{program} timed out after {}ms while writing stdin ({written}/{} bytes)",
                        timeout.as_millis(),
                        bytes.len()
                    ));
                }
                StdinWriteOutcome::IoError { err, written } => {
                    if err.kind() == ErrorKind::BrokenPipe {
                        write_err = Some(format!(
                            "truncated stdin write to {program}: wrote {written}/{} bytes before pipe closed ({err})",
                            bytes.len()
                        ));
                    } else {
                        write_err = Some(format!(
                            "failed writing stdin to {program} after {written}/{} bytes: {err}",
                            bytes.len()
                        ));
                    }
                }
            }
        }
        // Explicitly drop stdin here to send EOF before polling child exit.
        drop(stdin);
    }

    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                if status.success() {
                    return match write_err {
                        Some(err) => Err(err),
                        None => Ok(()),
                    };
                }
                let base = format!("{program} exited with status {status}");
                return Err(match write_err {
                    Some(err) => format!("{base} ({err})"),
                    None => base,
                });
            }
            Ok(None) => {
                let remaining = deadline.saturating_duration_since(Instant::now());
                if remaining.is_zero() {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err(format!(
                        "{program} timed out after {}ms",
                        timeout.as_millis()
                    ));
                }
                std::thread::sleep(remaining.min(Duration::from_millis(10)));
            }
            Err(e) => {
                let _ = child.kill();
                let _ = child.wait();
                return Err(format!("failed waiting on {program}: {e}"));
            }
        }
    }
}

/// Writes text to the native GTK3 clipboard on the Tauri main thread.
///
/// Must be called from a non-main worker thread (e.g. inside `spawn_blocking`)
/// so waiting on the channel cannot deadlock the GTK event loop.
///
/// On GNOME Wayland (Mutter), `tauri-plugin-clipboard-manager` (`arboard`) fails
/// `zwlr_data_control_manager_v1` (unsupported by Mutter) and silently falls back to
/// an unfocused XWayland window whose selection Mutter refuses to bridge to Wayland.
/// Writing through our own GTK3 display/clipboard uses the running Tauri window's
/// native Wayland `wl_data_device` seat and stays alive for the app's lifetime,
/// working seamlessly on both Wayland and X11 with zero external tools.
#[cfg(target_os = "linux")]
fn write_via_gtk_clipboard(app: &AppHandle, text: &str) -> Result<(), String> {
    let text_owned = sanitize_gtk_text(text).into_owned();
    let (tx, rx) = std::sync::mpsc::sync_channel::<Result<(), String>>(1);

    app.run_on_main_thread(move || {
        let res = (|| {
            if !gtk::is_initialized_main_thread() {
                return Err("GTK is not initialized on main thread".to_string());
            }
            let display = gtk::gdk::Display::default()
                .ok_or_else(|| "no default GDK display".to_string())?;
            let clipboard = gtk::Clipboard::for_display(&display, &gtk::gdk::SELECTION_CLIPBOARD);
            clipboard.set_text(&text_owned);
            clipboard.store();
            display.flush();
            Ok(())
        })();
        let _ = tx.send(res);
    })
    .map_err(|e| format!("failed to schedule GTK clipboard write on main thread: {e}"))?;

    rx.recv_timeout(GTK_CLIPBOARD_TIMEOUT)
        .map_err(|e| format!("GTK clipboard write timed out or cancelled: {e}"))?
}

#[cfg(target_os = "linux")]
pub(crate) fn write_linux_clipboard_with_backends<FGtk, FCli, FArboard>(
    session: LinuxDisplaySession,
    text: &str,
    gtk_writer: FGtk,
    mut cli_writer: FCli,
    arboard_writer: FArboard,
) -> Result<(), String>
where
    FGtk: FnOnce(&str) -> Result<(), String>,
    FCli: FnMut(&str, &[&str], &str) -> Result<(), String>,
    FArboard: FnOnce(&str) -> Result<(), String>,
{
    let mut errors: Vec<String> = Vec::new();

    match gtk_writer(text) {
        Ok(()) => return Ok(()),
        Err(err) => errors.push(format!("gtk: {err}")),
    }

    for &(program, args) in linux_cli_candidates(session, text.is_empty()) {
        match cli_writer(program, args, text) {
            Ok(()) => return Ok(()),
            Err(err) => errors.push(format!("{program}: {err}")),
        }
    }

    // On X11, tauri-plugin-clipboard-manager (arboard) owns a persistent X11 selection
    // inside the plugin state and serves paste requests reliably.
    // On Wayland (especially GNOME Mutter without zwlr_data_control_manager_v1),
    // arboard silently falls back to an unfocused XWayland window and returns Ok(())
    // without updating the Wayland clipboard, so we MUST NOT treat arboard as a valid
    // fallback on Wayland.
    if session == LinuxDisplaySession::X11 {
        match arboard_writer(text) {
            Ok(()) => return Ok(()),
            Err(err) => errors.push(format!("arboard: {err}")),
        }
    }

    Err(format!(
        "failed to write Linux clipboard ({session:?}): {}",
        errors.join("; ")
    ))
}

pub async fn write_clipboard_text(app: AppHandle, text: String) -> Result<bool, String> {
    #[cfg(target_os = "linux")]
    {
        tauri::async_runtime::spawn_blocking(move || {
            let session = detect_linux_display_session();
            write_linux_clipboard_with_backends(
                session,
                &text,
                |t| write_via_gtk_clipboard(&app, t),
                |prog, args, t| write_via_command_with_timeout(prog, args, t, CLI_CLIPBOARD_TIMEOUT),
                |t| app.clipboard().write_text(t.to_owned()).map_err(|e| e.to_string()),
            )
            .map(|_| true)
        })
        .await
        .map_err(|e| e.to_string())?
    }

    #[cfg(not(target_os = "linux"))]
    {
        tauri::async_runtime::spawn_blocking(move || {
            app.clipboard()
                .write_text(text)
                .map(|_| true)
                .map_err(|e| e.to_string())
        })
        .await
        .map_err(|e| e.to_string())?
    }
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    use super::*;
    use std::fs;

    #[test]
    fn detect_linux_display_session_prefers_wayland_over_xwayland_display() {
        assert_eq!(
            detect_linux_display_session_from_env(Some("wayland-0"), Some(":0")),
            LinuxDisplaySession::Wayland
        );
        assert_eq!(
            detect_linux_display_session_from_env(Some("wayland-1"), None),
            LinuxDisplaySession::Wayland
        );
        assert_eq!(
            detect_linux_display_session_from_env(Some("   "), Some(":0")),
            LinuxDisplaySession::X11
        );
        assert_eq!(
            detect_linux_display_session_from_env(None, Some(":1")),
            LinuxDisplaySession::X11
        );
        assert_eq!(
            detect_linux_display_session_from_env(None, None),
            LinuxDisplaySession::Headless
        );
        assert_eq!(
            detect_linux_display_session_from_env(Some(""), Some("  ")),
            LinuxDisplaySession::Headless
        );
    }

    #[test]
    fn sanitize_gtk_text_borrows_clean_text_and_strips_interior_nul_bytes() {
        let clean = sanitize_gtk_text("hello 世界\nline2");
        assert!(matches!(clean, Cow::Borrowed(_)));
        assert_eq!(clean.as_ref(), "hello 世界\nline2");

        let with_nul = sanitize_gtk_text("abc\0def\0");
        assert!(matches!(with_nul, Cow::Owned(_)));
        assert_eq!(with_nul.as_ref(), "abcdef");
    }

    #[test]
    fn gtk_primary_success_short_circuits_cli_and_arboard() {
        let mut cli_called = false;
        let mut arboard_called = false;

        let res = write_linux_clipboard_with_backends(
            LinuxDisplaySession::Wayland,
            "quoted text",
            |t| {
                assert_eq!(t, "quoted text");
                Ok(())
            },
            |_, _, _| {
                cli_called = true;
                Ok(())
            },
            |_| {
                arboard_called = true;
                Ok(())
            },
        );

        assert!(res.is_ok());
        assert!(!cli_called);
        assert!(!arboard_called);
    }

    #[test]
    fn wayland_falls_back_to_wl_copy_and_never_uses_false_positive_arboard() {
        let mut calls: Vec<(String, Vec<String>, String)> = Vec::new();
        let mut arboard_called = false;

        // 1. GTK fails, wl-copy succeeds -> Ok(())
        let ok_res = write_linux_clipboard_with_backends(
            LinuxDisplaySession::Wayland,
            "-n hello\n世界",
            |_| Err("no display".into()),
            |prog, args, text| {
                calls.push((
                    prog.to_string(),
                    args.iter().map(|s| s.to_string()).collect(),
                    text.to_string(),
                ));
                Ok(())
            },
            |_| {
                arboard_called = true;
                Ok(())
            },
        );
        assert!(ok_res.is_ok());
        assert_eq!(
            calls,
            vec![("wl-copy".to_string(), vec![], "-n hello\n世界".to_string())]
        );
        assert!(!arboard_called);

        // 2. Empty text on Wayland invokes wl-copy --clear
        calls.clear();
        let clear_res = write_linux_clipboard_with_backends(
            LinuxDisplaySession::Wayland,
            "",
            |_| Err("no display".into()),
            |prog, args, text| {
                calls.push((
                    prog.to_string(),
                    args.iter().map(|s| s.to_string()).collect(),
                    text.to_string(),
                ));
                Ok(())
            },
            |_| {
                arboard_called = true;
                Ok(())
            },
        );
        assert!(clear_res.is_ok());
        assert_eq!(
            calls,
            vec![("wl-copy".to_string(), vec!["--clear".to_string()], String::new())]
        );
        assert!(!arboard_called);

        // 3. Both GTK and wl-copy fail on Wayland -> MUST return Err and NEVER call arboard
        calls.clear();
        let fail_res = write_linux_clipboard_with_backends(
            LinuxDisplaySession::Wayland,
            "must not lie",
            |_| Err("gtk unavailable".into()),
            |prog, args, text| {
                calls.push((
                    prog.to_string(),
                    args.iter().map(|s| s.to_string()).collect(),
                    text.to_string(),
                ));
                Err("wl-copy not found".into())
            },
            |_| {
                arboard_called = true;
                Ok(())
            },
        );
        assert!(fail_res.is_err());
        assert!(!arboard_called);
        let msg = fail_res.unwrap_err();
        assert!(msg.contains("gtk unavailable") && msg.contains("wl-copy not found"));
    }

    #[test]
    fn x11_falls_back_through_xclip_xsel_and_arboard() {
        let mut tried: Vec<String> = Vec::new();
        let mut arboard_called = false;

        let ok_res = write_linux_clipboard_with_backends(
            LinuxDisplaySession::X11,
            "x11 text",
            |_| Err("gtk unavailable".into()),
            |prog, _, _| {
                tried.push(prog.to_string());
                Err(format!("{prog} missing"))
            },
            |t| {
                assert_eq!(t, "x11 text");
                arboard_called = true;
                Ok(())
            },
        );
        assert!(ok_res.is_ok());
        assert_eq!(tried, vec!["xclip", "xsel"]);
        assert!(arboard_called);

        // Headless returns Err when GTK fails without invoking CLI or arboard
        let mut headless_cli = false;
        let mut headless_arboard = false;
        let headless_err = write_linux_clipboard_with_backends(
            LinuxDisplaySession::Headless,
            "headless",
            |_| Err("no display".into()),
            |_, _, _| {
                headless_cli = true;
                Ok(())
            },
            |_| {
                headless_arboard = true;
                Ok(())
            },
        );
        assert!(headless_err.is_err());
        assert!(!headless_cli);
        assert!(!headless_arboard);
    }

    #[test]
    fn write_via_command_pipes_stdin_handles_forking_daemons_and_enforces_timeout() {
        let tmp_dir = std::env::temp_dir().join(format!(
            "curia-clip-test-{}-{}",
            std::process::id(),
            crate::daemon::now_millis()
        ));
        fs::create_dir_all(&tmp_dir).unwrap();
        let out_file = tmp_dir.join("captured.txt");
        let payload = "-n --flag \"quotes\"\n第二行 中文 🚀\n";

        // 1. Stdin piping preserves arbitrary multiline/flag-like UTF-8 text verbatim
        let script = format!("cat > '{}'", out_file.display());
        let res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", &script],
            payload,
            Duration::from_secs(2),
        );
        assert!(res.is_ok(), "unexpected error: {res:?}");
        let captured = fs::read_to_string(&out_file).unwrap();
        assert_eq!(captured, payload);

        // 2. Simulated daemonizing clipboard tool (like wl-copy / xclip):
        // parent reads stdin, spawns a background sleeper, and exits 0 immediately.
        // Because stdout/stderr are Stdio::null(), we MUST return quickly without hanging!
        let daemon_out = tmp_dir.join("daemon.txt");
        let daemon_script = format!(
            "cat > '{}'; (sleep 0.4 >/dev/null 2>&1 &) ; exit 0",
            daemon_out.display()
        );
        let start = Instant::now();
        let daemon_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", &daemon_script],
            "daemon payload",
            Duration::from_secs(2),
        );
        assert!(daemon_res.is_ok(), "daemonizing command failed: {daemon_res:?}");
        assert!(
            start.elapsed() < Duration::from_millis(350),
            "must not block waiting for forked background daemon (elapsed: {:?})",
            start.elapsed()
        );
        assert_eq!(fs::read_to_string(&daemon_out).unwrap(), "daemon payload");

        // 3. Non-zero exit status returns Err
        let fail_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", "exit 7"],
            "ignored",
            Duration::from_secs(1),
        );
        assert!(fail_res.is_err());

        // 4. Hung process is killed and reaped on timeout
        let hang_start = Instant::now();
        let hang_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", "sleep 10"],
            "ignored",
            Duration::from_millis(120),
        );
        assert!(hang_res.is_err());
        assert!(hang_res.unwrap_err().contains("timed out"));
        assert!(hang_start.elapsed() < Duration::from_secs(2));

        // 5. Missing binary returns Err
        let missing_res = write_via_command_with_timeout(
            "/nonexistent-curia-clipboard-binary",
            &[],
            "text",
            Duration::from_millis(200),
        );
        assert!(missing_res.is_err());

        let _ = fs::remove_dir_all(&tmp_dir);
    }

    #[test]
    fn write_via_command_large_payload_enforces_timeout_and_reaps_hung_child() {
        let tmp_dir = std::env::temp_dir().join(format!(
            "curia-clip-large-timeout-{}-{}",
            std::process::id(),
            crate::daemon::now_millis()
        ));
        fs::create_dir_all(&tmp_dir).unwrap();
        let pid_file = tmp_dir.join("child.pid");
        let large_out = tmp_dir.join("large.txt");

        // >128 KiB payload exceeds the default 64 KiB Linux pipe capacity
        let large_payload = "A".repeat(256 * 1024);

        // 1. Large payload succeeds intact when the consumer drains stdin
        let capture_script = format!("cat > '{}'", large_out.display());
        let ok_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", &capture_script],
            &large_payload,
            Duration::from_secs(2),
        );
        assert!(ok_res.is_ok(), "large payload write failed: {ok_res:?}");
        assert_eq!(fs::read_to_string(&large_out).unwrap(), large_payload);

        // 2. Large payload to a hung child (`sleep 10`) MUST time out within deadline
        //    and kill + reap the child rather than blocking indefinitely in write(2).
        let hang_script = format!("echo $$ > '{}'; exec sleep 10", pid_file.display());
        let start = Instant::now();
        let hang_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", &hang_script],
            &large_payload,
            Duration::from_millis(120),
        );
        let elapsed = start.elapsed();

        assert!(hang_res.is_err(), "expected timeout error for hung child");
        let err = hang_res.unwrap_err();
        assert!(
            err.contains("timed out"),
            "expected 'timed out' error message, got: {err}"
        );
        assert!(
            elapsed < Duration::from_secs(1),
            "large stdin write exceeded timeout bound (elapsed: {elapsed:?})"
        );

        // Verify the hung child was killed AND reaped (kill(pid, 0) returns ESRCH, not 0/zombie)
        let pid: libc::pid_t = fs::read_to_string(&pid_file)
            .expect("child should have recorded its pid before exec sleep 10")
            .trim()
            .parse()
            .expect("pid file should contain a valid integer pid");
        let rc = unsafe { libc::kill(pid, 0) };
        assert_eq!(
            rc, -1,
            "hung child pid {pid} should be killed and reaped after timeout"
        );
        assert_eq!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::ESRCH),
            "expected ESRCH for reaped child pid {pid}"
        );

        let _ = fs::remove_dir_all(&tmp_dir);
    }

    #[test]
    fn write_via_command_surfaces_broken_pipe_even_on_exit_zero() {
        // >64 KiB payload ensures write(2) cannot finish into the pipe buffer before
        // the child closes stdin, deterministically triggering EPIPE (BrokenPipe).
        let large_payload = "B".repeat(256 * 1024);

        // 1. Child closes stdin without reading and exits 0 -> MUST return Err (no silent truncation)
        let trunc_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", "exec <&-; exit 0"],
            &large_payload,
            Duration::from_secs(2),
        );
        assert!(
            trunc_res.is_err(),
            "BrokenPipe with exit 0 must not silently succeed"
        );
        let trunc_err = trunc_res.unwrap_err();
        assert!(
            trunc_err.contains("truncated stdin write"),
            "expected truncated write error, got: {trunc_err}"
        );

        // 2. Child closes stdin and exits non-zero -> prioritizes non-zero exit status while preserving write error
        let fail_res = write_via_command_with_timeout(
            "/bin/sh",
            &["-c", "exec <&-; exit 7"],
            &large_payload,
            Duration::from_secs(2),
        );
        assert!(fail_res.is_err());
        let fail_err = fail_res.unwrap_err();
        assert!(
            fail_err.starts_with("/bin/sh exited with status"),
            "expected non-zero exit status as primary error, got: {fail_err}"
        );
        assert!(
            fail_err.contains("truncated stdin write"),
            "expected broken pipe write context alongside exit status, got: {fail_err}"
        );
    }
}
