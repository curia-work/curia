//go:build darwin || freebsd || openbsd || netbsd

package worker

import "golang.org/x/sys/unix"

const (
	workerTermiosGetReq = unix.TIOCGETA
	workerTermiosSetReq = unix.TIOCSETA
)
