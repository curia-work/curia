package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPercentileAndSummarize(t *testing.T) {
	vals := []float64{50, 10, 40, 20, 30}
	if p50 := Percentile(vals, 50); p50 != 30 {
		t.Fatalf("expected p50=30, got %v", p50)
	}
	if p95 := Percentile(vals, 95); p95 != 48 {
		t.Fatalf("expected p95=48, got %v", p95)
	}

	s := Summarize(vals, 1, 2*time.Second)
	if s.Samples != 5 || s.Errors != 1 || s.MinMs != 10 || s.MaxMs != 50 || s.MeanMs != 30 || s.RPS != 2.5 {
		t.Fatalf("unexpected Summarize result: %+v", s)
	}
}

func TestProcParsers(t *testing.T) {
	statusSample := "Name:\tcuria\nState:\tS (sleeping)\nVmPeak:\t  123456 kB\nVmRSS:\t   18432 kB\n"
	kib, ok := parseProcStatusRSS(statusSample)
	if !ok || kib != 18432 {
		t.Fatalf("parseProcStatusRSS failed: ok=%v kib=%d", ok, kib)
	}

	// Simulate /proc/<pid>/stat with space and parens inside comm field
	statSample := "4242 (curia (go)) S 1 4242 4242 0 -1 4194304 100 0 0 0 150 50 25 25 20 0 4 0 1000 10000 100"
	selfSec, childSec, err := parseProcStatCPU(statSample, 100.0)
	if err != nil {
		t.Fatalf("parseProcStatCPU failed: %v", err)
	}
	if selfSec != 2.0 || childSec != 0.5 {
		t.Fatalf("expected self=2.0 child=0.5, got self=%v child=%v", selfSec, childSec)
	}
}

