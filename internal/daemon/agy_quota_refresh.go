package daemon

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/usage"
)

const (
	defaultAgyQuotaRefreshInterval = 5 * time.Minute
	defaultAgyQuotaCmdTimeout      = 15 * time.Second
)

func (d *Daemon) agyQuotaRefreshInterval() time.Duration {
	if d.opts.AgyQuotaRefreshInterval > 0 {
		return d.opts.AgyQuotaRefreshInterval
	}
	return defaultAgyQuotaRefreshInterval
}

func (d *Daemon) shouldRunAgyQuotaRefresher() bool {
	if d.opts.DisableAgyQuotaRefresh {
		return false
	}
	if d.opts.AgyQuotaFetchFn != nil {
		return true
	}
	// In test environments (go test or DisableFSWatch), never shell out to a real external `agy` binary.
	if testing.Testing() || d.opts.DisableFSWatch {
		return false
	}
	_, err := exec.LookPath("agy")
	return err == nil
}

func (d *Daemon) fetchAgyUsageJSON(ctx context.Context) ([]byte, error) {
	if d.opts.AgyQuotaFetchFn != nil {
		return d.opts.AgyQuotaFetchFn(ctx)
	}
	if _, err := exec.LookPath("agy"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "agy", "usage", "--json")
	return cmd.Output()
}

// refreshAgyQuotaOnce performs a single-flight, timeout-bounded refresh of <home>/agy-quota.json.
func (d *Daemon) refreshAgyQuotaOnce() bool {
	if d.isStopped() {
		return false
	}
	if !d.agyQuotaRefreshing.CompareAndSwap(false, true) {
		return false
	}
	defer d.agyQuotaRefreshing.Store(false)

	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, defaultAgyQuotaCmdTimeout)
	defer cancel()

	raw, err := d.fetchAgyUsageJSON(ctx)
	if err != nil || len(raw) == 0 {
		return false
	}
	doc, err := usage.ParseAgyUsageJSON(raw, time.Now().UTC())
	if err != nil {
		return false
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false
	}
	targetPath := filepath.Join(d.Home, "agy-quota.json")
	if err := atomicWriteFile(targetPath, append(encoded, '\n'), 0o600); err != nil {
		return false
	}
	d.broadcastStateAsync(false, "agy.quota_refreshed", true)
	return true
}

func (d *Daemon) agyQuotaRefreshLoop() {
	defer d.wg.Done()
	interval := d.agyQuotaRefreshInterval()

	// On startup, refresh immediately if agy-quota.json is missing, unparseable, or stale/expired.
	if pq := usage.ReadAgyQuota(d.Home, "", time.Now(), interval); pq == nil || pq.Stale {
		d.refreshAgyQuotaOnce()
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.refreshAgyQuotaOnce()
		}
	}
}
