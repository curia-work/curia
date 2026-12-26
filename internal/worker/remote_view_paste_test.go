package worker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/pkg/sftp"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/remote"
	"golang.org/x/crypto/ssh"
)

var workerTestPNG, _ = base64.StdEncoding.DecodeString(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8/5+hHgAHggJ/PchI7wAAAABJRU5ErkJggg==",
)

var workerTestJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}

type fakeClipboard struct {
	mu     sync.Mutex
	img    *ClipboardImage
	hasImg bool
	err    error
	calls  int
}

func (f *fakeClipboard) ReadImage(_ context.Context) (*ClipboardImage, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.img, f.hasImg, f.err
}

func (f *fakeClipboard) SetHasImg(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hasImg = v
}

func runProxyChunks(t *testing.T, proxy *RemotePasteProxy, chunks [][]byte, interDelay time.Duration) string {
	t.Helper()
	ch := make(chan []byte, len(chunks)+1)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- proxy.RunChunks(ctx, ch, &out)
	}()

	for _, c := range chunks {
		ch <- c
		if interDelay > 0 {
			time.Sleep(interDelay)
		}
	}
	close(ch)

	if err := <-done; err != nil {
		t.Fatalf("proxy.RunChunks: %v", err)
	}
	return out.String()
}

func TestRemotePasteProxyBracketedPasteImageUploadAndPassthrough(t *testing.T) {
	tmp := t.TempDir()
	imgA := filepath.Join(tmp, "My Shot.png")
	imgB := filepath.Join(tmp, "second.jpg")
	if err := os.WriteFile(imgA, workerTestPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgB, workerTestJPEG, 0o600); err != nil {
		t.Fatal(err)
	}

	remoteA := "/home/remote/.curia-remote/attachments/2026-12/111122223333-My_Shot.png"
	remoteB := "/home/remote/.curia-remote/attachments/2026-12/444455556666-second.jpg"

	var synced []string
	var notices []string
	proxy := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:                t.TempDir(),
		EscFlushDelay:       10 * time.Millisecond,
		MaxPasteBufferBytes: 1024,
		SyncFile: func(_ context.Context, localPath string, _ bool) (*remote.AttachmentSyncResult, error) {
			synced = append(synced, localPath)
			switch localPath {
			case imgA:
				return &remote.AttachmentSyncResult{LocalPath: localPath, RemotePath: remoteA}, nil
			case imgB:
				return &remote.AttachmentSyncResult{LocalPath: localPath, RemotePath: remoteB}, nil
			default:
				return nil, fmt.Errorf("unexpected file %s", localPath)
			}
		},
		OnNotice: func(msg string) { notices = append(notices, msg) },
	})

	// 1. Split bracketed paste of single-quoted image path with spaces (GNOME Terminal / Kitty style).
	got := runProxyChunks(t, proxy, [][]byte{
		[]byte("hi "),
		[]byte("\x1b[20"),
		[]byte("0~'" + imgA + "' "),
		[]byte("\x1b[201~"),
		[]byte("\x1b[A"), // arrow key immediately after
	}, 0)
	want := "hi \x1b[200~'" + remoteA + "' \x1b[201~\x1b[A"
	if got != want {
		t.Fatalf("bracketed paste mismatch:\n got: %q\nwant: %q", got, want)
	}
	if len(synced) != 1 || synced[0] != imgA {
		t.Fatalf("expected 1 sync for %s, got %+v", imgA, synced)
	}

	// 2. Multi-file drag-and-drop inside bracketed paste.
	synced = nil
	got = runProxyChunks(t, proxy, [][]byte{
		[]byte("\x1b[200~'" + imgA + "' '" + imgB + "' \x1b[201~"),
	}, 0)
	want = "\x1b[200~'" + remoteA + "' '" + remoteB + "' \x1b[201~"
	if got != want {
		t.Fatalf("multi-file drop mismatch:\n got: %q\nwant: %q", got, want)
	}

	// 3. Non-bracketed single-line complete local image path burst.
	synced = nil
	got = runProxyChunks(t, proxy, [][]byte{
		[]byte("'" + imgA + "' "),
	}, 0)
	want = "'" + remoteA + "' "
	if got != want {
		t.Fatalf("non-bracketed drop mismatch:\n got: %q\nwant: %q", got, want)
	}

	// 4. Non-image / non-existent text paste passes through verbatim with ZERO sync calls.
	synced = nil
	plainPaste := "\x1b[200~normal code /nonexistent/remote/file.png\x1b[201~"
	got = runProxyChunks(t, proxy, [][]byte{[]byte(plainPaste)}, 0)
	if got != plainPaste {
		t.Fatalf("non-image paste altered:\n got: %q\nwant: %q", got, plainPaste)
	}
	if len(synced) != 0 {
		t.Fatalf("expected 0 sync calls for non-image paste, got %+v", synced)
	}

	// 5. Large bracketed text paste exceeding MaxPasteBufferBytes streams verbatim without corruption.
	largeText := strings.Repeat("log line 0123456789\n", 120) // > 2 KiB > MaxPasteBufferBytes(1024)
	largeFrame := "\x1b[200~" + largeText + "\x1b[201~tail"
	got = runProxyChunks(t, proxy, [][]byte{
		[]byte(largeFrame[:700]),
		[]byte(largeFrame[700:1500]),
		[]byte(largeFrame[1500:]),
	}, 0)
	if got != largeFrame {
		t.Fatalf("large paste corrupted: len(got)=%d len(want)=%d", len(got), len(largeFrame))
	}

	// 6. Bare Escape key flushes cleanly after EscFlushDelay.
	got = runProxyChunks(t, proxy, [][]byte{
		[]byte{0x1b},
		[]byte("wq"),
	}, 25*time.Millisecond)
	if got != "\x1bwq" {
		t.Fatalf("bare Esc + wq mismatch: got %q, want %q", got, "\x1bwq")
	}

	if len(notices) != 0 {
		t.Fatalf("unexpected notices: %+v", notices)
	}
}

