//go:build !linux && !darwin

package simagent

import (
	"io"
	"os"
)

func isTTYFile(f *os.File) bool {
	return false
}

func enableRawTTY(f *os.File, out io.Writer) rawTTYHandle {
	return nil
}
