package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

var testPNG1x1, _ = base64.StdEncoding.DecodeString(
	"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8/5+hHgAHggJ/PchI7wAAAABJRU5ErkJggg==",
)

var (
	testJPEGBytes = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
	testWebPBytes = []byte{'R', 'I', 'F', 'F', 0x10, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	testGIFBytes  = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
)

func dialEmbeddedSSHClient(t *testing.T, srv *embeddedSSHServer) *ssh.Client {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "")
	cfg := ParseSSHConfig(`
Host test-att
  HostName 127.0.0.1
  Port `+strings.Split(srv.Addr, ":")[1]+`
  User dev
  IdentityFile `+srv.ClientKeyPath+`
  StrictHostKeyChecking no
`, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bundle, _, err := DialSSH(ctx, "test-att", DialOptions{
		SSHConfig:       cfg,
		DisableSSHAgent: true,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey),
	})
	if err != nil {
		t.Fatalf("DialSSH: %v", err)
	}
	t.Cleanup(func() { _ = bundle.Close() })
	return bundle.Client
}

func TestSyncAttachmentFileIdempotentSHA256AndPermissions(t *testing.T) {
	remoteHome := t.TempDir()
	srv := startEmbeddedSSHServer(t, remoteHome)
	cli := dialEmbeddedSSHClient(t, srv)

	localDir := t.TempDir()
	localPNG := filepath.Join(localDir, "My Screenshot (final)!.png")
	if err := os.WriteFile(localPNG, testPNG1x1, 0o600); err != nil {
		t.Fatal(err)
	}

	fixedTime := func() time.Time { return time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC) }
	syncer := NewAttachmentSyncer(cli, AttachmentSyncOptions{Now: fixedTime})
	defer syncer.Close()

	ctx := context.Background()
	res1, err := syncer.SyncFile(ctx, localPNG, AttachmentSyncOptions{})
	if err != nil {
		t.Fatalf("first SyncFile: %v", err)
	}
	if res1.Skipped {
		t.Fatalf("expected first upload not skipped")
	}
	if res1.BytesTransferred != int64(len(testPNG1x1)) {
		t.Fatalf("BytesTransferred = %d, want %d", res1.BytesTransferred, len(testPNG1x1))
	}

	sum := sha256.Sum256(testPNG1x1)
	wantHash := hex.EncodeToString(sum[:])
	wantPath := filepath.Join(remoteHome, ".curia-remote", "attachments", "2026-12", wantHash[:12]+"-My_Screenshot_final.png")
	if res1.RemotePath != wantPath {
		t.Fatalf("RemotePath = %q, want %q", res1.RemotePath, wantPath)
	}
	if res1.SHA256 != wantHash {
		t.Fatalf("SHA256 = %q, want %q", res1.SHA256, wantHash)
	}
	if res1.MimeType != "image/png" {
		t.Fatalf("MimeType = %q, want image/png", res1.MimeType)
	}

	// Verify file contents and 0600 permissions on remote side.
	gotBytes, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read remote file: %v", err)
	}
	if !bytes.Equal(gotBytes, testPNG1x1) {
		t.Fatalf("remote bytes mismatch")
	}
	fi, err := os.Stat(wantPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("remote file mode = %o, want 0600", fi.Mode().Perm())
	}
	dirFi, err := os.Stat(filepath.Dir(wantPath))
	if err != nil {
		t.Fatal(err)
	}
	if dirFi.Mode().Perm() != 0o700 {
		t.Fatalf("remote month dir mode = %o, want 0700", dirFi.Mode().Perm())
	}

	// Second upload of identical file must deduplicate via SHA-256 without transferring bytes.
	res2, err := syncer.SyncFile(ctx, localPNG, AttachmentSyncOptions{})
	if err != nil {
		t.Fatalf("second SyncFile: %v", err)
	}
	if !res2.Skipped {
		t.Fatalf("expected second upload to be skipped (idempotent SHA-256 dedup)")
	}
	if res2.BytesTransferred != 0 {
		t.Fatalf("expected 0 BytesTransferred on dedup, got %d", res2.BytesTransferred)
	}
	if res2.RemotePath != res1.RemotePath {
		t.Fatalf("dedup path mismatch: %q vs %q", res2.RemotePath, res1.RemotePath)
	}

	// Verify JPEG, WebP, and GIF sync cleanly via SyncBytes.
	for _, tc := range []struct {
		name string
		data []byte
		mime string
	}{
		{"photo.jpg", testJPEGBytes, "image/jpeg"},
		{"anim.webp", testWebPBytes, "image/webp"},
		{"clip.gif", testGIFBytes, "image/gif"},
	} {
		r, err := syncer.SyncBytes(ctx, tc.data, tc.name, "", AttachmentSyncOptions{})
		if err != nil {
			t.Fatalf("SyncBytes(%s): %v", tc.name, err)
		}
		if r.MimeType != tc.mime {
			t.Fatalf("SyncBytes(%s) mime=%q, want %q", tc.name, r.MimeType, tc.mime)
		}
	}
}

