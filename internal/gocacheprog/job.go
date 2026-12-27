package gocacheprog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A job keeps these files next to its local entries: the journal of the
// action IDs its go commands used (concatenated, 32 bytes each), and the list
// its prefetch downloaded, written once the prefetch is over. An empty third file marks a list the prefetch could not bring whole.
const (
	usedFile       = "used"
	prefetchedFile = "prefetched"
	staleFile      = "stale"
)

// ListKey names the list of entries a job used, which the job's next run
// prefetches. The go command does not tell the helper what it builds, but a
// job runs the same go commands from one run to the next, and GitHub names
// it: the runtime token's orch_id claim is "<run>.<job>.<matrix leg>".
// Without that claim the job's key in its workflow stands in, and the legs of
// a matrix share a list.
func ListKey(token string) string {
	job := jobFromToken(token)
	if job == "" {
		job = os.Getenv("GITHUB_JOB")
	}
	workflow, _, _ := strings.Cut(os.Getenv("GITHUB_WORKFLOW_REF"), "@")
	identity := strings.Join([]string{workflow, job, os.Getenv("RUNNER_OS"), os.Getenv("RUNNER_ARCH")}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:8])
}

func jobFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		OrchID string `json:"orch_id"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	_, job, _ := strings.Cut(claims.OrchID, ".")
	return job
}

// listPath is where a job's list is stored. Each save replaces it.
func listPath(opts Options, listKey string) string {
	return opts.Namespace + "/lists/" + listKey + "-packed"
}

// unpackedListPath is where versions without packs stored a job's list: the
// action IDs alone.
func unpackedListPath(opts Options, listKey string) string {
	return opts.Namespace + "/lists/" + listKey
}

// readRemote returns a whole remote object, or ok=false when there is none.
func (c *Cache) readRemote(key string) (data []byte, ok bool, err error) {
	body, ok, err := c.remote.open(c.ctx, key)
	if err != nil || !ok {
		return nil, false, err
	}
	defer func() { _ = body.Close() }()
	data, err = io.ReadAll(body)
	return data, err == nil, err
}

// listUploadTimeout bounds the upload of a job's list, which the action's
// post step waits for: a cache that stops answering must not hold up the end
// of the job for the HTTP client's five-minute limit.
var listUploadTimeout = 30 * time.Second

// packUploadTimeout bounds the upload of a job's new packs.
const packUploadTimeout = 2 * time.Minute

// Prefetch downloads the entries the job's previous run used, so its go
// commands find them on local disk instead of asking for them one at a time.
// The action starts it in the background when the job starts.
func Prefetch(opts Options, listKey string) error {
	c, err := New(opts)
	if err != nil {
		return err
	}
	defer c.cancel()
	if c.remote == nil {
		return nil
	}
	list, ok, err := c.readRemote(listPath(opts, listKey))
	if err != nil {
		return err
	}
	previous := decodeList(list)
	var missed atomic.Bool
	if !ok {
		// A version without packs may have saved a list. The post step
		// replaces it with one that has them.
		ids, ok, err := c.readRemote(unpackedListPath(opts, listKey))
		if err != nil {
			return err
		}
		if ok {
			previous.singles = splitIDs(ids)
			list = previous.encode()
			missed.Store(true)
		}
	}
	sem := make(chan struct{}, c.opts.Concurrency)
	var wg sync.WaitGroup
	start := func(f func() bool) {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if !f() {
				missed.Store(true)
			}
		})
	}
	for _, id := range previous.packs {
		start(func() bool { return c.fetchPack(id) == nil })
	}
	for _, id := range previous.singles {
		start(func() bool { return c.fetch(id[:]) })
	}
	wg.Wait()
	// What a pack did not bring is still stored on its own.
	for _, id := range previous.packed {
		if _, _, ok := c.disk.get(id[:]); !ok {
			start(func() bool { return c.fetch(id[:]) })
		}
	}
	wg.Wait()
	// A list with entries that are gone, or that this job may not use (the
	// test records of a run that shared them), costs every run a lookup per
	// such entry: the post step replaces it.
	if missed.Load() {
		if err := os.WriteFile(filepath.Join(opts.Dir, staleFile), nil, 0o644); err != nil {
			return err
		}
	}
	// Written even when empty: the post step compares what the job used with
	// it.
	_, err = c.disk.writeAtomically(filepath.Join(opts.Dir, prefetchedFile), bytes.NewReader(list), nil)
	return err
}

// SaveList saves the entries the job's go commands used, in the order they
// first used them, for the job's next run to prefetch. It returns how many it
// saved. Each save replaces the job's list. A job that only used entries it
// prefetched saves nothing, so a job that keeps running unchanged does not add a list per run;
// the entries it no longer uses stay in its list until a run uses a new one.
// A list the prefetch could not bring whole is replaced. The small entries
// that are not in a pack yet go into new ones first.
func SaveList(opts Options, listKey string) (int, error) {
	if opts.Endpoint == "" {
		return 0, nil
	}
	journal, _ := os.ReadFile(filepath.Join(opts.Dir, usedFile))
	prefetched, _ := os.ReadFile(filepath.Join(opts.Dir, prefetchedFile))
	previous := decodeList(prefetched)
	known := map[[actionIDSize]byte]bool{}
	for _, id := range slices.Concat(previous.singles, previous.packed) {
		known[id] = true
	}
	disk, err := newDiskStore(opts.Dir)
	if err != nil {
		return 0, err
	}
	var used [][actionIDSize]byte
	seen := map[[actionIDSize]byte]bool{}
	changed := false
	for i := 0; i+actionIDSize <= len(journal); i += actionIDSize {
		id := [actionIDSize]byte(journal[i : i+actionIDSize])
		if seen[id] {
			continue
		}
		seen[id] = true
		// An entry that was shared earlier in the job may since have been
		// replaced by a test record that must stay on local disk.
		if _, local, ok := disk.get(id[:]); ok && local {
			continue
		}
		used = append(used, id)
		// A new index of a source directory alone does not replace a list:
		// every checkout has new ones.
		changed = changed || !known[id] && (len(known) == 0 || !disk.isDirIndex(id[:]))
	}
	stale := filepath.Join(opts.Dir, staleFile)
	if _, err := os.Stat(stale); err == nil {
		changed = true
	}
	next, add, outdated := planPacks(opts, disk, previous.packs, used)
	if !changed && !outdated || len(used) == 0 {
		return 0, nil
	}
	client := newStoreClient(opts.Endpoint)
	packCtx, cancelPacks := context.WithTimeout(context.Background(), packUploadTimeout)
	defer cancelPacks()
	packs, err := writePacks(opts, disk, func(key string, body io.Reader, size int64) error {
		return client.put(packCtx, key, body, size)
	}, add)
	if err != nil {
		return 0, err
	}
	next.packs = append(next.packs, packs...)
	list := next.encode()
	ctx, cancel := context.WithTimeout(context.Background(), listUploadTimeout)
	defer cancel()
	if err := client.put(ctx, listPath(opts, listKey), bytes.NewReader(list), int64(len(list))); err != nil {
		return 0, err
	}
	// A second runs-on/action step in the job has nothing more to save.
	_ = os.WriteFile(filepath.Join(opts.Dir, prefetchedFile), list, 0o644)
	_ = os.Remove(stale)
	return len(used), nil
}
