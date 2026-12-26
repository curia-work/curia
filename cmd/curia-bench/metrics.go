package main

import (
	"bufio"
	"crypto/rand"
	"debug/elf"
	"debug/macho"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// LatencySummary summarizes latency samples in milliseconds.
type LatencySummary struct {
	Samples int     `json:"samples"`
	Errors  int     `json:"errors,omitempty"`
	MinMs   float64 `json:"min_ms"`
	P50Ms   float64 `json:"p50_ms"`
	P95Ms   float64 `json:"p95_ms"`
	MeanMs  float64 `json:"mean_ms"`
	MaxMs   float64 `json:"max_ms"`
	RPS     float64 `json:"rps,omitempty"`
}

// IdleMetrics captures Go Daemon idle RSS & CPU% measurements.
type IdleMetrics struct {
	WindowSec      float64 `json:"window_sec"`
	RSSStartMiB    float64 `json:"rss_start_mib"`
	RSSMeanMiB     float64 `json:"rss_mean_mib"`
	RSSPeakMiB     float64 `json:"rss_peak_mib"`
	RSSEndMiB      float64 `json:"rss_end_mib"`
	DaemonCPUPct   float64 `json:"daemon_cpu_pct"`
	ChildrenCPUPct float64 `json:"children_cpu_pct"`
	TotalCPUPct    float64 `json:"total_cpu_pct"`
}

// BinarySizeMetrics captures binary size and linkage details.
type BinarySizeMetrics struct {
	Path       string  `json:"path"`
	Bytes      int64   `json:"bytes"`
	MiB        float64 `json:"mib"`
	StaticHint string  `json:"static_hint,omitempty"`
}

// BenchReport is the canonical curia.bench.v2 JSON output schema.
type BenchReport struct {
	SchemaVersion string            `json:"schema_version"`
	TimestampUTC  string            `json:"timestamp_utc"`
	Environment   BenchEnvironment  `json:"environment"`
	Config        BenchConfig       `json:"config"`
	Binary        BinarySizeMetrics `json:"binary"`
	Metrics       BenchMetrics      `json:"metrics"`
	Comparison    *ComparisonReport `json:"comparison,omitempty"`
}

type BenchEnvironment struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	GoVersion string `json:"go_version"`
	CPUModel  string `json:"cpu_model,omitempty"`
	CPUCores  int    `json:"cpu_cores"`
	CuriaBin  string `json:"curia_bin"`
}

type BenchConfig struct {
	CLISamples      int     `json:"cli_samples"`
	HTTPRequests    int     `json:"http_requests"`
	HTTPConcurrency int     `json:"http_concurrency"`
	WSConcurrency   int     `json:"ws_concurrency"`
	WSIterations    int     `json:"ws_iterations"`
	PTYSamples      int     `json:"pty_samples"`
	IdleWindowSec   float64 `json:"idle_window_sec"`
}

type BenchMetrics struct {
	CLIHelpMs          LatencySummary  `json:"cli_cold_start_help_ms"`
	CLIStatusMs        LatencySummary  `json:"cli_cold_start_status_ms"`
	StatuslineColdMs   LatencySummary  `json:"statusline_cold_ms"`
	StatuslineWarmMs   LatencySummary  `json:"statusline_warm_ms"`
	CLIQueueListMs     LatencySummary  `json:"cli_cold_start_queue_list_ms"`
	CLIHistorySearchMs LatencySummary  `json:"cli_cold_start_history_search_ms"`
	CLIMemorySearchMs  LatencySummary  `json:"cli_cold_start_memory_search_ms"`
	HTTPConcurrentMs   LatencySummary  `json:"http_concurrent_ms"`
	WSConcurrentMs     LatencySummary  `json:"ws_concurrent_ms"`
	WSPtyEchoMs        *LatencySummary `json:"ws_pty_echo_ms,omitempty"`
	DaemonIdle         IdleMetrics     `json:"daemon_idle"`
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

// Percentile computes linear-interpolated percentile p in [0, 100].
func Percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	idx := float64(len(s)-1) * (p / 100.0)
	lo := int(math.Floor(idx))
	hi := lo + 1
	if hi >= len(s) {
		hi = len(s) - 1
	}
	frac := idx - float64(lo)
	return round3(s[lo] + (s[hi]-s[lo])*frac)
}

// Summarize computes LatencySummary from millisecond samples.
func Summarize(vals []float64, errCount int, totalElapsed time.Duration) LatencySummary {
	if len(vals) == 0 {
		return LatencySummary{Errors: errCount}
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	sum := 0.0
	for _, v := range s {
		sum += v
	}
	res := LatencySummary{
		Samples: len(s),
		Errors:  errCount,
		MinMs:   round3(s[0]),
		P50Ms:   Percentile(s, 50),
		P95Ms:   Percentile(s, 95),
		MeanMs:  round3(sum / float64(len(s))),
		MaxMs:   round3(s[len(s)-1]),
	}
	if totalElapsed > 0 {
		res.RPS = round2(float64(len(s)) / totalElapsed.Seconds())
	}
	return res
}

// ReadProcRSSKiB reads resident set size in KiB for pid from /proc/<pid>/status (with `ps` fallback).
func ReadProcRSSKiB(pid int) (int64, error) {
	if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		if kib, ok := parseProcStatusRSS(string(raw)); ok {
			return kib, nil
		}
	}
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

func parseProcStatusRSS(content string) (int64, bool) {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return v, true
				}
			}
		}
	}
	return 0, false
}

