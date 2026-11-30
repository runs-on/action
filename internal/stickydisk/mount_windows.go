//go:build windows

package stickydisk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sethvargo/go-githubactions"
)

// cacheMount persists target on the sticky disk with an NTFS junction from
// target to a directory on the volume (junctions work across volumes and need
// no admin rights, unlike directory symlinks). The returned hit indicates
// whether the source directory already had content (i.e. was restored from a
// previous snapshot).
//
// Unlike a bind mount, a junction cannot shadow an existing directory: a
// pre-existing target is moved aside before linking. When inheritTarget is
// false, its contents stay hidden at the backup path: the runner is ephemeral,
// and deleting a full runner-image tool cache takes tens of seconds.
func cacheMount(action *githubactions.Action, mountRoot, target string, rootOwned, inheritTarget bool) (hit bool, err error) {
	_ = rootOwned // no root-owned cache modes on Windows

	if err := validateCacheDirectory(target); err != nil {
		return false, err
	}

	src := filepath.Join(mountRoot, "mounts", sourceDirName(target))
	if err := ensureRealDirectoryPath(mountRoot, src); err != nil {
		return false, fmt.Errorf("validate sticky cache source %s: %w", src, err)
	}
	hit = dirNonEmpty(src)
	if !hit {
		// A cold source populated from checkout/image files must not survive a
		// later setup failure and masquerade as a warm cache in the next job.
		defer func() {
			if err == nil {
				return
			}
			if cleanupErr := removeCacheDir(action, src); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove failed cold cache source %s: %w", src, cleanupErr))
			}
		}()
	}

	backup := strings.TrimRight(target, `\/`) + ".before-stickydisk"
	if sameDirectory(target, src) {
		action.Infof("Path %s already points at the expected sticky source", target)
		return hit, nil
	}

	liveLink, linkErr := liveUnrelatedCacheLink(target)
	if linkErr != nil {
		return hit, fmt.Errorf("inspect cache link %s: %w", target, linkErr)
	}
	if liveLink {
		return false, fmt.Errorf("cache path %s is already an unrelated junction; expected sticky source %s", target, src)
	}

	// When requested, merge the current target before moving it aside so
	// checkout or image-provided files added after a warm snapshot survive.
	if inheritTarget && dirNonEmpty(target) {
		if err := mergeTargetIntoCache(action, target, src, false); err != nil {
			// The merge is the only step that mutates a warm source; a partial
			// copy must not be snapshotted and reported as a hit next job.
			// Cold sources are removed by the deferred cleanup.
			if hit {
				if cleanupErr := removeCacheDir(action, src); cleanupErr != nil {
					err = errors.Join(err, fmt.Errorf("remove partially merged cache source %s: %w", src, cleanupErr))
				}
			}
			return false, err
		}
	}

	hasBackup := false
	if fi, statErr := os.Lstat(target); statErr == nil {
		if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			// A broken junction can only reference a detached prior volume;
			// remove it before linking the current sticky source.
			if err := os.Remove(target); err != nil {
				return hit, fmt.Errorf("failed to remove existing link %s: %w", target, err)
			}
		} else {
			// Runners are ephemeral and every failure path here restores or
			// removes its backup, so anything already at the backup path is
			// user or checkout content — refuse to destroy it.
			if _, err := os.Lstat(backup); err == nil {
				return hit, fmt.Errorf("backup path %s already exists and was not created by this action; move it aside or choose a different cache path", backup)
			} else if !os.IsNotExist(err) {
				return hit, fmt.Errorf("inspect cache backup path %s: %w", backup, err)
			}
			if err := os.Rename(target, backup); err != nil {
				return hit, fmt.Errorf("failed to move existing %s aside: %w", target, err)
			}
			hasBackup = true
			action.Infof("Moved existing %s to %s", target, backup)
		}
	} else if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return hit, fmt.Errorf("failed to create parent of %s: %w", target, err)
	}

	if err := runMklinkJunction(action, target, src); err != nil {
		// A mount failure must not hide the runner image or checkout content
		// that was moved aside to make room for the junction.
		if hasBackup {
			if restoreErr := os.Rename(backup, target); restoreErr != nil {
				return hit, errors.Join(err, fmt.Errorf("restore existing cache path %s from %s: %w", target, backup, restoreErr))
			}
		}
		return hit, err
	}
	if hasBackup && inheritTarget {
		if err := os.RemoveAll(backup); err != nil {
			action.Warningf("Could not remove cache backup %s: %v", backup, err)
		}
	}
	return hit, nil
}

// runMklinkJunction is an indirection point so unit tests can simulate
// junction-creation failure deterministically: PATH-based stubbing of cmd
// proved unreliable across Windows images (Defender quarantines freshly
// written executables, and batch-file interception did not take effect).
var runMklinkJunction = func(action *githubactions.Action, target, src string) error {
	return runLogged(action, "cmd", "/c", "mklink", "/J", target, src)
}

func mountedCacheTargets(string) ([]string, error) {
	return nil, nil
}

// isMountpoint uses mountvol so an ordinary directory on the system drive
// cannot satisfy a stale sticky-disk ready marker.
func isMountpoint(path string) bool {
	mountPath := strings.TrimRight(path, `\/`) + `\`
	return exec.Command("cmd", "/c", "mountvol", mountPath, "/L").Run() == nil
}

func mergeTargetIntoCache(_ *githubactions.Action, target, src string, _ bool) error {
	cmd := exec.Command("robocopy", robocopyMergeArgs(target, src)...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	// Robocopy exit codes 0-7 are success states (including files copied).
	if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() <= 7 {
		return nil
	}
	return fmt.Errorf("merge cache target %s into %s: %w: %s", target, src, err, strings.TrimSpace(string(out)))
}

func robocopyMergeArgs(target, src string) []string {
	// Copy junction and symbolic-link entries as links instead of traversing
	// their targets.
	// Excluding them with /XJ would silently drop linked package directories
	// when the original cache target is replaced by the sticky junction.
	return []string{target, src, "/E", "/COPY:DAT", "/DCOPY:DAT", "/SJ", "/SL", "/R:1", "/W:1"}
}

// removeCacheDir deletes a cache directory on the sticky disk. Everything on
// the volume is runner-owned on Windows.
func removeCacheDir(_ *githubactions.Action, dir string) error {
	return os.RemoveAll(dir)
}

// duCacheDir returns a "SIZE\tPATH" line for one cache directory, computed
// in-process (no du on Windows) and bounded by ctx.
func duCacheDir(ctx context.Context, target string) (string, error) {
	size, err := dirSizeBytes(ctx, target)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\t%s", humanBytes(size), target), nil
}

func dirSizeBytes(ctx context.Context, dir string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += uint64(info.Size())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func humanBytes(n uint64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fG", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}
