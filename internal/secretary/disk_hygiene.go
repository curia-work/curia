package secretary

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/registry"
)

const (
	DefaultBackupMaxAgeDays   = 7
	DefaultBackupMaxBytes     = 100 * 1024 * 1024 // 100 MB
	DefaultOrphanWorkMinBytes = 50 * 1024 * 1024  // 50 MB
)

// DiskHygieneOptions configures read-only disk hygiene inspection thresholds.
type DiskHygieneOptions struct {
	BackupMaxAgeDays   int
	BackupMaxBytes     int64
	OrphanWorkMinBytes int64
}

// DiskHygieneFinding describes one read-only backup or unregistered work directory finding.
type DiskHygieneFinding struct {
	Category    string `json:"category"` // "backup" | "orphan_work"
	Name        string `json:"name"`
	Path        string `json:"path"`
	SizeBytes   int64  `json:"size_bytes"`
	SizeHuman   string `json:"size_human"`
	AgeDays     int    `json:"age_days"`
	ModTime     string `json:"mod_time"`
	Reason      string `json:"reason"`
	CleanupHint string `json:"cleanup_hint"`
}

// DiskHygieneReport summarizes a strictly read-only disk hygiene scan.
type DiskHygieneReport struct {
	BackupsDir        string               `json:"backups_dir"`
	WorkDir           string               `json:"work_dir"`
	Findings          []DiskHygieneFinding `json:"findings"`
	BackupCount       int                  `json:"backup_count"`
	OrphanWorkCount   int                  `json:"orphan_work_count"`
	TotalReclaimBytes int64                `json:"total_reclaim_bytes"`
	TotalReclaimHuman string               `json:"total_reclaim_human"`
	ReadOnly          bool                 `json:"read_only"`
}

// CheckDiskHygiene performs a strictly read-only scan of:
//  1. $CURIA_HOME/backups/ entries older than 7 days or larger than 100 MB
//  2. $CURIA_HOME/work/ (or configured work_dir) directories not present in registry.json
//     (neither active nor shelved, nor mid-spawn) and larger than 50 MB.
//
// It NEVER deletes or modifies any user file or directory.
func (c *Controller) CheckDiskHygiene() *DiskHygieneReport {
	return c.CheckDiskHygieneWithOptions(DiskHygieneOptions{})
}