// ReadProcCPUSec reads (selfCPUSec, childCPUSec) from /proc/<pid>/stat on Linux.
func ReadProcCPUSec(pid int) (float64, float64, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, err
	}
	return parseProcStatCPU(string(raw), 100.0)
}

func parseProcStatCPU(raw string, clkTck float64) (float64, float64, error) {
	idx := strings.LastIndex(raw, ")")
	if idx < 0 || idx+2 >= len(raw) {
		return 0, 0, errors.New("malformed /proc/pid/stat")
	}
	fields := strings.Fields(raw[idx+2:])
	if len(fields) < 15 {
		return 0, 0, errors.New("short /proc/pid/stat")
	}
	utime, err1 := strconv.ParseFloat(fields[11], 64)
	stime, err2 := strconv.ParseFloat(fields[12], 64)
	cutime, err3 := strconv.ParseFloat(fields[13], 64)
	cstime, err4 := strconv.ParseFloat(fields[14], 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return 0, 0, errors.New("parse cpu ticks failed")
	}
	if clkTck <= 0 {
		clkTck = 100.0
	}
	return (utime + stime) / clkTck, (cutime + cstime) / clkTck, nil
}

func readCPUModel() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.ToLower(line), "model name") {
			if _, v, ok := strings.Cut(line, ":"); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func inspectBinary(path string) (BinarySizeMetrics, error) {
	st, err := os.Stat(path)
	if err != nil {
		return BinarySizeMetrics{}, err
	}
	m := BinarySizeMetrics{
		Path:       path,
		Bytes:      st.Size(),
		MiB:        round2(float64(st.Size()) / (1024 * 1024)),
		StaticHint: detectBinaryLinkage(path),
	}
	return m, nil
}

// detectBinaryLinkage inspects ELF or Mach-O headers directly via Go stdlib (`debug/elf`, `debug/macho`)
// to distinguish statically vs dynamically linked binaries without relying on external tools like `ldd`.
func detectBinaryLinkage(path string) string {
	if ef, err := elf.Open(path); err == nil {
		defer ef.Close()
		for _, prog := range ef.Progs {
			if prog.Type == elf.PT_INTERP {
				return "dynamic"
			}
		}
		if libs, err := ef.ImportedLibraries(); err == nil && len(libs) > 0 {
			return "dynamic"
		}
		return "static"
	}
	if mf, err := macho.Open(path); err == nil {
		defer mf.Close()
		if libs, err := mf.ImportedLibraries(); err == nil && len(libs) > 0 {
			return "dynamic"
		}
		return "static"
	}
	return ""
}

// ---------- Minimal Pure-Go RFC 6455 WebSocket Client (zero external deps) ----------

type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialWS(host string, port int, path string, timeout time.Duration) (*wsClient, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)

	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, addr, key,
	)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ws handshake read: %w", err)
	}
	if !strings.Contains(statusLine, " 101 ") {
		_ = conn.Close()
		return nil, fmt.Errorf("ws handshake failed: %s", strings.TrimSpace(statusLine))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("ws header read: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return &wsClient{conn: conn, br: br}, nil
}

func (c *wsClient) sendJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, payload)
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	mask := make([]byte, 4)
	_, _ = rand.Read(mask)

	var hdr []byte
	hdr = append(hdr, 0x80|(opcode&0x0F))
	ln := len(payload)
	switch {
	case ln < 126:
		hdr = append(hdr, 0x80|byte(ln))
	case ln < 65536:
		hdr = append(hdr, 0x80|126, byte(ln>>8), byte(ln))
	default:
		hdr = append(hdr, 0x80|127)
		var b8 [8]byte
		binary.BigEndian.PutUint64(b8[:], uint64(ln))
		hdr = append(hdr, b8[:]...)
	}
	hdr = append(hdr, mask...)
	masked := make([]byte, ln)
	for i := 0; i < ln; i++ {
		masked[i] = payload[i] ^ mask[i%4]
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := c.conn.Write(append(hdr, masked...))
	return err
}

func (c *wsClient) recvJSON(timeout time.Duration) (map[string]any, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		op := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		ln := uint64(hdr[1] & 0x7F)
		if ln == 126 {
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			ln = uint64(binary.BigEndian.Uint16(ext[:]))
		} else if ln == 127 {
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			ln = binary.BigEndian.Uint64(ext[:])
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, ln)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
		switch op {
		case 0x9: // ping -> pong
			_ = c.writeFrame(0xA, payload)
		case 0x8: // close
			return nil, io.EOF
		case 0x1: // text
			var doc map[string]any
			if err := json.Unmarshal(payload, &doc); err != nil {
				return nil, err
			}
			return doc, nil
		}
	}
}

func (c *wsClient) close() {
	if c != nil && c.conn != nil {
		_ = c.writeFrame(0x8, nil)
		_ = c.conn.Close()
	}
}