func TestSyncAttachmentSecuritySizeLimitFIFOAndRootConfinement(t *testing.T) {
	tmp := t.TempDir()

	// 1. Oversized file (> custom maxBytes) rejected before transfer.
	bigPNG := filepath.Join(tmp, "big.png")
	payload := append(append([]byte(nil), testPNG1x1...), make([]byte, 2048)...)
	if err := os.WriteFile(bigPNG, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(bigPNG, AttachmentSyncOptions{MaxBytes: 512}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size limit error, got: %v", err)
	}

	// 2. Empty file rejected.
	emptyPNG := filepath.Join(tmp, "empty.png")
	if err := os.WriteFile(emptyPNG, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(emptyPNG, AttachmentSyncOptions{}); err == nil {
		t.Fatalf("expected empty file rejection")
	}

	// 3. Directory rejected.
	if _, _, _, _, err := ReadSafeLocalAttachment(tmp, AttachmentSyncOptions{}); err == nil {
		t.Fatalf("expected directory rejection")
	}

	// 4. Relative path rejected.
	if _, _, _, _, err := ReadSafeLocalAttachment("relative/foo.png", AttachmentSyncOptions{}); err == nil {
		t.Fatalf("expected relative path rejection")
	}

	// 5. Executable ELF disguised as .png rejected.
	elfPNG := filepath.Join(tmp, "evil.png")
	if err := os.WriteFile(elfPNG, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(elfPNG, AttachmentSyncOptions{}); err == nil || !strings.Contains(err.Error(), "executable") {
		t.Fatalf("expected executable rejection, got: %v", err)
	}

	// 6. Plain text disguised as .png (no PNG magic) rejected.
	fakePNG := filepath.Join(tmp, "fake.png")
	if err := os.WriteFile(fakePNG, []byte("not really a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(fakePNG, AttachmentSyncOptions{}); err == nil || !strings.Contains(err.Error(), "magic") {
		t.Fatalf("expected magic header rejection, got: %v", err)
	}

	// 7. FIFO named pipe MUST be rejected immediately without blocking!
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(tmp, "hang.png")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, _, _, err := ReadSafeLocalAttachment(fifoPath, AttachmentSyncOptions{})
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("expected FIFO rejection, got: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("ReadSafeLocalAttachment blocked on FIFO!")
		}
	}

	// 8. AllowedRoots confinement rejects both out-of-root paths and escaping symlinks.
	allowedDir := filepath.Join(tmp, "allowed")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(allowedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretPNG := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(secretPNG, testPNG1x1, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(secretPNG, AttachmentSyncOptions{AllowedRoots: []string{allowedDir}}); err == nil {
		t.Fatalf("expected outside-root path to be rejected")
	}
	escapeLink := filepath.Join(allowedDir, "escape.png")
	if err := os.Symlink(secretPNG, escapeLink); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(escapeLink, AttachmentSyncOptions{AllowedRoots: []string{allowedDir}}); err == nil {
		t.Fatalf("expected escaping symlink inside AllowedRoots to be rejected")
	}

	// 9. Context timeout cancels stalled SFTP upload promptly without deadlocking.
	remoteHome := t.TempDir()
	srv := startEmbeddedSSHServer(t, remoteHome)
	srv.StallSFTPAfterBytes = 128
	cli := dialEmbeddedSSHClient(t, srv)

	stallPNG := filepath.Join(tmp, "stall.png")
	bigValidPNG := append(append([]byte(nil), testPNG1x1...), bytes.Repeat([]byte("A"), 64*1024)...)
	if err := os.WriteFile(stallPNG, bigValidPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	tCtx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := SyncAttachmentFile(tCtx, cli, stallPNG, AttachmentSyncOptions{})
	if err == nil {
		t.Fatalf("expected error on stalled SFTP upload")
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("stalled SFTP upload did not cancel promptly: took %v", time.Since(start))
	}
}

func TestRewriteMessageAttachmentsAndPastedInput(t *testing.T) {
	tmp := t.TempDir()
	img1 := filepath.Join(tmp, "bug.png")
	imgSpace := filepath.Join(tmp, "My Shot.jpg")
	txtAtt := filepath.Join(tmp, "trace.log")
	badImg := filepath.Join(tmp, "corrupt.png")

	for p, b := range map[string][]byte{
		img1:     testPNG1x1,
		imgSpace: testJPEGBytes,
		txtAtt:   []byte("stack trace line 1\n"),
		badImg:   []byte("corrupt"),
	} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	remoteMap := map[string]string{
		img1:     "/home/remote/.curia-remote/attachments/2026-12/aaaa11112222-bug.png",
		imgSpace: "/home/remote/.curia-remote/attachments/2026-12/bbbb33334444-My_Shot.jpg",
		txtAtt:   "/home/remote/.curia-remote/attachments/2026-12/cccc55556666-trace.log",
	}
	calls := 0
	mockSync := func(_ context.Context, localPath string, allowNonImage bool) (*AttachmentSyncResult, error) {
		calls++
		if localPath == badImg {
			return nil, errors.New("image failed magic header verification")
		}
		rp, ok := remoteMap[localPath]
		if !ok {
			return nil, errors.New("unexpected path: " + localPath)
		}
		if localPath == txtAtt && !allowNonImage {
			return nil, errors.New("non-image disallowed")
		}
		return &AttachmentSyncResult{LocalPath: localPath, RemotePath: rp}, nil
	}

	// 1. Message with [Attachments] block + Chinese inline path + URL + relative path + nonexistent remote path.
	msg := "请帮我看下" + img1 + "，还有 https://example.com/a/b.png 和 assets/logo.png 和 /srv/remote/pic.png\n\n[Attachments]\n- `" + imgSpace + "`\n- " + txtAtt + "\n- " + badImg
	rw := RewriteMessageAttachments(context.Background(), msg, mockSync)
	if !rw.Changed {
		t.Fatalf("expected message to be rewritten")
	}
	for _, want := range []string{
		"请帮我看下" + remoteMap[img1] + "，还有 https://example.com/a/b.png",
		"assets/logo.png",
		"/srv/remote/pic.png",
		"- `" + remoteMap[imgSpace] + "`",
		"- " + remoteMap[txtAtt],
		"- " + badImg, // failed path kept intact while surfaced in Warnings
	} {
		if !strings.Contains(rw.Text, want) {
			t.Fatalf("rewritten text missing %q:\n%s", want, rw.Text)
		}
	}
	if len(rw.Warnings) != 1 || !strings.Contains(rw.Warnings[0], "magic header") {
		t.Fatalf("expected 1 clear warning for corrupt image, got: %+v", rw.Warnings)
	}

	// 2. Terminal drag-and-drop: quoted, escaped, file:// URI, and multi-file drop.
	escapedSpace := strings.ReplaceAll(imgSpace, " ", `\ `)
	uriSpace := "file://" + strings.ReplaceAll(imgSpace, " ", "%20")

	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"single-quoted with trailing space", "'" + imgSpace + "' ", "'" + remoteMap[imgSpace] + "' "},
		{"double-quoted", `"` + img1 + `"`, `"` + remoteMap[img1] + `"`},
		{"backslash-escaped", escapedSpace + " ", remoteMap[imgSpace] + " "},
		{"file URI", uriSpace, remoteMap[imgSpace]},
		{"multi-file drop", "'" + img1 + "' '" + imgSpace + "' ", "'" + remoteMap[img1] + "' '" + remoteMap[imgSpace] + "' "},
	} {
		r := RewritePastedInput(context.Background(), tc.input, mockSync)
		if !r.Changed || r.Text != tc.want {
			t.Fatalf("%s: got (changed=%v, text=%q), want %q", tc.name, r.Changed, r.Text, tc.want)
		}
	}

	// 3. Plain text paste has zero sync calls and zero modifications.
	callsBefore := calls
	plain := "func main() { fmt.Println(\"hello world\") }"
	rPlain := RewritePastedInput(context.Background(), plain, mockSync)
	if rPlain.Changed || rPlain.Text != plain || calls != callsBefore {
		t.Fatalf("plain paste should be untouched with 0 sync calls: %+v (calls delta=%d)", rPlain, calls-callsBefore)
	}

	// 4. Already-remote attachment path is never re-uploaded.
	callsBefore = calls
	alreadyRemote := "/home/remote/.curia-remote/attachments/2026-12/aaaa11112222-bug.png"
	rAlready := RewritePastedInput(context.Background(), alreadyRemote, mockSync)
	if rAlready.Changed || rAlready.Text != alreadyRemote || calls != callsBefore {
		t.Fatalf("already-remote path must not be re-uploaded: %+v", rAlready)
	}
}

func TestSaveLocalAttachmentBytes(t *testing.T) {
	home := t.TempDir()
	fixed := func() time.Time { return time.Date(2026, 12, 27, 1, 2, 3, 0, time.UTC) }

	localPath, shaHex, cleanName, mimeType, err := SaveLocalAttachmentBytes(home, testPNG1x1, "clipboard.png", "image/png", fixed)
	if err != nil {
		t.Fatalf("SaveLocalAttachmentBytes: %v", err)
	}
	if mimeType != "image/png" || cleanName != "clipboard.png" || len(shaHex) != 64 {
		t.Fatalf("unexpected metadata: mime=%q clean=%q sha=%q", mimeType, cleanName, shaHex)
	}
	if !strings.Contains(localPath, filepath.Join("attachments", "2026-12", "att-20261227-")) {
		t.Fatalf("unexpected local path: %q", localPath)
	}
	fi, err := os.Stat(localPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
	}

	// Executable payload must be rejected.
	if _, _, _, _, err := SaveLocalAttachmentBytes(home, []byte{0x7f, 'E', 'L', 'F'}, "bad.png", "image/png", fixed); err == nil {
		t.Fatalf("expected ELF rejection")
	}
}

func TestReadSafeLocalAttachmentCredentialDenylistAndSameRootSymlink(t *testing.T) {
	curiaHome := t.TempDir()
	attDir := filepath.Join(curiaHome, "attachments")
	if err := os.MkdirAll(attDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create sensitive files inside curiaHome (same AllowedRoot!) and hidden dirs.
	sensitiveFiles := []string{
		filepath.Join(curiaHome, "daemon.token"),
		filepath.Join(curiaHome, "bridge.token"),
		filepath.Join(curiaHome, "credentials.json"),
		filepath.Join(curiaHome, "secrets.json"),
		filepath.Join(curiaHome, "GEMINI.md"),
		filepath.Join(curiaHome, ".env"),
		filepath.Join(curiaHome, ".env.production"),
		filepath.Join(curiaHome, ".netrc"),
		filepath.Join(curiaHome, ".npmrc"),
		filepath.Join(curiaHome, "server.pem"),
		filepath.Join(curiaHome, "private.key"),
		filepath.Join(curiaHome, ".aws", "credentials"),
		filepath.Join(curiaHome, ".gnupg", "trust.txt"),
		filepath.Join(curiaHome, ".ssh", "config.txt"),
	}
	for _, p := range sensitiveFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("top-secret-content\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 1. Direct read rejected in BOTH AllowedRoots and non-AllowedRoots modes.
		if _, _, _, _, err := ReadSafeLocalAttachment(p, AttachmentSyncOptions{
			AllowNonImage: true,
			AllowedRoots:  []string{curiaHome},
		}); err == nil {
			t.Fatalf("expected AllowedRoots read of sensitive file %s to be rejected", p)
		}
		if _, _, _, _, err := ReadSafeLocalAttachment(p, AttachmentSyncOptions{
			AllowNonImage: true,
		}); err == nil {
			t.Fatalf("expected direct read of sensitive file %s to be rejected", p)
		}
	}

	// 2. Same-root symlink attack: `<curiaHome>/attachments/leak.txt -> ../daemon.token` (and GEMINI.md, secrets.json, .env.production, server.pem).
	sameRootLinks := []struct {
		linkName string
		target   string
	}{
		{"leak-token.txt", filepath.Join("..", "daemon.token")},
		{"leak-gemini.md", filepath.Join("..", "GEMINI.md")},
		{"leak-secrets.json", filepath.Join("..", "secrets.json")},
		{"leak-env.txt", filepath.Join("..", ".env.production")},
		{"leak-pem.txt", filepath.Join("..", "server.pem")},
		{"leak-aws.txt", filepath.Join("..", ".aws", "credentials")},
	}
	for _, tc := range sameRootLinks {
		lp := filepath.Join(attDir, tc.linkName)
		if err := os.Symlink(tc.target, lp); err != nil {
			t.Fatal(err)
		}
		// Must be rejected even when curiaHome is in AllowedRoots and AllowNonImage is true!
		if _, _, _, _, err := ReadSafeLocalAttachment(lp, AttachmentSyncOptions{
			AllowNonImage: true,
			AllowedRoots:  []string{curiaHome},
		}); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Fatalf("expected same-root symlink %s -> %s to be rejected as protected, got: %v", lp, tc.target, err)
		}
		// Must also be rejected in non-AllowedRoots mode!
		if _, _, _, _, err := ReadSafeLocalAttachment(lp, AttachmentSyncOptions{
			AllowNonImage: true,
		}); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Fatalf("expected non-root symlink %s -> %s to be rejected as protected, got: %v", lp, tc.target, err)
		}
	}

	// 3. Broken symlink must be strictly rejected (EvalSymlinks failure never falls back).
	brokenLink := filepath.Join(attDir, "broken.png")
	if err := os.Symlink(filepath.Join(curiaHome, "does-not-exist.png"), brokenLink); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(brokenLink, AttachmentSyncOptions{AllowedRoots: []string{curiaHome}}); err == nil {
		t.Fatalf("expected broken symlink in AllowedRoots to be rejected")
	}
	if _, _, _, _, err := ReadSafeLocalAttachment(brokenLink, AttachmentSyncOptions{}); err == nil {
		t.Fatalf("expected broken symlink outside AllowedRoots to be rejected")
	}

	// 4. Legitimate regular file inside AllowedRoots still works!
	goodTxt := filepath.Join(attDir, "notes.txt")
	if err := os.WriteFile(goodTxt, []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, data, mime, _, err := ReadSafeLocalAttachment(goodTxt, AttachmentSyncOptions{
		AllowNonImage: true,
		AllowedRoots:  []string{curiaHome},
	}); err != nil || mime != "text/plain" || string(data) != "hello world\n" {
		t.Fatalf("legitimate attachment rejected: err=%v mime=%q data=%q", err, mime, string(data))
	}
}