// CheckDiskHygieneWithOptions runs CheckDiskHygiene with optional custom thresholds (useful for tests).
func (c *Controller) CheckDiskHygieneWithOptions(opts DiskHygieneOptions) *DiskHygieneReport {
	maxAgeDays := opts.BackupMaxAgeDays
	if maxAgeDays <= 0 {
		maxAgeDays = DefaultBackupMaxAgeDays
	}
	backupMaxBytes := opts.BackupMaxBytes
	if backupMaxBytes <= 0 {
		backupMaxBytes = DefaultBackupMaxBytes
	}
	orphanMinBytes := opts.OrphanWorkMinBytes
	if orphanMinBytes <= 0 {
		orphanMinBytes = DefaultOrphanWorkMinBytes
	}

	cfg := c.cfg()
	now := c.now()
	backupsDir := filepath.Join(c.Home, "backups")
	workDir := c.WorkRoot()

	rep := &DiskHygieneReport{
		BackupsDir: backupsDir,
		WorkDir:    workDir,
		Findings:   []DiskHygieneFinding{},
		ReadOnly:   true,
	}

	// 1. Scan $CURIA_HOME/backups/ (read-only; never follows symlinks).
	if entries, err := os.ReadDir(backupsDir); err == nil {
		maxAge := time.Duration(maxAgeDays) * 24 * time.Hour
		for _, de := range entries {
			name := de.Name()
			if name == "" || strings.HasPrefix(name, ".") {
				continue
			}
			fullPath := filepath.Join(backupsDir, name)
			info, err := os.Lstat(fullPath)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			var size int64
			if info.IsDir() {
				size = dirSizeReadOnly(fullPath)
			} else if info.Mode().IsRegular() {
				size = info.Size()
			} else {
				continue
			}
			age := now.Sub(info.ModTime())
			ageDays := int(age.Hours() / 24)
			if ageDays < 0 {
				ageDays = 0
			}
			tooOld := age > maxAge
			tooBig := size > backupMaxBytes
			if !tooOld && !tooBig {
				continue
			}
			var reasons []string
			if tooOld {
				reasons = append(reasons, cfg.Tr(
					fmt.Sprintf("超过 %d 天（已 %d 天）", maxAgeDays, ageDays),
					fmt.Sprintf("older than %d days (%d days old)", maxAgeDays, ageDays),
				))
			}
			if tooBig {
				reasons = append(reasons, cfg.Tr(
					fmt.Sprintf("超过 %s（当前 %s）", formatHumanBytes(backupMaxBytes), formatHumanBytes(size)),
					fmt.Sprintf("exceeds %s (%s)", formatHumanBytes(backupMaxBytes), formatHumanBytes(size)),
				))
			}
			rep.Findings = append(rep.Findings, DiskHygieneFinding{
				Category:    "backup",
				Name:        name,
				Path:        fullPath,
				SizeBytes:   size,
				SizeHuman:   formatHumanBytes(size),
				AgeDays:     ageDays,
				ModTime:     info.ModTime().UTC().Format(time.RFC3339),
				Reason:      strings.Join(reasons, cfg.Tr("，且", "; ")),
				CleanupHint: "rm -rf " + agents.ShellQuote(fullPath),
			})
			rep.BackupCount++
			rep.TotalReclaimBytes += size
		}
	}

	// 2. Scan $CURIA_HOME/work/ for unregistered directories > 50 MB (read-only).
	// Fail-safe: if registry.json cannot be read/parsed, skip orphan work scan rather
	// than falsely flagging active or shelved worker directories.
	regStore := registry.New(c.Home)
	reg, regErr := regStore.Read()
	if regErr == nil && reg != nil {
		registered := map[string]bool{}
		workRootClean := filepath.Clean(workDir)
		workRootReal := workRootClean
		if r, err := filepath.EvalSymlinks(workRootClean); err == nil {
			workRootReal = filepath.Clean(r)
		}
		recordWorkerDir := func(rawDir string) {
			d := strings.TrimSpace(rawDir)
			if d == "" {
				return
			}
			if strings.HasPrefix(d, "~/") {
				if h := c.userHomeDir(); h != "" {
					d = filepath.Join(h, d[2:])
				}
			}
			cleaned := filepath.Clean(d)
			resolved := cleaned
			if r, err := filepath.EvalSymlinks(cleaned); err == nil {
				resolved = filepath.Clean(r)
			}
			for _, candidate := range []string{cleaned, resolved} {
				for _, root := range []string{workRootClean, workRootReal} {
					if rel, err := filepath.Rel(root, candidate); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
						top := strings.Split(rel, string(os.PathSeparator))[0]
						if top != "" && top != "." && top != ".." {
							registered[top] = true
						}
					}
				}
			}
		}
		for wName, w := range reg.Workers {
			registered[wName] = true
			if w != nil {
				recordWorkerDir(w.String("dir"))
			}
		}
		if entries, err := os.ReadDir(workDir); err == nil {
			for _, de := range entries {
				name := de.Name()
				if name == "" || strings.HasPrefix(name, ".") {
					continue
				}
				if registered[name] {
					continue
				}
				// Never flag a worker currently mid-spawn.
				if regStore.ReadSpawning(name) != nil {
					continue
				}
				fullPath := filepath.Join(workDir, name)
				info, err := os.Lstat(fullPath)
				if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					continue
				}
				size := dirSizeReadOnly(fullPath)
				if size <= orphanMinBytes {
					continue
				}
				age := now.Sub(info.ModTime())
				ageDays := int(age.Hours() / 24)
				if ageDays < 0 {
					ageDays = 0
				}
				rep.Findings = append(rep.Findings, DiskHygieneFinding{
					Category:  "orphan_work",
					Name:      name,
					Path:      fullPath,
					SizeBytes: size,
					SizeHuman: formatHumanBytes(size),
					AgeDays:   ageDays,
					ModTime:   info.ModTime().UTC().Format(time.RFC3339),
					Reason: cfg.Tr(
						fmt.Sprintf("已不在 registry.json（既非活跃也非搁置）且体积超过 %s（当前 %s）", formatHumanBytes(orphanMinBytes), formatHumanBytes(size)),
						fmt.Sprintf("not in registry.json (neither active nor shelved) and exceeds %s (%s)", formatHumanBytes(orphanMinBytes), formatHumanBytes(size)),
					),
					CleanupHint: "rm -rf " + agents.ShellQuote(fullPath),
				})
				rep.OrphanWorkCount++
				rep.TotalReclaimBytes += size
			}
		}
	}

	sort.Slice(rep.Findings, func(i, j int) bool {
		if rep.Findings[i].Category != rep.Findings[j].Category {
			return rep.Findings[i].Category < rep.Findings[j].Category
		}
		if rep.Findings[i].SizeBytes != rep.Findings[j].SizeBytes {
			return rep.Findings[i].SizeBytes > rep.Findings[j].SizeBytes
		}
		return rep.Findings[i].Name < rep.Findings[j].Name
	})
	rep.TotalReclaimHuman = formatHumanBytes(rep.TotalReclaimBytes)
	return rep
}

// FormatDiskHygieneLines renders human-readable read-only disk hygiene advisory lines.
func FormatDiskHygieneLines(cfg *config.Config, rep *DiskHygieneReport) []string {
	if rep == nil || len(rep.Findings) == 0 {
		return nil
	}
	lines := make([]string, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		catLabel := cfg.Tr("旧备份", "old backup")
		if f.Category == "orphan_work" {
			catLabel = cfg.Tr("已关任务残留目录", "orphaned work dir")
		}
		lines = append(lines, cfg.Tr(
			fmt.Sprintf("- [%s] %s（%s，%s）— 确认无需保留后可手动清理：`%s`", catLabel, f.Path, f.SizeHuman, f.Reason, f.CleanupHint),
			fmt.Sprintf("- [%s] %s (%s, %s) — if no longer needed, remove manually: `%s`", catLabel, f.Path, f.SizeHuman, f.Reason, f.CleanupHint),
		))
	}
	return lines
}

// dirSizeReadOnly sums regular file sizes under root without following symlinks or mutating disk.
func dirSizeReadOnly(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func formatHumanBytes(b int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(gb))
	case b >= mb:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
