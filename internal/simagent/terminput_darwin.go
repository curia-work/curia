//go:build darwin

package simagent

import "golang.org/x/sys/unix"

func tcGetAttr(fd int) (*unix.Termios, error) {
	return unix.IoctlGetTermios(fd, unix.TIOCGETA)
}

func tcSetAttr(fd int, t *unix.Termios) error {
	return unix.IoctlSetTermios(fd, unix.TIOCSETA, t)
}
