package stickydisk

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sethvargo/go-githubactions"
)

const (
	warnFreePct          = 20
	criticalFreePct      = 5
	warnFreeInodePct     = 10
	criticalFreeInodePct = 5

	// duBreakdownTimeout bounds the total time spent walking cache directories
	// for the low-space summary. Snapshot-backed (especially :lazy-init) volumes
	// with many cold inodes can otherwise stall teardown for minutes.
	duBreakdownTimeout = 5 * time.Second
)

type diskStats struct {
	totalBytes  uint64
	freeBytes   uint64
	totalInodes uint64
	freeInodes  uint64
}

func (d diskStats) freePct() float64 {
	if d.totalBytes == 0 {
		return 100
	}
	return float64(d.freeBytes) / float64(d.totalBytes) * 100
}

func (d diskStats) freeInodePct() float64 {
	if d.totalInodes == 0 {
		return 100
	}
	return float64(d.freeInodes) / float64(d.totalInodes) * 100
}

func (d diskStats) critical() bool {
	return d.freePct() < criticalFreePct || d.freeInodePct() < criticalFreeInodePct
}

func (d diskStats) underPressure() bool {
	return d.freePct() < warnFreePct || d.freeInodePct() < warnFreeInodePct
}

func (d diskStats) String() string {
	usedGB := float64(d.totalBytes-d.freeBytes) / (1 << 30)
	totalGB := float64(d.totalBytes) / (1 << 30)
	return fmt.Sprintf("%.1f/%.1fGB used, %.1f%% free, %.1f%% inodes free", usedGB, totalGB, d.freePct(), d.freeInodePct())
}

// checkCritical resets all caches on the sticky disk when the volume is
// critically full (space or inodes). Restoring a snapshot of a ~full volume
// would otherwise make every subsequent build fail with ENOSPC: wiping the
// caches lets this job run cold and the next snapshot start clean.
// Must run before cache-hit detection so wiped modes report a miss.
func checkCritical(action *githubactions.Action, mountRoot string) {
	stats, err := statDisk(mountRoot)
	if err != nil {
		action.Warningf("Could not check sticky disk usage: %v", err)
		return
	}
	if !stats.critical() {
		return
	}
	if targets, err := activeCacheTargets(mountRoot); err != nil {
		action.Warningf("Sticky disk is critically full (%s), but active cache mounts could not be inspected: %v; skipping automatic reset.", stats, err)
		return
	} else if len(targets) > 0 {
		action.Warningf("Sticky disk is critically full (%s), but caches are mounted by an earlier action invocation; skipping automatic reset. Increase the sticky disk size.", stats)
		return
	}
	for _, marker := range []string{gitProxyStateFile(), buildkitPreparedStateFile()} {
		if _, err := os.Lstat(marker); err == nil || !os.IsNotExist(err) {
			action.Warningf("Sticky disk is critically full (%s), but caches are in use; skipping automatic reset. Increase the sticky disk size.", stats)
			return
		}
	}

	action.Warningf("Sticky disk is critically full (%s): resetting all caches on the volume so this and future jobs can run. Consider a larger sticky= size.", stats)
	entries, err := os.ReadDir(mountRoot)
	if err != nil {
		action.Warningf("Failed to list sticky disk caches: %v", err)
		return
	}
	skipSave := strings.TrimSpace(os.Getenv(stickyDiskSkipSaveFileEnv))
	for _, entry := range entries {
		path := filepath.Join(mountRoot, entry.Name())
		if path == skipSave {
			// An earlier invocation's restore-only marker is not a cache.
			continue
		}
		if err := removeCacheDir(action, path); err != nil {
			action.Warningf("Failed to reset %s: %v", path, err)
		}
	}
}