func TestRemotePasteProxyCtrlVClipboardImageVsPassthrough(t *testing.T) {
	home := t.TempDir()
	remoteUploaded := "/home/remote/.curia-remote/attachments/2026-12/deadbeef1234-clipboard.png"

	// Case 1: Clipboard has a PNG image -> saves locally under home/attachments, uploads, injects bracketed remote path + space.
	var uploadedLocalPath string
	clipWithImg := &fakeClipboard{
		hasImg: true,
		img:    &ClipboardImage{Data: workerTestPNG, MimeType: "image/png", Ext: ".png"},
	}
	proxyImg := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:          home,
		EscFlushDelay: 10 * time.Millisecond,
		Clipboard:     clipWithImg,
		SyncFile: func(_ context.Context, localPath string, _ bool) (*remote.AttachmentSyncResult, error) {
			uploadedLocalPath = localPath
			return &remote.AttachmentSyncResult{LocalPath: localPath, RemotePath: remoteUploaded}, nil
		},
	})

	got := runProxyChunks(t, proxyImg, [][]byte{
		[]byte("check "),
		{ctrlVByte},
		[]byte("please"),
	}, 0)
	want := "check \x1b[200~" + remoteUploaded + " \x1b[201~please"
	if got != want {
		t.Fatalf("Ctrl+V image inject mismatch:\n got: %q\nwant: %q", got, want)
	}
	if clipWithImg.calls != 1 {
		t.Fatalf("clipboard calls = %d, want 1", clipWithImg.calls)
	}
	if uploadedLocalPath == "" || !strings.HasPrefix(uploadedLocalPath, filepath.Join(home, "attachments")) {
		t.Fatalf("expected clipboard image saved in local attachments dir, got %q", uploadedLocalPath)
	}
	if _, err := os.Stat(uploadedLocalPath); err != nil {
		t.Fatalf("expected saved local clipboard image to exist: %v", err)
	}

	// Case 2: CSI-u Ctrl+V (\x1b[118;5u) and xterm modifyOtherKeys (\x1b[27;5;118~) also upload clipboard image.
	gotCSIU := runProxyChunks(t, proxyImg, [][]byte{
		[]byte(ctrlVCSIU),
		[]byte(ctrlVXtermMod),
	}, 0)
	wantCSIU := "\x1b[200~" + remoteUploaded + " \x1b[201~\x1b[200~" + remoteUploaded + " \x1b[201~"
	if gotCSIU != wantCSIU {
		t.Fatalf("CSI-u / xterm Ctrl+V mismatch:\n got: %q\nwant: %q", gotCSIU, wantCSIU)
	}

	// Case 3: Clipboard has NO image (plain text or empty) -> 0x16 AND CSI-u Ctrl+V pass through verbatim!
	syncCalled := false
	clipTextOnly := &fakeClipboard{hasImg: false}
	proxyPass := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:          home,
		EscFlushDelay: 10 * time.Millisecond,
		Clipboard:     clipTextOnly,
		SyncFile: func(_ context.Context, _ string, _ bool) (*remote.AttachmentSyncResult, error) {
			syncCalled = true
			return nil, nil
		},
	})
	gotPass := runProxyChunks(t, proxyPass, [][]byte{
		{ctrlVByte},
		[]byte("jjj"),
		[]byte(ctrlVCSIU),
	}, 0)
	wantPass := string([]byte{ctrlVByte}) + "jjj" + ctrlVCSIU
	if gotPass != wantPass {
		t.Fatalf("non-image Ctrl+V must pass through verbatim:\n got: %q\nwant: %q", gotPass, wantPass)
	}
	if syncCalled {
		t.Fatalf("SyncFile must not be called when clipboard has no image")
	}

	// Case 4: Upload error on Ctrl+V -> emits clear notice and does NOT inject dead local path!
	var errNotices []string
	proxyErr := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:          home,
		EscFlushDelay: 10 * time.Millisecond,
		Clipboard:     clipWithImg,
		SyncFile: func(_ context.Context, _ string, _ bool) (*remote.AttachmentSyncResult, error) {
			return nil, errors.New("sftp permission denied")
		},
		OnNotice: func(msg string) { errNotices = append(errNotices, msg) },
	})
	gotErr := runProxyChunks(t, proxyErr, [][]byte{{ctrlVByte}}, 0)
	if gotErr != "" {
		t.Fatalf("expected no broken path injected on upload failure, got %q", gotErr)
	}
	if len(errNotices) != 1 || !strings.Contains(errNotices[0], "sftp permission denied") {
		t.Fatalf("expected clear upload failure notice, got %+v", errNotices)
	}
}

