package uds

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClientCallContextCancelAndDeadline(t *testing.T) {
	dir, err := os.MkdirTemp("", "curia-udsc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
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

	cli := NewClient(sock)

	// 1. Custom deadline shorter than UnaryReadTimeout aborts promptly with DeadlineExceeded.
	dCtx, dCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer dCancel()
	start := time.Now()
	_, err = cli.CallContext(dCtx, "remote.sync_attachments", map[string]any{"host": "gce"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("CallContext deadline took too long: %v", time.Since(start))
	}

	// 2. Context cancellation immediately closes socket and returns context.Canceled.
	cCtx, cCancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cCancel()
	}()
	start = time.Now()
	_, err = cli.CallContext(cCtx, "remote.sync_attachments", map[string]any{"host": "gce"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("CallContext cancel took too long: %v", time.Since(start))
	}
}