func isRestoreOnly() bool {
	path := strings.TrimSpace(os.Getenv(stickyDiskSkipSaveFileEnv))
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// warnOnPressure logs a usage summary in the post step and emits a warning
// plus a job summary when the volume is running low on space or inodes.
func warnOnPressure(action *githubactions.Action, mountRoot string, restoreOnly bool) {
	warnOnPressureWith(action, mountRoot, restoreOnly, statDisk, duCacheDir, duBreakdownTimeout)
}

func warnOnPressureWith(
	action *githubactions.Action,
	mountRoot string,
	restoreOnly bool,
	stat func(string) (diskStats, error),
	duDir func(context.Context, string) (string, error),
	breakdownTimeout time.Duration,
) {
	stats, err := stat(mountRoot)
	if err != nil {
		action.Warningf("Could not check sticky disk usage: %v", err)
		return
	}
	action.Infof("Sticky disk usage: %s", stats)
	if !stats.underPressure() {
		return
	}

	if restoreOnly || isRestoreOnly() {
		action.Warningf("Sticky disk is running low on space (%s). This job is restore-only (sticky_save: false), so the volume will not be snapshotted; increase the sticky= label size (e.g. sticky=40gb) or reduce cache usage if jobs are running close to full.", stats)
		summary := fmt.Sprintf("### :warning: Sticky disk cache almost full\n\n%s\n\nThis job is restore-only (`sticky_save: false`), so the volume will not be snapshotted. Increase the `sticky=` label size (e.g. `sticky=40gb`) or reduce cache usage if jobs are running close to full.\n", stats)
		action.AddStepSummary(summary)
		return
	}

	breakdown := usageBreakdownWith(mountRoot, duDir, breakdownTimeout)
	action.Warningf("Sticky disk is running low on space (%s). The volume is snapshotted as-is: increase the sticky= label size (e.g. sticky=40gb) or reduce cache usage, otherwise caches will be automatically reset once the volume is critically full.", stats)
	var summary strings.Builder
	fmt.Fprintf(&summary, "### :warning: Sticky disk cache almost full\n\n%s\n\n", stats)
	if breakdown != "" {
		fmt.Fprintf(&summary, "```\n%s\n```\n\n", breakdown)
	}
	fmt.Fprintf(&summary, "Increase the `sticky=` label size (e.g. `sticky=40gb`) or reduce cache usage. Caches are automatically reset when the volume becomes critically full (<%d%% free).\n", criticalFreePct)
	action.AddStepSummary(summary.String())
}

// cacheDirs lists the cache directories on mountRoot. BuildKit is placed last
// because its overlayfs snapshots can contain millions of cold inodes; smaller
// directories get measured first within the shared timeout budget.
func cacheDirs(mountRoot string) []string {
	var targets []string
	if entries, err := os.ReadDir(filepath.Join(mountRoot, "mounts")); err == nil {
		for _, entry := range entries {
			targets = append(targets, filepath.Join(mountRoot, "mounts", entry.Name()))
		}
	}
	if _, err := os.Stat(gitMirrorDir(mountRoot)); err == nil {
		targets = append(targets, gitMirrorDir(mountRoot))
	}
	if _, err := os.Stat(filepath.Join(mountRoot, "buildkit", "root")); err == nil {
		targets = append(targets, filepath.Join(mountRoot, "buildkit", "root"))
	}
	return targets
}

// usageBreakdownWith returns a du -sh style breakdown of the cache directories
// when there are multiple caches to distinguish, bounded by timeout. Walking a
// single cache directory adds no information over statfs and can fault in
// millions of cold blocks on snapshot-backed (especially :lazy-init) volumes.
func usageBreakdownWith(mountRoot string, duDir func(context.Context, string) (string, error), timeout time.Duration) string {
	targets := cacheDirs(mountRoot)
	switch len(targets) {
	case 0:
		return ""
	case 1:
		return targets[0]
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	lines := make([]string, 0, len(targets))
	for _, target := range targets {
		line, err := duDir(ctx, target)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				lines = append(lines, fmt.Sprintf("(timed out)\t%s", target))
			} else {
				lines = append(lines, fmt.Sprintf("(du failed: %v)\t%s", err, target))
			}
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
