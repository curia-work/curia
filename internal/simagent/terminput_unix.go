//go:build linux || darwin

package simagent

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

type unixRawTTY struct {
	fd   int
	orig *unix.Termios
	out  io.Writer
}

func (u *unixRawTTY) Restore() {
	if u == nil || u.orig == nil || u.fd < 0 {
		return
	}
	if u.out != nil {
		_, _ = io.WriteString(u.out, "\x1b[?2004l")
	}
	_ = tcSetAttr(u.fd, u.orig)
}

func isTTYFile(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := tcGetAttr(int(f.Fd()))
	return err == nil
}

func enableRawTTY(f *os.File, out io.Writer) rawTTYHandle {
	if f == nil {
		return nil
	}
	fd := int(f.Fd())
	orig, err := tcGetAttr(fd)
	if err != nil || orig == nil {
		return nil
	}
	saved := *orig
	raw := *orig
	raw.Iflag &^= unix.IXON | unix.IXOFF
	raw.Lflag &^= unix.ICANON | unix.ECHO | unix.ECHOE | unix.ECHOK | unix.ECHONL | unix.ISIG
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := tcSetAttr(fd, &raw); err != nil {
		return nil
	}
	if out != nil {
		_, _ = io.WriteString(out, "\x1b[?2004h")
	}
	return &unixRawTTY{fd: fd, orig: &saved, out: out}
}