func TestOSClipboardReaderWaylandX11Darwin(t *testing.T) {
	// 1. Wayland with image/png.
	wlReader := &OSClipboardReader{
		GOOS: "linux",
		Getenv: func(k string) string {
			if k == "WAYLAND_DISPLAY" {
				return "wayland-0"
			}
			return ""
		},
		LookPath: func(bin string) (string, error) {
			if bin == "wl-paste" {
				return "/usr/bin/wl-paste", nil
			}
			return "", errors.New("not found")
		},
		RunCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "--list-types") {
				return []byte("text/plain\nimage/png\n"), nil
			}
			if strings.Contains(joined, "--type image/png") {
				return workerTestPNG, nil
			}
			return nil, fmt.Errorf("unexpected args: %v", args)
		},
	}
	img, has, err := wlReader.ReadImage(context.Background())
	if err != nil || !has || img == nil || img.MimeType != "image/png" || !bytes.Equal(img.Data, workerTestPNG) {
		t.Fatalf("Wayland PNG read failed: img=%+v has=%v err=%v", img, has, err)
	}

	// 2. Wayland text-only -> returns (nil, false, nil) so 0x16 passes through!
	wlText := &OSClipboardReader{
		GOOS:     "linux",
		Getenv:   func(k string) string { return "wayland-0" },
		LookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			return []byte("text/plain;charset=utf-8\nUTF8_STRING\n"), nil
		},
	}
	img, has, err = wlText.ReadImage(context.Background())
	if err != nil || has || img != nil {
		t.Fatalf("Wayland text-only must return has=false: img=%+v has=%v err=%v", img, has, err)
	}

	// 3. X11 xclip with image/jpeg.
	x11Reader := &OSClipboardReader{
		GOOS: "linux",
		Getenv: func(k string) string {
			if k == "DISPLAY" {
				return ":0"
			}
			return ""
		},
		LookPath: func(bin string) (string, error) {
			if bin == "xclip" {
				return "/usr/bin/xclip", nil
			}
			return "", errors.New("not found")
		},
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "TARGETS") {
				return []byte("TIMESTAMP\nTARGETS\nimage/jpeg\n"), nil
			}
			if strings.Contains(joined, "image/jpeg") {
				return workerTestJPEG, nil
			}
			return nil, fmt.Errorf("unexpected args: %v", args)
		},
	}
	img, has, err = x11Reader.ReadImage(context.Background())
	if err != nil || !has || img == nil || img.MimeType != "image/jpeg" || img.Ext != ".jpg" {
		t.Fatalf("X11 JPEG read failed: img=%+v has=%v err=%v", img, has, err)
	}

	// 4. macOS pngpaste.
	macReader := &OSClipboardReader{
		GOOS: "darwin",
		LookPath: func(bin string) (string, error) {
			if bin == "pngpaste" {
				return "/opt/homebrew/bin/pngpaste", nil
			}
			return "", errors.New("not found")
		},
		RunCmd: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) == 1 && args[0] == "-" {
				return workerTestPNG, nil
			}
			return nil, errors.New("unexpected")
		},
	}
	img, has, err = macReader.ReadImage(context.Background())
	if err != nil || !has || img == nil || img.MimeType != "image/png" {
		t.Fatalf("macOS pngpaste read failed: img=%+v has=%v err=%v", img, has, err)
	}
}

