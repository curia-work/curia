package remote

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SupportedTargets defines the supported OS/ARCH matrix for zero-Python remote deployment.
var SupportedTargets = map[string]bool{
	"linux/amd64":  true,
	"linux/arm64":  true,
	"darwin/arm64": true,
	"darwin/amd64": true,
}

// BinaryProvider locates the local static `curia` binary for a given (os, arch).
type BinaryProvider interface {
	BinaryPath(goos, goarch string) (string, error)
}

// BinaryProviderFunc adapts a function to BinaryProvider.
type BinaryProviderFunc func(goos, goarch string) (string, error)

func (f BinaryProviderFunc) BinaryPath(goos, goarch string) (string, error) {
	return f(goos, goarch)
}

// DefaultBinaryProvider looks up static binaries in explicit overrides, dist-go/, ~/.curia/bin/,
// and finally the running executable if (goos, goarch) matches runtime.GOOS/runtime.GOARCH.
type DefaultBinaryProvider struct {
	SearchDirs []string
	Overrides  map[string]string // "linux/amd64" -> "/abs/path"
}

func (p DefaultBinaryProvider) BinaryPath(goos, goarch string) (string, error) {
	key := goos + "/" + goarch
	if !SupportedTargets[key] {
		return "", fmt.Errorf("unsupported remote target %s", key)
	}
	if p.Overrides != nil {
		if pathStr := p.Overrides[key]; pathStr != "" {
			if st, err := os.Stat(pathStr); err == nil && !st.IsDir() {
				return pathStr, nil
			}
		}
	}
	fileName := fmt.Sprintf("curia-%s-%s", goos, goarch)
	dirs := append([]string(nil), p.SearchDirs...)
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	if cwd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(cwd, "dist-go"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".curia", "bin"))
	}
	for _, d := range dirs {
		cand := filepath.Join(d, fileName)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand, nil
		}
	}
	if goos == runtime.GOOS && goarch == runtime.GOARCH {
		if exe, err := os.Executable(); err == nil {
			if resolved, err2 := filepath.EvalSymlinks(exe); err2 == nil {
				return resolved, nil
			}
			return exe, nil
		}
	}
	return "", fmt.Errorf("no static curia binary found for %s (build with `make build-go-all`)", key)
}

// DeployOptions configures SFTP atomic single-binary deployment.
type DeployOptions struct {
	RemoteDir string // default: ".curia-remote" (relative to SFTP cwd / $HOME)
	Version   string
	GitSHA    string
	Provider  BinaryProvider
}

// DeployResult summarizes the outcome of EnsureRemoteBinary.
type DeployResult struct {
	RemoteOS         string
	RemoteArch       string
	RemoteBinaryPath string
	SHA256           string
	Skipped          bool
	BytesTransferred int64
}

// MapUnameToGoPlatform converts `uname -s` and `uname -m` to (GOOS, GOARCH).
func MapUnameToGoPlatform(sysName, machine string) (string, string, error) {
	var goos string
	switch strings.ToLower(strings.TrimSpace(sysName)) {
	case "linux":
		goos = "linux"
	case "darwin":
		goos = "darwin"
	default:
		return "", "", fmt.Errorf("unsupported remote OS %q", sysName)
	}
	var goarch string
	switch strings.ToLower(strings.TrimSpace(machine)) {
	case "x86_64", "amd64":
		goarch = "amd64"
	case "aarch64", "arm64":
		goarch = "arm64"
	default:
		return "", "", fmt.Errorf("unsupported remote architecture %q", machine)
	}
	return goos, goarch, nil
}

