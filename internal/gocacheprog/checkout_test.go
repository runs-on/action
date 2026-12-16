package gocacheprog_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runs-on/action/internal/gocacheprog"
)

// gitRun runs git in dir with a fixed identity, failing the test on error.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newOrigin makes a repository with one commit of files.
func newOrigin(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	origin := filepath.Join(t.TempDir(), "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "init", "-q")
	commitFiles(t, origin, files, "init")
	return origin
}

func commitFiles(t *testing.T, repo string, files map[string]string, message string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", message)
}

func modTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// TestStampCheckout: two checkouts of the same commit, made at different
// times, get the same modification times for the same content, and a file the
// job changed keeps its own.
func TestStampCheckout(t *testing.T) {
	origin := newOrigin(t, map[string]string{
		"a.txt":               "alpha\n",
		"dir/b.txt":           "bravo\n",
		"dir/sub/c.txt":       "charlie\n",
		"dir/sub/testdata/d":  "delta\n",
		"same-content-as-a.x": "alpha\n",
		"assumed.txt":         "echo\n",
		"skipped.txt":         "foxtrot\n",
		"later.txt":           "golf\n",
		// A filter driver, which only the job's configuration defines, writes
		// one, and the other is converted to UTF-16.
		".gitattributes": "filtered.txt filter=upper\nencoded.txt working-tree-encoding=UTF-16LE\n",
		"filtered.txt":   "hotel\n",
		"encoded.txt":    "i\x00n\x00d\x00i\x00a\x00\n\x00",
		"replaced/x.txt": "xray\n",
	})
	tmp := t.TempDir()
	clone := func(name string) string {
		dir := filepath.Join(tmp, name)
		gitRun(t, tmp, "clone", "-q", origin, dir)
		return dir
	}
	first := clone("first")
	time.Sleep(20 * time.Millisecond)
	second := clone("second")
	// The second job changed files before its first go command, keeping their
	// size: git does not look at two of them for changes.
	gitRun(t, second, "update-index", "--assume-unchanged", "assumed.txt")
	gitRun(t, second, "update-index", "--skip-worktree", "skipped.txt")
	for name, content := range map[string]string{"dir/b.txt": "BRAVO\n", "assumed.txt": "ECHO\n", "skipped.txt": "FOXTROT\n"} {
		if err := os.WriteFile(filepath.Join(second, filepath.FromSlash(name)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A tracked directory became a file.
	if err := os.RemoveAll(filepath.Join(second, "replaced")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "replaced"), []byte("yankee\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Another process of the job writes a file while the checkout is stamped.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(second, "later.txt"), later, later); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{first, second} {
		// From a package directory, as the go command runs.
		n, err := gocacheprog.StampCheckout(filepath.Join(dir, "dir", "sub"), filepath.Join(tmp, "state-"+filepath.Base(dir)))
		if err != nil {
			t.Fatal(err)
		}
		want := 10
		if dir == second {
			want = 5
		}
		if n != want {
			t.Errorf("stamped %d files in %s, want %d", n, dir, want)
		}
	}

	for _, path := range []string{"a.txt", "dir/sub/c.txt", "dir/sub/testdata/d", "dir", "dir/sub", "dir/sub/testdata"} {
		one, two := modTime(t, filepath.Join(first, path)), modTime(t, filepath.Join(second, path))
		if !one.Equal(two) {
			t.Errorf("%s: %v in one checkout, %v in the other, want the same time", path, one, two)
		}
		if one.Year() >= 1990 {
			t.Errorf("%s: stamped %v, want a time before 1990", path, one)
		}
	}
	if a, same := modTime(t, filepath.Join(first, "a.txt")), modTime(t, filepath.Join(first, "same-content-as-a.x")); !a.Equal(same) {
		t.Errorf("two files with the same content got %v and %v", a, same)
	}
	if a, b := modTime(t, filepath.Join(first, "a.txt")), modTime(t, filepath.Join(first, "dir", "b.txt")); a.Equal(b) {
		t.Errorf("two files with different content got the same time %v", a)
	}
	for _, path := range []string{"filtered.txt", "encoded.txt"} {
		if converted := modTime(t, filepath.Join(first, path)); converted.Year() < 2000 {
			t.Errorf("%s, which git converts, was stamped %v, want its own time", path, converted)
		}
	}
	for _, path := range []string{"dir/b.txt", "assumed.txt", "skipped.txt", "later.txt", "replaced"} {
		if changed := modTime(t, filepath.Join(second, filepath.FromSlash(path))); changed.Year() < 2000 {
			t.Errorf("%s, which the job changed, was stamped %v, want its own time", path, changed)
		}
	}

	// Git's plumbing sees only what the job changed.
	gitRun(t, first, "diff-index", "--quiet", "HEAD", "--")
	if got := gitRun(t, second, "diff-files", "--name-only"); got != "dir/b.txt\nreplaced/x.txt\n" {
		t.Errorf("git diff-files after stamping lists %q, want only dir/b.txt and replaced/x.txt", got)
	}

	// The next go command of the job finds the checkout stamped.
	state := filepath.Join(tmp, "state-first")
	if n, err := gocacheprog.StampCheckout(first, state); n != 0 || err != nil {
		t.Errorf("stamping the same commit again: %d files, %v, want none", n, err)
	}

	// A commit that changes a file's content, not its size, gives it another
	// time once checked out.
	before := modTime(t, filepath.Join(first, "a.txt"))
	commitFiles(t, origin, map[string]string{"a.txt": "ALPHA\n"}, "same size")
	gitRun(t, first, "pull", "-q", "--ff-only")
	if n, err := gocacheprog.StampCheckout(first, state); n == 0 || err != nil {
		t.Fatalf("stamping a new commit: %d files, %v, want them stamped", n, err)
	}
	if after := modTime(t, filepath.Join(first, "a.txt")); after.Equal(before) || after.Year() >= 1990 {
		t.Errorf("a.txt with new content: %v, was %v, want another stamped time", after, before)
	}

	// Outside a work tree there is nothing to do.
	if n, err := gocacheprog.StampCheckout(t.TempDir(), filepath.Join(tmp, "state-none")); n != 0 || err != nil {
		t.Errorf("outside a work tree: %d files, %v, want 0 and no error", n, err)
	}
}

// TestStampCheckoutChecksContentAgain: a file another process writes between
// its check and its new times gets a time of its own.
func TestStampCheckoutChecksContentAgain(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "alpha\n", "b.txt": "bravo\n"})
	dir := filepath.Join(t.TempDir(), "clone")
	gitRun(t, filepath.Dir(dir), "clone", "-q", origin, dir)
	defer gocacheprog.SetBeforeChtimes(func(path string) {
		if filepath.Base(path) == "a.txt" {
			if err := os.WriteFile(path, []byte("ALPHA\n"), 0o644); err != nil {
				t.Error(err)
			}
		}
	})()
	if n, err := gocacheprog.StampCheckout(dir, t.TempDir()); n != 1 || err != nil {
		t.Errorf("stamped %d files, %v, want 1", n, err)
	}
	if a := modTime(t, filepath.Join(dir, "a.txt")); a.Year() < 2000 {
		t.Errorf("a.txt, written while it was stamped, has %v, want a time of its own", a)
	}
	if b := modTime(t, filepath.Join(dir, "b.txt")); b.Year() >= 1990 {
		t.Errorf("b.txt: %v, want a stamped time", b)
	}
}

// TestStampCheckoutRetriesALockedIndex: when another git command holds the
// index, the next go command stamps again and refreshes it.
func TestStampCheckoutRetriesALockedIndex(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "alpha\n"})
	dir := filepath.Join(t.TempDir(), "clone")
	gitRun(t, filepath.Dir(dir), "clone", "-q", origin, dir)
	state := t.TempDir()
	lock := filepath.Join(dir, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := gocacheprog.StampCheckout(dir, state); n != 1 || err != nil {
		t.Errorf("with the index locked: stamped %d files, %v, want 1", n, err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if n, err := gocacheprog.StampCheckout(dir, state); n != 1 || err != nil {
		t.Errorf("once unlocked: stamped %d files, %v, want 1", n, err)
	}
	gitRun(t, dir, "diff-index", "--quiet", "HEAD", "--")
}

// TestSharedTestThatReadsRepositoryFilesIsReused drives the real go command:
// a test that reads a file of its repository is reused by a later job on a
// fresh checkout, and runs again once that file's content changes.
func TestSharedTestThatReadsRepositoryFilesIsReused(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go command not found")
	}
	origin := newOrigin(t, map[string]string{
		"go.mod":                "module example.com/m\n\ngo 1.24\n",
		"lib/lib.go":            "package lib\n",
		"lib/testdata/word.txt": "hello\n",
		"lib/lib_test.go":       "package lib\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestWord(t *testing.T) {\n\tb, err := os.ReadFile(\"testdata/word.txt\")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tfmt.Printf(\"word=%s\", b)\n}\n",
	})
	tmp := t.TempDir()
	helper := filepath.Join(tmp, "helper")
	if out, err := exec.Command(goBin, "build", "-o", helper, "./testdata/helper").CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	srv, _ := newFakeStore()
	defer srv.Close()

	// Each job checks the repository out afresh at the same path, as a
	// runner's workspace, with its own home and temporary directory.
	workspace := filepath.Join(tmp, "workspace")
	job := func(name string) string {
		t.Helper()
		if err := os.RemoveAll(workspace); err != nil {
			t.Fatal(err)
		}
		gitRun(t, tmp, "clone", "-q", origin, workspace)
		home := filepath.Join(tmp, name)
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		stepEnv := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "ACTIONS_RUNTIME_TOKEN=") })
		cmd := exec.Command(goBin, "test", "-v", "./...")
		cmd.Dir = workspace
		cmd.Env = append(stepEnv,
			"HOME="+home,
			"RUNNER_TEMP="+home,
			"RUNS_ON_REMOTE_CACHE_URL="+strings.TrimSuffix(endpoint(srv, testID), "/gocacheprog"),
			"GOCACHEPROG="+helper+" "+gocacheprog.ShareTestResultsFlag,
			"GOCACHE="+filepath.Join(home, "gocache"),
			"GOFLAGS=",
			"GOTOOLCHAIN=local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go test in job %s: %v\n%s", name, err, out)
		}
		return string(out)
	}

	if out := job("first"); strings.Contains(out, "(cached)") || !strings.Contains(out, "word=hello") {
		t.Fatalf("the first job did not run its test:\n%s", out)
	}
	if out := job("second"); !strings.Contains(out, "(cached)") {
		t.Errorf("a job on a fresh checkout of the same commit ran the test again:\n%s", out)
	}
	commitFiles(t, origin, map[string]string{"lib/testdata/word.txt": "hallo\n"}, "same size, other content")
	if out := job("third"); strings.Contains(out, "(cached)") || !strings.Contains(out, "word=hallo") {
		t.Errorf("a job whose test reads changed content reused the old result:\n%s", out)
	}
}