// startTestSFTPSSHServer launches a minimal in-process Go SSH+SFTP server for worker.Manager E2E tests.
func startTestSFTPSSHServer(t *testing.T, remoteHome string) (addr, keyPath string) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshClientPub, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath = filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if string(pub.Marshal()) == string(sshClientPub.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					wg.Add(1)
					go func(channel ssh.Channel, creqs <-chan *ssh.Request) {
						defer wg.Done()
						defer channel.Close()
						for req := range creqs {
							if req.Type == "subsystem" && len(req.Payload) >= 4 {
								n := binary.BigEndian.Uint32(req.Payload[:4])
								if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
									_ = req.Reply(true, nil)
									sftpSrv, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(remoteHome))
									if err == nil {
										_ = sftpSrv.Serve()
										_ = sftpSrv.Close()
									}
									return
								}
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}(ch, chReqs)
				}
			}(nc)
		}
	}()

	return ln.Addr().String(), keyPath
}

func TestSendRemoteWorkerRewritesLocalImagesEndToEnd(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	remoteHome := t.TempDir()
	addr, keyPath := startTestSFTPSSHServer(t, remoteHome)
	_, port, _ := net.SplitHostPort(addr)

	home := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte(fmt.Sprintf(`
Host mock-gce
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, port, keyPath)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
		"language": "en",
		"hosts": {
			"gce": { "target": "mock-gce" }
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{
		Home:      home,
		SSHConfig: sshCfgPath,
	})
	defer mgr.Shutdown()

	if err := mgr.Registry.Update(func(reg *registry.Registry) error {
		reg.Workers["r-agy"] = registry.Worker{
			"name":       "r-agy",
			"agent":      "agy",
			"host":       "mock-gce",
			"host_alias": "gce",
			"window":     "@0",
			"status":     "PROGRESS",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	localImgDir := filepath.Join(home, "attachments", "2026-12")
	if err := os.MkdirAll(localImgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	goodPNG := filepath.Join(localImgDir, "att-123-ui_bug.png")
	badPNG := filepath.Join(localImgDir, "att-124-corrupt.png")
	if err := os.WriteFile(goodPNG, workerTestPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPNG, []byte("not a png"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Send(context.Background(), SendOptions{
		Name: "r-agy",
		Text: "Please inspect these screenshots:\n\n[Attachments]\n- " + goodPNG + "\n- " + badPNG,
	})
	if err != nil {
		t.Fatalf("mgr.Send: %v", err)
	}
	if res.Via != "queued" {
		t.Fatalf("Via = %q, want queued", res.Via)
	}
	if len(res.SyncedAttachments) != 1 {
		t.Fatalf("expected 1 synced attachment, got %+v", res.SyncedAttachments)
	}
	remotePath := res.SyncedAttachments[0]
	if !strings.HasPrefix(remotePath, filepath.Join(remoteHome, ".curia-remote", "attachments")) {
		t.Fatalf("unexpected remote path: %q", remotePath)
	}
	gotBytes, err := os.ReadFile(remotePath)
	if err != nil {
		t.Fatalf("expected uploaded remote file at %s: %v", remotePath, err)
	}
	if !bytes.Equal(gotBytes, workerTestPNG) {
		t.Fatalf("uploaded remote PNG bytes mismatch")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "magic") {
		t.Fatalf("expected clear warning for corrupt image, got %+v", res.Warnings)
	}

	// Verify queued UMB event delivered to remote agy worker has rewritten remote path!
	st, err := mgr.umb()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := st.ListEvents("worker:r-agy", nil, 0, 10)
	if err != nil || len(evs) == 0 {
		t.Fatalf("expected UMB event for worker:r-agy, got %+v (err=%v)", evs, err)
	}
	body := evs[len(evs)-1].Text
	if !strings.Contains(body, remotePath) {
		t.Fatalf("UMB event missing rewritten remote path %q:\n%s", remotePath, body)
	}
	if strings.Contains(body, goodPNG) {
		t.Fatalf("UMB event still contains local path %q:\n%s", goodPNG, body)
	}
}

func TestRemoteViewPasteProxyEndToEndWithRealSFTPAndPTY(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	remoteHome := t.TempDir()
	addr, keyPath := startTestSFTPSSHServer(t, remoteHome)
	_, port, _ := net.SplitHostPort(addr)

	home := t.TempDir()
	sshCfgPath := filepath.Join(t.TempDir(), "ssh_config")
	if err := os.WriteFile(sshCfgPath, []byte(fmt.Sprintf(`
Host mock-rv
  HostName 127.0.0.1
  Port %s
  User dev
  IdentityFile %s
  StrictHostKeyChecking no
`, port, keyPath)), 0o600); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{
		Home:      home,
		SSHConfig: sshCfgPath,
	})
	defer mgr.Shutdown()

	uploader := &remoteViewUploader{mgr: mgr}
	uploader.SetHost(RemoteHostConfig{Target: "mock-rv", TmuxSession: "curia-remote"})
	defer uploader.Close()

	ptmx, pts, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open: %v", err)
	}
	defer ptmx.Close()
	defer pts.Close()
	// Put slave side in raw mode so 0x16 and escape sequences aren't line-buffered/echoed.
	restoreSlave := makeRawTerm(int(pts.Fd()))
	defer restoreSlave()

	localDrop := filepath.Join(t.TempDir(), "dragged screen.png")
	if err := os.WriteFile(localDrop, workerTestPNG, 0o600); err != nil {
		t.Fatal(err)
	}

	clip := &fakeClipboard{
		hasImg: true,
		img:    &ClipboardImage{Data: workerTestJPEG, MimeType: "image/jpeg", Ext: ".jpg"},
	}
	proxy := NewRemotePasteProxy(RemotePasteProxyOptions{
		Home:          home,
		SyncFile:      uploader.SyncFile,
		SyncBytes:     uploader.SyncBytes,
		Clipboard:     clip,
		EscFlushDelay: 10 * time.Millisecond,
	})

	chunks := make(chan []byte, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	proxyDone := make(chan error, 1)
	go func() {
		proxyDone <- proxy.RunChunks(ctx, chunks, ptmx)
	}()

	// Collect bytes arriving at the remote PTY end.
	var recvMu sync.Mutex
	var recvBuf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := pts.Read(buf)
			if n > 0 {
				recvMu.Lock()
				recvBuf.Write(buf[:n])
				recvMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	// 1. Bracketed paste of dragged local PNG.
	chunks <- []byte("\x1b[200~'" + localDrop + "' \x1b[201~")
	// 2. Ctrl+V with JPEG image in clipboard.
	chunks <- []byte{ctrlVByte}
	// Wait briefly for both uploads to flush through PTY, then switch clipboard to text-only and send Ctrl+V.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		s := recvBuf.String()
		recvMu.Unlock()
		if strings.Count(s, "\x1b[201~") >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	clip.SetHasImg(false)
	chunks <- []byte{ctrlVByte}
	chunks <- []byte("END")
	close(chunks)

	if err := <-proxyDone; err != nil {
		t.Fatalf("proxy.RunChunks: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recvMu.Lock()
		s := recvBuf.String()
		recvMu.Unlock()
		if strings.HasSuffix(s, "END") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = ptmx.Close()
	_ = pts.Close()
	<-readDone

	got := recvBuf.String()
	remoteAttPrefix := filepath.Join(remoteHome, ".curia-remote", "attachments")
	if strings.Count(got, remoteAttPrefix) != 2 {
		t.Fatalf("expected 2 uploaded remote attachment paths in PTY output, got:\n%q", got)
	}
	if !strings.Contains(got, "-dragged_screen.png' \x1b[201~") {
		t.Fatalf("missing rewritten dragged PNG in PTY output:\n%q", got)
	}
	if !strings.Contains(got, "-clipboard.jpg \x1b[201~") {
		t.Fatalf("missing uploaded Ctrl+V JPEG in PTY output:\n%q", got)
	}
	if !strings.HasSuffix(got, string([]byte{ctrlVByte})+"END") {
		t.Fatalf("expected non-image Ctrl+V (0x16) to pass through verbatim before END, got:\n%q", got)
	}
}

func TestClipboardLimitedWriterExplicitErrorAndTinyPasteBuffer(t *testing.T) {
	// 1. limitedWriter returns explicit errClipboardTooLarge instead of io.ErrShortWrite.
	var dst bytes.Buffer
	lw := &limitedWriter{w: &dst, max: 8}
	if n, err := lw.Write([]byte("12345")); err != nil || n != 5 {
		t.Fatalf("first write failed: n=%d err=%v", n, err)
	}
	if _, err := lw.Write([]byte("6789")); !errors.Is(err, errClipboardTooLarge) || !lw.exceeded {
		t.Fatalf("expected errClipboardTooLarge on overflow, got err=%v exceeded=%v", err, lw.exceeded)
	}

	// 2. Tiny MaxPasteBufferBytes (< len(bracketedPasteEnd)-1) must not panic in processInBracketed.
	proxy := NewRemotePasteProxy(RemotePasteProxyOptions{
		MaxPasteBufferBytes: 2,
		EscFlushDelay:       10 * time.Millisecond,
	})
	input := "\x1b[200~hello world\x1b[201~after"
	got := runProxyChunks(t, proxy, [][]byte{[]byte(input)}, 0)
	if got != input {
		t.Fatalf("tiny buffer passthrough mismatch: got %q, want %q", got, input)
	}
}

func TestSyncRemoteAttachmentViaDaemonCancelAndTimeoutNoDoubleFallback(t *testing.T) {
	// Use a short temp dir so Unix socket path stays under 108 bytes.
	home, err := os.MkdirTemp("", "curia-uds-to-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })

	sockPath := config.ControlSocketPath(home)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Stall server accepts connection and holds it open without replying.
	doneSrv := make(chan struct{})
	go func() {
		defer close(doneSrv)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	mgr := NewManager(Options{Home: home})
	defer mgr.Shutdown()

	// 1. Timeout must return handled=true with timeout error (preventing double upload via direct SSH!).
	tCtx, tCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer tCancel()
	start := time.Now()
	_, handled, serr := mgr.syncRemoteAttachmentViaDaemon(tCtx, RemoteHostConfig{Target: "gce-dev"}, "/tmp/a.png", false)
	if !handled || serr == nil {
		t.Fatalf("expected handled=true with timeout error, got handled=%v err=%v", handled, serr)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("UDS timeout did not cancel promptly: took %v", time.Since(start))
	}

	// 2. Explicit cancellation (e.g. SIGTERM) must abort immediately and return handled=true.
	cCtx, cCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cCancel()
	}()
	start = time.Now()
	_, handled, serr = mgr.syncRemoteAttachmentViaDaemon(cCtx, RemoteHostConfig{Target: "gce-dev"}, "/tmp/a.png", false)
	if !handled || !errors.Is(serr, context.Canceled) {
		t.Fatalf("expected handled=true with context.Canceled, got handled=%v err=%v", handled, serr)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("UDS cancel did not abort promptly: took %v", time.Since(start))
	}
	_ = ln.Close()
	<-doneSrv
}

// Keep unused imports checked.
var (
	_ = io.EOF
	_ = config.DefaultHome
)