// FileSHA256 computes the hex-encoded SHA-256 digest and byte size of path.
func FileSHA256(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ProbeRemotePlatform runs `uname -sm` over a lightweight SSH exec channel.
func ProbeRemotePlatform(ctx context.Context, client *ssh.Client) (string, string, error) {
	out, err := runSSHExec(ctx, client, "uname -s -m")
	if err != nil {
		return "", "", fmt.Errorf("probe remote platform (uname -s -m): %w", err)
	}
	fields := strings.Fields(out)
	if len(fields) < 2 {
		return "", "", fmt.Errorf("unexpected uname -s -m output: %q", strings.TrimSpace(out))
	}
	return MapUnameToGoPlatform(fields[0], fields[1])
}

// EnsureRemoteBinary ensures `~/.curia-remote/bin/curia` on the remote host matches the local
// static binary for the remote host's OS/ARCH via SHA-256 comparison and atomic SFTP upload.
// Zero Python is required on the remote host.
func EnsureRemoteBinary(ctx context.Context, client *ssh.Client, opts DeployOptions) (*DeployResult, error) {
	goos, goarch, err := ProbeRemotePlatform(ctx, client)
	if err != nil {
		return nil, err
	}

	provider := opts.Provider
	if provider == nil {
		provider = DefaultBinaryProvider{}
	}
	localPath, err := provider.BinaryPath(goos, goarch)
	if err != nil {
		return nil, err
	}
	expectedHash, localSize, err := FileSHA256(localPath)
	if err != nil {
		return nil, fmt.Errorf("hash local binary %s: %w", localPath, err)
	}

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return nil, fmt.Errorf("open SFTP subsystem: %w", err)
	}
	defer sftpClient.Close()

	remoteDir := opts.RemoteDir
	if remoteDir == "" {
		wd, err := sftpClient.Getwd()
		if err != nil {
			wd = "."
		}
		remoteDir = path.Join(wd, DefaultRemoteDirName)
	}
	binDir := path.Join(remoteDir, "bin")
	binPath := path.Join(binDir, "curia")
	metaPath := path.Join(binDir, "curia.meta.json")

	// Fast-path check: inspect curia.meta.json and verify binary exists & is executable.
	if remoteMatches(sftpClient, binPath, metaPath, expectedHash, localSize) {
		return &DeployResult{
			RemoteOS:         goos,
			RemoteArch:       goarch,
			RemoteBinaryPath: binPath,
			SHA256:           expectedHash,
			Skipped:          true,
			BytesTransferred: 0,
		}, nil
	}

	// Ensure ~/.curia-remote (0700) and ~/.curia-remote/bin (0700).
	if err := ensureRemoteDir(sftpClient, remoteDir, 0o700); err != nil {
		return nil, err
	}
	if err := ensureRemoteDir(sftpClient, binDir, 0o700); err != nil {
		return nil, err
	}

	// Stream binary to temporary file: ~/.curia-remote/bin/.curia.<pid>.<rand>.tmp
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmpBin := path.Join(binDir, fmt.Sprintf(".curia.%d.%s.tmp", os.Getpid(), hex.EncodeToString(rb[:])))

	localFile, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer localFile.Close()

	remoteFile, err := sftpClient.OpenFile(tmpBin, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, fmt.Errorf("create remote temp binary %s: %w", tmpBin, err)
	}

	written, copyErr := copyWithContext(ctx, remoteFile, localFile, func() { _ = remoteFile.Close() })
	closeErr := remoteFile.Close()
	if copyErr != nil || closeErr != nil {
		_ = sftpClient.Remove(tmpBin)
		if copyErr != nil {
			return nil, fmt.Errorf("upload binary via SFTP: %w", copyErr)
		}
		return nil, fmt.Errorf("close remote temp binary: %w", closeErr)
	}
	if written != localSize {
		_ = sftpClient.Remove(tmpBin)
		return nil, fmt.Errorf("SFTP upload size mismatch: wrote %d, expected %d", written, localSize)
	}

	if err := sftpClient.Chmod(tmpBin, 0o755); err != nil {
		_ = sftpClient.Remove(tmpBin)
		return nil, fmt.Errorf("chmod 0755 remote temp binary: %w", err)
	}

	// Verify remote SHA-256 BEFORE atomic rename.
	remoteHash, err := verifyRemoteFileSHA256(ctx, client, sftpClient, tmpBin)
	if err != nil {
		_ = sftpClient.Remove(tmpBin)
		return nil, fmt.Errorf("verify remote SHA-256: %w", err)
	}
	if !strings.EqualFold(remoteHash, expectedHash) {
		_ = sftpClient.Remove(tmpBin)
		return nil, fmt.Errorf("remote SHA-256 mismatch: got %s, expected %s", remoteHash, expectedHash)
	}

	// Atomic rename tmp -> ~/.curia-remote/bin/curia (POSIX rename atomically replaces existing binary).
	if err := atomicSFTPRename(sftpClient, tmpBin, binPath); err != nil {
		_ = sftpClient.Remove(tmpBin)
		return nil, fmt.Errorf("atomic rename remote binary: %w", err)
	}

	// Atomically write curia.meta.json (0644).
	ver := opts.Version
	if ver == "" {
		ver = "phase1b"
	}
	meta := BinaryMeta{
		Version:  ver,
		GitSHA:   opts.GitSHA,
		OS:       goos,
		Arch:     goarch,
		SHA256:   expectedHash,
		Protocol: ProtocolID,
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	metaBytes = append(metaBytes, '\n')
	tmpMeta := path.Join(binDir, fmt.Sprintf(".curia.meta.%d.%s.tmp", os.Getpid(), hex.EncodeToString(rb[:])))
	if mf, err := sftpClient.OpenFile(tmpMeta, os.O_WRONLY|os.O_CREATE|os.O_TRUNC); err == nil {
		_, werr := mf.Write(metaBytes)
		_ = mf.Close()
		if werr == nil {
			_ = sftpClient.Chmod(tmpMeta, 0o644)
			_ = atomicSFTPRename(sftpClient, tmpMeta, metaPath)
		} else {
			_ = sftpClient.Remove(tmpMeta)
		}
	}

	return &DeployResult{
		RemoteOS:         goos,
		RemoteArch:       goarch,
		RemoteBinaryPath: binPath,
		SHA256:           expectedHash,
		Skipped:          false,
		BytesTransferred: written,
	}, nil
}

// StageWorkerToken writes `~/.curia-remote/workers/<worker>/token` with mode 0600 via SFTP atomically.
func StageWorkerToken(client *ssh.Client, remoteDir, worker, token string) (string, error) {
	if err := ValidateWorkerName(worker); err != nil {
		return "", err
	}
	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return "", err
	}
	defer sftpClient.Close()

	if remoteDir == "" {
		wd, err := sftpClient.Getwd()
		if err != nil {
			wd = "."
		}
		remoteDir = path.Join(wd, DefaultRemoteDirName)
	}
	wDir := path.Join(remoteDir, "workers", worker)
	if err := ensureRemoteDir(sftpClient, remoteDir, 0o700); err != nil {
		return "", err
	}
	if err := ensureRemoteDir(sftpClient, path.Join(remoteDir, "workers"), 0o700); err != nil {
		return "", err
	}
	if err := ensureRemoteDir(sftpClient, wDir, 0o700); err != nil {
		return "", err
	}

	var rb [6]byte
	_, _ = rand.Read(rb[:])
	tmpPath := path.Join(wDir, ".token."+hex.EncodeToString(rb[:])+".tmp")
	tokPath := path.Join(wDir, "token")

	f, err := sftpClient.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return "", err
	}
	_ = sftpClient.Chmod(tmpPath, 0o600)
	if _, err := f.Write([]byte(token + "\n")); err != nil {
		_ = f.Close()
		_ = sftpClient.Remove(tmpPath)
		return "", err
	}
	_ = f.Close()
	if err := sftpClient.Chmod(tmpPath, 0o600); err != nil {
		_ = sftpClient.Remove(tmpPath)
		return "", err
	}
	if err := atomicSFTPRename(sftpClient, tmpPath, tokPath); err != nil {
		_ = sftpClient.Remove(tmpPath)
		return "", err
	}
	return tokPath, nil
}