func TestCompareWithLegacyV1AndV2BaselinesAndMarkdown(t *testing.T) {
	tmp := t.TempDir()

	// Legacy v1 baseline from scripts/bench-arch.sh (Python)
	v1Path := filepath.Join(tmp, "python-baseline.json")
	v1Doc := map[string]any{
		"schema_version": "curia.bench.v1",
		"metrics": map[string]any{
			"cli_cold_start_help_ms":   map[string]any{"p50_ms": 95.0, "p95_ms": 120.0},
			"cli_cold_start_status_ms": map[string]any{"p50_ms": 110.0, "p95_ms": 140.0},
			"statusline_cold_ms":       map[string]any{"p50_ms": 88.0, "p95_ms": 105.0},
			"statusline_warm_ms":       map[string]any{"p50_ms": 72.0, "p95_ms": 90.0},
			"ws_pty_echo_ms":           map[string]any{"p50_ms": 14.0, "p95_ms": 22.0},
			"daemon_idle": map[string]any{
				"rss_mean_mib":  68.5,
				"rss_peak_mib":  74.0,
				"total_cpu_pct": 1.8,
			},
		},
	}
	b, _ := json.MarshalIndent(v1Doc, "", "  ")
	if err := os.WriteFile(v1Path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	cur := &BenchReport{
		SchemaVersion: benchSchemaVersion,
		TimestampUTC:  "2026-12-26T10:00:00Z",
		Environment: BenchEnvironment{
			OS:        "linux",
			Arch:      "amd64",
			GoVersion: "go1.27.5",
			CPUCores:  8,
			CuriaBin:  "/usr/local/bin/curia",
		},
		Config: BenchConfig{
			CLISamples:      15,
			HTTPRequests:    200,
			HTTPConcurrency: 16,
			WSConcurrency:   8,
			WSIterations:    32,
			PTYSamples:      15,
			IdleWindowSec:   5.0,
		},
		Binary: BinarySizeMetrics{
			Path:       "/usr/local/bin/curia",
			Bytes:      14 * 1024 * 1024,
			MiB:        14.0,
			StaticHint: "static",
		},
		Metrics: BenchMetrics{
			CLIHelpMs:          LatencySummary{Samples: 15, MinMs: 2.1, P50Ms: 3.0, P95Ms: 4.5, MeanMs: 3.2, MaxMs: 5.0},
			CLIStatusMs:        LatencySummary{Samples: 15, MinMs: 3.0, P50Ms: 4.2, P95Ms: 6.0, MeanMs: 4.5, MaxMs: 7.0},
			StatuslineColdMs:   LatencySummary{Samples: 15, MinMs: 3.5, P50Ms: 4.4, P95Ms: 6.5, MeanMs: 4.8, MaxMs: 7.5},
			StatuslineWarmMs:   LatencySummary{Samples: 15, MinMs: 2.5, P50Ms: 3.6, P95Ms: 5.0, MeanMs: 3.8, MaxMs: 5.5},
			CLIQueueListMs:     LatencySummary{Samples: 15, MinMs: 2.8, P50Ms: 3.5, P95Ms: 5.1, MeanMs: 3.7, MaxMs: 6.0},
			CLIHistorySearchMs: LatencySummary{Samples: 15, MinMs: 3.1, P50Ms: 4.0, P95Ms: 5.8, MeanMs: 4.2, MaxMs: 6.5},
			CLIMemorySearchMs:  LatencySummary{Samples: 15, MinMs: 3.2, P50Ms: 4.1, P95Ms: 5.9, MeanMs: 4.3, MaxMs: 6.8},
			HTTPConcurrentMs:   LatencySummary{Samples: 200, MinMs: 0.2, P50Ms: 0.8, P95Ms: 2.1, MeanMs: 0.9, MaxMs: 4.5, RPS: 12000},
			WSConcurrentMs:     LatencySummary{Samples: 32, MinMs: 0.5, P50Ms: 1.5, P95Ms: 3.2, MeanMs: 1.7, MaxMs: 5.0, RPS: 3500},
			WSPtyEchoMs:        &LatencySummary{Samples: 15, MinMs: 1.0, P50Ms: 2.8, P95Ms: 4.4, MeanMs: 2.9, MaxMs: 5.2},
			DaemonIdle: IdleMetrics{
				WindowSec:      5.0,
				RSSStartMiB:    15.2,
				RSSMeanMiB:     15.8,
				RSSPeakMiB:     16.4,
				RSSEndMiB:      15.9,
				DaemonCPUPct:   0.04,
				ChildrenCPUPct: 0.0,
				TotalCPUPct:    0.04,
			},
		},
	}

	comp, err := CompareWithBaseline(v1Path, cur)
	if err != nil {
		t.Fatalf("CompareWithBaseline v1 failed: %v", err)
	}
	if comp.BaselineSchema != "curia.bench.v1" || len(comp.Items) < 10 {
		t.Fatalf("unexpected v1 comparison: %+v", comp)
	}
	cur.Comparison = comp

	md := RenderMarkdown(cur)
	for _, want := range []string{
		"# Curia Pure-Go Performance Benchmark Report",
		"`curia --help`",
		"`curia queue list`",
		"`curia history search`",
		"`curia memory search`",
		"Baseline Comparison vs",
		"Daemon idle RSS (mean)",
		"14.00 MiB",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown output missing %q:\n%s", want, md)
		}
	}

	// Verify v2 -> v2 comparison including binary size
	v2Path := filepath.Join(tmp, "v2-baseline.json")
	curCopy := *cur
	curCopy.Comparison = nil
	curCopy.Binary.MiB = 18.0
	b2, _ := json.MarshalIndent(&curCopy, "", "  ")
	_ = os.WriteFile(v2Path, b2, 0o644)

	comp2, err := CompareWithBaseline(v2Path, cur)
	if err != nil {
		t.Fatalf("CompareWithBaseline v2 failed: %v", err)
	}
	foundBin := false
	for _, it := range comp2.Items {
		if it.Name == "Static binary size" && it.Improvement {
			foundBin = true
		}
	}
	if !foundBin {
		t.Fatalf("expected Static binary size comparison in v2 compare: %+v", comp2.Items)
	}
}

func TestRunMainHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runMain([]string{"--help"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("expected exit 0 for --help, got %d (stderr=%s)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "--compare") && !strings.Contains(errOut.String(), "-compare") {
		t.Fatalf("expected --compare flag in help output, got:\n%s", errOut.String())
	}
}

func TestDetectBinaryLinkageELFAndNonBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bm, err := inspectBinary(exe)
	if err != nil {
		t.Fatalf("inspectBinary(%s): %v", exe, err)
	}
	if bm.Bytes <= 0 || (bm.StaticHint != "static" && bm.StaticHint != "dynamic") {
		t.Fatalf("expected valid ELF/Mach-O linkage detection on test binary, got %+v", bm)
	}

	// Plain text file must NOT be misclassified as "static"
	plain := filepath.Join(t.TempDir(), "not-a-binary.txt")
	if err := os.WriteFile(plain, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hint := detectBinaryLinkage(plain); hint != "" {
		t.Fatalf("expected empty StaticHint for non-binary file, got %q", hint)
	}
}
