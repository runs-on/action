package stickydisk

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-githubactions"
)

func lowSpaceStats() diskStats {
	gb := uint64(1 << 30)
	return diskStats{totalBytes: 158 * gb, freeBytes: 30 * gb, totalInodes: 1000, freeInodes: 850}
}

func TestWarnOnPressureSkipsBreakdownForSingleCacheDir(t *testing.T) {
	mountRoot := t.TempDir()
	buildkitRoot := filepath.Join(mountRoot, "buildkit", "root")
	if err := os.MkdirAll(buildkitRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	summaryFile := filepath.Join(t.TempDir(), "summary")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)
	t.Setenv(stickyDiskSkipSaveFileEnv, "")

	var logs bytes.Buffer
	action := githubactions.New(githubactions.WithWriter(&logs))
	duCalls := 0
	warnOnPressureWith(
		action,
		mountRoot,
		false,
		func(string) (diskStats, error) { return lowSpaceStats(), nil },
		func(context.Context, string) (string, error) {
			duCalls++
			return "", errors.New("du should not be called for a single cache dir")
		},
		time.Second,
	)

	if duCalls != 0 {
		t.Fatalf("duDir called %d times for a single cache dir, want 0", duCalls)
	}
	if !strings.Contains(logs.String(), "::warning::Sticky disk is running low on space") {
		t.Fatalf("expected low-space warning, got:\n%s", logs.String())
	}
	summary, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(summary), buildkitRoot) {
		t.Fatalf("step summary missing single cache dir %q:\n%s", buildkitRoot, summary)
	}
}

func TestWarnOnPressureSkipsBreakdownWhenRestoreOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		restoreArg  bool
		writeMarker bool
	}{
		{name: "restoreOnly flag", restoreArg: true},
		{name: "skip-save marker from another step", writeMarker: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mountRoot := t.TempDir()
			for _, dir := range []string{
				filepath.Join(mountRoot, "mounts", "go"),
				filepath.Join(mountRoot, "buildkit", "root"),
				gitMirrorDir(mountRoot),
			} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			marker := filepath.Join(mountRoot, ".runs-on-skip-save")
			t.Setenv(stickyDiskSkipSaveFileEnv, marker)
			if tc.writeMarker {
				if err := os.WriteFile(marker, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			summaryFile := filepath.Join(t.TempDir(), "summary")
			t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

			var logs bytes.Buffer
			action := githubactions.New(githubactions.WithWriter(&logs))
			duCalls := 0
			warnOnPressureWith(
				action,
				mountRoot,
				tc.restoreArg,
				func(string) (diskStats, error) { return lowSpaceStats(), nil },
				func(context.Context, string) (string, error) {
					duCalls++
					return "", errors.New("du should not be called on restore-only jobs")
				},
				time.Second,
			)

			if duCalls != 0 {
				t.Fatalf("duDir called %d times on restore-only job, want 0", duCalls)
			}
			if strings.Contains(logs.String(), "snapshotted as-is") {
				t.Fatalf("restore-only warning falsely claimed volume is snapshotted:\n%s", logs.String())
			}
			if !strings.Contains(logs.String(), "restore-only (sticky_save: false)") {
				t.Fatalf("restore-only warning missing restore-only note:\n%s", logs.String())
			}
			summary, err := os.ReadFile(summaryFile)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(summary), "restore-only") {
				t.Fatalf("step summary missing restore-only note:\n%s", summary)
			}
		})
	}
}

func TestWarnOnPressureMeasuresMultipleCachesWithBuildkitLastAndHandlesTimeouts(t *testing.T) {
	mountRoot := t.TempDir()
	goDir := filepath.Join(mountRoot, "mounts", "go")
	gitDir := gitMirrorDir(mountRoot)
	buildkitRoot := filepath.Join(mountRoot, "buildkit", "root")
	for _, dir := range []string{goDir, gitDir, buildkitRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	summaryFile := filepath.Join(t.TempDir(), "summary")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)
	t.Setenv(stickyDiskSkipSaveFileEnv, "")

	var order []string
	var logs bytes.Buffer
	action := githubactions.New(githubactions.WithWriter(&logs))
	warnOnPressureWith(
		action,
		mountRoot,
		false,
		func(string) (diskStats, error) { return lowSpaceStats(), nil },
		func(ctx context.Context, target string) (string, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("duDir called without deadline for %s", target)
			}
			order = append(order, target)
			switch target {
			case goDir:
				return "4.2G\t" + goDir, nil
			case gitDir:
				return "1.1G\t" + gitDir, nil
			case buildkitRoot:
				return "", context.DeadlineExceeded
			default:
				return "", errors.New("unexpected target")
			}
		},
		time.Second,
	)

	wantOrder := []string{goDir, gitDir, buildkitRoot}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("duDir order = %v, want %v", order, wantOrder)
	}
	summary, err := os.ReadFile(summaryFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(summary)
	for _, want := range []string{
		"4.2G\t" + goDir,
		"1.1G\t" + gitDir,
		"(timed out)\t" + buildkitRoot,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("step summary missing %q:\n%s", want, got)
		}
	}
}

func TestWarnOnPressureDoesNothingWhenNotUnderPressure(t *testing.T) {
	mountRoot := t.TempDir()
	for _, dir := range []string{
		filepath.Join(mountRoot, "mounts", "go"),
		filepath.Join(mountRoot, "buildkit", "root"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	summaryFile := filepath.Join(t.TempDir(), "summary")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryFile)

	gb := uint64(1 << 30)
	healthy := diskStats{totalBytes: 100 * gb, freeBytes: 50 * gb, totalInodes: 1000, freeInodes: 900}
	var logs bytes.Buffer
	action := githubactions.New(githubactions.WithWriter(&logs))
	duCalls := 0
	warnOnPressureWith(
		action,
		mountRoot,
		false,
		func(string) (diskStats, error) { return healthy, nil },
		func(context.Context, string) (string, error) {
			duCalls++
			return "", nil
		},
		time.Second,
	)

	if duCalls != 0 {
		t.Fatalf("duDir called %d times on healthy volume, want 0", duCalls)
	}
	if strings.Contains(logs.String(), "::warning::") {
		t.Fatalf("unexpected warning on healthy volume:\n%s", logs.String())
	}
	if _, err := os.Stat(summaryFile); !os.IsNotExist(err) {
		t.Fatalf("unexpected step summary on healthy volume: %v", err)
	}
}