func remoteMatches(sc *sftp.Client, binPath, metaPath, expectedHash string, expectedSize int64) bool {
	st, err := sc.Stat(binPath)
	if err != nil || st.IsDir() {
		return false
	}
	if st.Size() != expectedSize {
		return false
	}
	if st.Mode().Perm()&0o111 == 0 {
		return false
	}
	mf, err := sc.Open(metaPath)
	if err != nil {
		return false
	}
	defer mf.Close()
	data, err := io.ReadAll(io.LimitReader(mf, 64*1024))
	if err != nil {
		return false
	}
	var meta BinaryMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return false
	}
	return strings.EqualFold(meta.SHA256, expectedHash) && meta.Protocol == ProtocolID
}

func ensureRemoteDir(sc *sftp.Client, dir string, mode os.FileMode) error {
	if err := sc.MkdirAll(dir); err != nil {
		return fmt.Errorf("sftp mkdir %s: %w", dir, err)
	}
	_ = sc.Chmod(dir, mode)
	return nil
}

func atomicSFTPRename(sc *sftp.Client, oldPath, newPath string) error {
	if err := sc.PosixRename(oldPath, newPath); err == nil {
		return nil
	}
	// Fallback if server doesn't implement posix-rename@openssh.com.
	if err := sc.Rename(oldPath, newPath); err == nil {
		return nil
	}
	_ = sc.Remove(newPath)
	return sc.Rename(oldPath, newPath)
}

func verifyRemoteFileSHA256(ctx context.Context, client *ssh.Client, sc *sftp.Client, remotePath string) (string, error) {
	// First try zero-dependency remote exec: `<bin> --self-hash` or `sha256sum` or `shasum -a 256`.
	quoted := "'" + strings.ReplaceAll(remotePath, "'", `'\''`) + "'"
	cmd := fmt.Sprintf("(%s --self-hash 2>/dev/null || sha256sum %s 2>/dev/null || shasum -a 256 %s 2>/dev/null) | awk '{print $1}'", quoted, quoted, quoted)
	if out, err := runSSHExec(ctx, client, cmd); err == nil {
		hash := strings.TrimSpace(out)
		if len(hash) == 64 && isHexString(hash) {
			return strings.ToLower(hash), nil
		}
	}
	// Fallback: stream back over SFTP and hash locally (works even if remote shell lacks sha256sum/awk).
	f, err := sc.Open(remotePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := copyWithContext(ctx, h, f, func() { _ = f.Close() }); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader, onCancel func()) (int64, error) {
	if ctx == nil {
		return io.Copy(dst, src)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() {
		if onCancel != nil {
			onCancel()
		}
	})
	defer stop()
	n, err := io.Copy(dst, src)
	if ctx.Err() != nil {
		return n, ctx.Err()
	}
	return n, err
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

func runSSHExec(ctx context.Context, client *ssh.Client, command string) (string, error) {
	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(command)
	}()

	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case err := <-done:
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return stdout.String(), fmt.Errorf("%w: %s", err, msg)
			}
			return stdout.String(), err
		}
		return stdout.String(), nil
	case <-ctx.Done():
		_ = sess.Close()
		<-done
		return "", errors.New("ssh exec cancelled: " + ctx.Err().Error())
	}
}
