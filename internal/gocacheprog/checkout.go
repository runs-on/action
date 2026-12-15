package gocacheprog

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The go command keys a file that a test opened on its size, mode and
// modification time, not its content, and caches no test that read a file
// written in the last two seconds (cmd/go/internal/test, hashOpen). Git keeps
// no modification times: every checkout gives every file a new one, so a test
// that reads a file of its repository (a fixture, a golden file, a template)
// would never be reused by another job (golang/go#58571).
//
// Before the go command looks a test up, StampCheckout gives each tracked file
// that the job did not change a modification time derived from its git object
// id, and each tracked directory one derived from its tree id: the same
// content gets the same time in every job, and other content another one. The
// go command compares these times for equality, so it never reuses a result
// for content it did not see. Tools that compare times by order instead, such
// as make or Cargo, would take a changed file for an old one and could keep an
// output restored from a cache: only jobs that share test results stamp.

const (
	// stampBase is 1980-01-01T00:00:00Z: stamped files are far older than the
	// go command's two-second cutoff.
	stampBase = 315532800
	// stampSpan keeps the stamped seconds before 1989.
	stampSpan = 1 << 28
)

// stampTime derives a modification time from a git object id, SHA-1 or
// SHA-256 in hex: the seconds from its first 4 bytes, the nanoseconds from the
// next 4.
func stampTime(objectID string) (time.Time, error) {
	if len(objectID) < 16 {
		return time.Time{}, fmt.Errorf("object id %q is too short", objectID)
	}
	raw, err := hex.DecodeString(objectID[:16])
	if err != nil {
		return time.Time{}, fmt.Errorf("object id %q: %w", objectID, err)
	}
	secs := stampBase + int64(binary.BigEndian.Uint32(raw[:4])%stampSpan)
	nsec := int64(binary.BigEndian.Uint32(raw[4:8]) % 1_000_000_000)
	return time.Unix(secs, nsec), nil
}

// errNotWorkTree means dir is not in a git work tree with a commit, or git is
// missing: there is nothing to stamp.
var errNotWorkTree = errors.New("not in a git work tree")

// StampCheckout stamps the git work tree that holds dir, once for each commit
// it has checked out: a marker in stateDir, the job's own directory, records
// the commit stamped. It returns how many files it stamped, 0 when the work
// tree was already stamped or dir is not in one.
func StampCheckout(dir, stateDir string) (int, error) {
	top, head, err := workTree(dir)
	if errors.Is(err, errNotWorkTree) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	sum := sha256.Sum256([]byte(top))
	marker := filepath.Join(stateDir, "stamped-"+hex.EncodeToString(sum[:8]))
	if done, err := os.ReadFile(marker); err == nil && string(done) == head {
		return 0, nil
	}

	// A file written from now on, by another process of the job, may be
	// missing from the list of changed files: it keeps its own time.
	start := time.Now()
	modified, err := git(top, "ls-files", "--modified", "-z")
	if err != nil {
		return 0, err
	}
	changed := map[string]bool{}
	for _, path := range bytes.Split(modified, []byte{0}) {
		changed[string(path)] = true
	}

	// One record per index entry: "<tag> <mode> <object id> <stage>\t<path>".
	index, err := git(top, "ls-files", "--stage", "-v", "-z")
	if err != nil {
		return 0, err
	}
	var paths, objectIDs []string
	for _, record := range bytes.Split(index, []byte{0}) {
		meta, path, ok := strings.Cut(string(record), "\t")
		if !ok || changed[path] {
			continue
		}
		fields := strings.Fields(meta)
		// Regular files only: links and submodules are not the content of
		// their entry, and a conflicted path has no single one. Git does not
		// look at a file marked assume-unchanged (tag "h") or skip-worktree
		// ("S"), so --modified does not list it when the job changed it.
		if len(fields) != 4 || fields[0] != "H" || fields[3] != "0" || (fields[1] != "100644" && fields[1] != "100755") {
			continue
		}
		paths = append(paths, path)
		objectIDs = append(objectIDs, fields[2])
	}

	// A filter driver (Git LFS, one of the job's own) writes what the job's
	// configuration makes of the object: the object id does not name the
	// file's content.
	filtered, err := filteredPaths(top, paths)
	if err != nil {
		return 0, err
	}
	stamped := 0
	for i, path := range paths {
		if !filtered[path] && stampPath(filepath.Join(top, filepath.FromSlash(path)), objectIDs[i], start) {
			stamped++
		}
	}

	// A test that lists a directory hashes the directory's stat too. Untracked
	// entries in it keep their own times, which the go command hashes as well.
	trees, err := git(top, "ls-tree", "-r", "-t", "-z", "HEAD")
	if err != nil {
		return stamped, err
	}
	for _, record := range bytes.Split(trees, []byte{0}) {
		meta, path, ok := strings.Cut(string(record), "\t")
		if !ok {
			continue
		}
		// "<mode> <type> <object id>"
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "tree" {
			continue
		}
		stampPath(filepath.Join(top, filepath.FromSlash(path)), fields[2], start)
	}

	// Git's index still holds the times of the checkout: without a refresh,
	// git diff-index and diff-files would list every stamped file as changed.
	// It rereads them once, as the job's next git status would. Its error,
	// such as a lock held by another git command, only leaves that to git.
	_, _ = git(top, "update-index", "-q", "--refresh")

	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return stamped, err
	}
	// A marker read while another go command writes it does not match, and
	// that command only stamps again.
	return stamped, os.WriteFile(marker, []byte(head), 0o644)
}

// stampPath sets path's times from objectID. A path the job deleted, changed
// since start or cannot change keeps its times: the go command then sees what
// the job did.
func stampPath(path, objectID string, start time.Time) bool {
	at, err := stampTime(objectID)
	if err != nil {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.ModTime().Before(start) {
		return false
	}
	return os.Chtimes(path, at, at) == nil
}

// workTree returns the top of the git work tree that holds dir and the commit
// it has checked out.
func workTree(dir string) (top, head string, err error) {
	out, err := git(dir, "rev-parse", "--show-toplevel", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", errNotWorkTree, err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return "", "", fmt.Errorf("%w: git rev-parse printed %q", errNotWorkTree, out)
	}
	return filepath.FromSlash(lines[0]), lines[1], nil
}

// filteredPaths returns the paths that have a filter driver.
func filteredPaths(top string, paths []string) (map[string]bool, error) {
	filtered := map[string]bool{}
	if len(paths) == 0 {
		return filtered, nil
	}
	var input bytes.Buffer
	for _, path := range paths {
		input.WriteString(path)
		input.WriteByte(0)
	}
	out, err := gitWithInput(top, &input, "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return nil, err
	}
	// "<path>\0filter\0<value>\0" for each path; a driver is a name.
	records := bytes.Split(out, []byte{0})
	for i := 0; i+2 < len(records); i += 3 {
		switch string(records[i+2]) {
		case "unspecified", "unset", "set":
		default:
			filtered[string(records[i])] = true
		}
	}
	return filtered, nil
}

// git runs git in dir and returns its standard output.
func git(dir string, args ...string) ([]byte, error) {
	return gitWithInput(dir, nil, args...)
}

// gitWithInput runs git in dir with input on its standard input.
func gitWithInput(dir string, input io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = input
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
