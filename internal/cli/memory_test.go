package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureRunOutput(t *testing.T, argv []string) (int, string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wOut, wErr

	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, rOut)
		outCh <- buf.String()
	}()
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, rErr)
		errCh <- buf.String()
	}()

	code := Run(argv)
	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = origOut, origErr
	outStr := <-outCh
	errStr := <-errCh
	_ = rOut.Close()
	_ = rErr.Close()
	return code, outStr, errStr
}

func TestNativeMemoryCLI(t *testing.T) {
	home := t.TempDir()
	memDir := filepath.Join(home, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memDir, "proj_curia.md"), []byte("---\nname: proj_curia\ntitle: Curia Go Core\ndescription: Native Go memory engine\ntype: project\ntags: [curia, go]\nscope: curia\n---\n\nFast native Go BM25 search.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CURIA_HOME", home)

	// 1. doctor --json detects orphan
	code, out, errOut := captureRunOutput(t, []string{"curia", "memory", "doctor", "--json"})
	if code != 0 || errOut != "" {
		t.Fatalf("doctor failed: code=%d err=%q", code, errOut)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("doctor json: %v\n%s", err, out)
	}
	orphans, _ := doc["orphans"].([]any)
	if len(orphans) != 1 || orphans[0] != "proj_curia.md" {
		t.Fatalf("expected 1 orphan proj_curia.md, got %+v", doc["orphans"])
	}

	// 2. rebuild --no-backup --json adopts orphan
	code, out, errOut = captureRunOutput(t, []string{"curia", "memory", "rebuild", "--no-backup", "--json"})
	if code != 0 || errOut != "" {
		t.Fatalf("rebuild failed: code=%d err=%q", code, errOut)
	}
	var rb map[string]any
	if err := json.Unmarshal([]byte(out), &rb); err != nil {
		t.Fatalf("rebuild json: %v", err)
	}
	if rb["changed"] != true {
		t.Fatalf("expected changed=true, got %+v", rb)
	}

	// 3. search --json finds entry via alias claudesec -> curia
	code, out, errOut = captureRunOutput(t, []string{"curia", "memory", "search", "--project", "claudesec", "--json", "BM25"})
	if code != 0 || errOut != "" {
		t.Fatalf("search failed: code=%d err=%q", code, errOut)
	}
	var sr map[string]any
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search json: %v", err)
	}
	if sr["total"] != float64(1) {
		t.Fatalf("expected 1 match, got %+v", sr)
	}

	// 4. brief renders markdown
	code, out, errOut = captureRunOutput(t, []string{"curia", "memory", "brief", "/repo/agentsec-wt-phase2", "BM25"})
	if code != 0 || errOut != "" || !strings.Contains(out, "Curia Go Core") {
		t.Fatalf("brief failed: code=%d out=%q err=%q", code, out, errOut)
	}
}
