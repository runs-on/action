package gocacheprog

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// countingStore is a key/value cache that counts requests by kind of object.
type countingStore struct {
	mu   sync.Mutex
	data map[string][]byte
	gets map[string]int
	puts map[string]int
}

func kind(key string) string {
	for _, k := range []string{"packs", "lists"} {
		if strings.Contains(key, "/"+k+"/") {
			return k
		}
	}
	return "entries"
}

func newCountingStore(t *testing.T) (*countingStore, string) {
	s := &countingStore{data: map[string][]byte{}, gets: map[string]int{}, puts: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Method == http.MethodPut {
			s.puts[kind(r.URL.Path)]++
			s.data[r.URL.Path] = body
			return
		}
		s.gets[kind(r.URL.Path)]++
		data, ok := s.data[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func (s *countingStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.gets)
	clear(s.puts)
}

func (s *countingStore) edit(f func(key string, data []byte) []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, data := range s.data {
		if data = f(key, data); data == nil {
			delete(s.data, key)
		} else {
			s.data[key] = data
		}
	}
}

func action(n int) []byte {
	sum := sha256.Sum256(binary.BigEndian.AppendUint32(nil, uint32(n)))
	return sum[:]
}

// dirIndex is a package index as the go command stores one.
func dirIndex(packages uint32, content string) []byte {
	out := append([]byte("go index v2\n"), 0, 0, 0, 0)
	return append(binary.LittleEndian.AppendUint32(out, packages), content...)
}

// runJob is one run of a job: it prefetches, asks for each output, stores the
// ones it does not find, and saves its list.
func runJob(t *testing.T, endpoint string, share bool, outputs map[int][]byte) (missed, saved int) {
	t.Helper()
	opts := Options{Dir: t.TempDir(), Endpoint: endpoint, Namespace: "test", ShareTestResults: share}
	if err := Prefetch(opts, "job"); err != nil {
		t.Fatal(err)
	}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	for n, body := range outputs {
		entry, ok, err := c.Get(action(n))
		if err != nil {
			t.Fatal(err)
		}
		id := sha256.Sum256(body)
		if ok {
			if !bytes.Equal(entry.OutputID, id[:]) {
				t.Fatalf("entry %d has output %x, want %x", n, entry.OutputID, id)
			}
			continue
		}
		missed++
		if _, err := c.Put(action(n), id[:], body); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Close()
	saved, err = SaveList(opts, "job")
	if err != nil {
		t.Fatal(err)
	}
	return missed, saved
}

func outputs(n int) map[int][]byte {
	out := map[int][]byte{0: bytes.Repeat([]byte("large"), maxPackedOutput)}
	for i := 1; i < n; i++ {
		out[i] = append([]byte("small output "), action(i)...)
	}
	return out
}

func TestNextRunFetchesPacksInsteadOfEntries(t *testing.T) {
	store, endpoint := newCountingStore(t)
	build := outputs(500)
	if missed, _ := runJob(t, endpoint, false, build); missed != 500 {
		t.Fatalf("the first run missed %d entries, want 500", missed)
	}
	if store.puts["entries"] != 500 || store.puts["packs"] != 1 {
		t.Fatalf("the first run stored %v, want every entry on its own and one pack", store.puts)
	}

	store.reset()
	if missed, saved := runJob(t, endpoint, false, build); missed != 0 || saved != 0 {
		t.Errorf("an unchanged run missed %d entries and saved %d, want 0 and 0", missed, saved)
	}
	if store.gets["entries"] != 1 || store.gets["packs"] != 1 || len(store.puts) != 0 {
		t.Errorf("an unchanged run made GETs %v and PUTs %v, want the large entry, one pack, the list and no PUT", store.gets, store.puts)
	}

	// A change stores the new entry, and small packs do not pile up.
	for i := range 5 {
		build[1000+i] = append([]byte("changed output "), action(i)...)
		if missed, _ := runJob(t, endpoint, false, build); missed != 1 {
			t.Fatalf("change %d missed %d entries, want 1", i, missed)
		}
	}
	store.reset()
	runJob(t, endpoint, false, build)
	if store.gets["packs"] != 1 || store.gets["entries"] != 1 {
		t.Errorf("a run after five changes made GETs %v, want one pack and the large entry", store.gets)
	}
}

func TestLostOrDamagedPackFallsBackToEntries(t *testing.T) {
	for name, damage := range map[string]func([]byte) []byte{
		"expired": func([]byte) []byte { return nil },
		"cut":     func(data []byte) []byte { return data[:len(data)/2] },
		"cut after a record": func(data []byte) []byte {
			return data[:packRecordHeaderSize+binary.BigEndian.Uint64(data[actionIDSize:])]
		},
		"changed": func(data []byte) []byte {
			data = bytes.Clone(data)
			data[len(data)-1] ^= 1
			return data
		},
		"not a pack": func([]byte) []byte { return bytes.Repeat([]byte{0xff}, 100) },
	} {
		t.Run(name, func(t *testing.T) {
			store, endpoint := newCountingStore(t)
			build := outputs(50)
			runJob(t, endpoint, false, build)
			store.edit(func(key string, data []byte) []byte {
				if kind(key) == "packs" {
					return damage(data)
				}
				return data
			})
			if missed, _ := runJob(t, endpoint, false, build); missed != 0 {
				t.Errorf("a run with a damaged pack missed %d entries, want 0: each is stored on its own", missed)
			}
			// That run stored a whole pack again.
			store.reset()
			if missed, saved := runJob(t, endpoint, false, build); missed != 0 || saved != 0 {
				t.Errorf("the run after it missed %d entries and saved %d, want 0 and 0", missed, saved)
			}
			if store.gets["packs"] != 1 || store.gets["entries"] != 1 {
				t.Errorf("the run after it made GETs %v, want one pack and the large entry", store.gets)
			}
		})
	}
}

// A list saved before there were packs is used once, then replaced.
func TestListWithoutPacksIsReplaced(t *testing.T) {
	store, endpoint := newCountingStore(t)
	build := outputs(50)
	runJob(t, endpoint, false, build)
	var ids []byte
	for n := range build {
		ids = append(ids, action(n)...)
	}
	store.edit(func(key string, data []byte) []byte {
		if kind(key) != "entries" {
			return nil
		}
		return data
	})
	store.mu.Lock()
	store.data["/"+unpackedListPath(Options{Namespace: "test"}, "job")] = ids
	store.mu.Unlock()

	if missed, saved := runJob(t, endpoint, false, build); missed != 0 || saved != 50 {
		t.Errorf("the first run with packs missed %d entries and saved %d, want 0 and 50", missed, saved)
	}
	store.reset()
	runJob(t, endpoint, false, build)
	if store.gets["packs"] != 1 || store.gets["entries"] != 1 || len(store.puts) != 0 {
		t.Errorf("the next run made GETs %v and PUTs %v, want one pack, the large entry and no PUT", store.gets, store.puts)
	}
}

func TestTestRecordsStayOutOfPacks(t *testing.T) {
	store, endpoint := newCountingStore(t)
	build := map[int][]byte{1: []byte("compiled package"), 2: []byte("# test log\ngetenv HOME\n")}
	runJob(t, endpoint, true, build)
	if store.contains("packs", testLogMagic) || !store.contains("packs", build[1]) {
		t.Error("want a pack with the compiled package and without the test record")
	}
	if missed, _ := runJob(t, endpoint, true, build); missed != 0 {
		t.Errorf("a job that shares test results missed %d entries, want 0", missed)
	}
	if missed, _ := runJob(t, endpoint, false, build); missed != 1 {
		t.Errorf("a job that does not share test results missed %d entries, want 1: the test record", missed)
	}
}

func TestIndexesOfACheckoutAreNotStoredOneByOne(t *testing.T) {
	store, endpoint := newCountingStore(t)
	build := map[int][]byte{1: []byte("compiled package"), 2: dirIndex(1, "toolchain"), 3: dirIndex(4, "module"), 4: dirIndex(1, "checkout 1")}
	runJob(t, endpoint, false, build)
	if store.puts["entries"] != 2 {
		t.Errorf("stored %d entries, want 2: the package and the module's index", store.puts["entries"])
	}
	// The next checkout has other file times, so another key for its index.
	store.reset()
	delete(build, 4)
	build[5] = dirIndex(1, "checkout 2")
	if missed, saved := runJob(t, endpoint, false, build); missed != 1 || saved != 0 || len(store.puts) != 0 {
		t.Errorf("the next checkout missed %d entries, saved %d and made PUTs %v, want 1, 0 and none", missed, saved, store.puts)
	}
}

func put(t *testing.T, c *Cache, n int, body []byte) {
	t.Helper()
	id := sha256.Sum256(body)
	if _, err := c.Put(action(n), id[:], body); err != nil {
		t.Fatal(err)
	}
}

func openCache(t *testing.T, opts Options) *Cache {
	t.Helper()
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (s *countingStore) contains(kinds string, content []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, data := range s.data {
		if kind(key) == kinds && bytes.Contains(data, content) {
			return true
		}
	}
	return false
}

// A job's steps can stop sharing test results: what its tests print from then
// on stays on local disk, though the job used the same entries before.
func TestLocalTestRecordsAreNotPacked(t *testing.T) {
	store, endpoint := newCountingStore(t)
	opts := Options{Dir: t.TempDir(), Endpoint: endpoint, Namespace: "test", ShareTestResults: true}
	c := openCache(t, opts)
	put(t, c, 1, []byte("compiled package"))
	put(t, c, 2, []byte("shared\nok  \texample.com/m\t0.01s\n"))
	_ = c.Close()
	opts.ShareTestResults = false
	c = openCache(t, opts)
	put(t, c, 2, []byte("private\nok  \texample.com/m\t0.02s\n"))
	_ = c.Close()
	if _, err := SaveList(opts, "job"); err != nil {
		t.Fatal(err)
	}
	if store.contains("packs", []byte("private")) {
		t.Error("a pack holds what a test printed in a job that does not share test results")
	}
	if !store.contains("packs", []byte("compiled package")) {
		t.Error("no pack holds the compiled package")
	}
}

// The go command rewrites some records under the same action ID: the log of
// what a test read, and an empty record that a coverage profile replaces. The
// next run must get the last one.
func TestNextRunGetsTheLastOutput(t *testing.T) {
	_, endpoint := newCountingStore(t)
	build := filler(map[int][]byte{1: []byte("# test log\ngetenv OLD\n"), 3: {}})
	runJob(t, endpoint, true, build)

	opts := Options{Dir: t.TempDir(), Endpoint: endpoint, Namespace: "test", ShareTestResults: true}
	if err := Prefetch(opts, "job"); err != nil {
		t.Fatal(err)
	}
	c := openCache(t, opts)
	for n := range build {
		if _, ok, _ := c.Get(action(n)); !ok {
			t.Fatalf("entry %d missed", n)
		}
	}
	last := []byte("# test log\ngetenv NEW\n")
	put(t, c, 1, last)
	put(t, c, 2, []byte("ok  \texample.com/m\t0.01s\n"))
	put(t, c, 3, []byte("mode: set\n"))
	_ = c.Close()
	if _, err := SaveList(opts, "job"); err != nil {
		t.Fatal(err)
	}

	build[1] = last
	build[2] = []byte("ok  \texample.com/m\t0.01s\n")
	build[3] = []byte("mode: set\n")
	if missed, saved := runJob(t, endpoint, true, build); missed != 0 || saved != 0 {
		t.Errorf("the next run missed %d entries and saved %d, want 0 and 0", missed, saved)
	}
}

// An index too large for a pack is stored on its own, so the list never names
// an entry that is stored nowhere.
func TestLargeIndexIsStoredOnItsOwn(t *testing.T) {
	store, endpoint := newCountingStore(t)
	build := map[int][]byte{1: []byte("compiled package"), 2: append(dirIndex(1, ""), make([]byte, maxPackedOutput)...)}
	runJob(t, endpoint, false, build)
	store.reset()
	if missed, saved := runJob(t, endpoint, false, build); missed != 0 || saved != 0 || len(store.puts) != 0 {
		t.Errorf("an unchanged run missed %d entries, saved %d and made PUTs %v, want 0, 0 and none", missed, saved, store.puts)
	}
}

// filler makes a pack large enough to be kept.
func filler(build map[int][]byte) map[int][]byte {
	for i := range 60 {
		build[100+i] = bytes.Repeat(action(i), maxPackedOutput/actionIDSize)
	}
	return build
}

// The go command does not wait for the prefetch: what it stores meanwhile is
// newer than what a pack brings later.
func TestPrefetchKeepsWhatTheJobStored(t *testing.T) {
	for name, old := range map[string][]byte{"packed": {}, "test log": []byte("# test log\ngetenv OLD\n")} {
		t.Run(name, func(t *testing.T) {
			_, endpoint := newCountingStore(t)
			runJob(t, endpoint, true, filler(map[int][]byte{1: old}))
			opts := Options{Dir: t.TempDir(), Endpoint: endpoint, Namespace: "test", ShareTestResults: true}
			c := openCache(t, opts)
			last := []byte("# test log\ngetenv NEW\n")
			put(t, c, 1, last)
			if err := Prefetch(opts, "job"); err != nil {
				t.Fatal(err)
			}
			entry, ok, _ := c.Get(action(1))
			if want := sha256.Sum256(last); !ok || !bytes.Equal(entry.OutputID, want[:]) {
				t.Errorf("the prefetch replaced what the job stored: found %v, output %x", ok, entry.OutputID)
			}
			_ = c.Close()
		})
	}
}

// A test that runs again after go clean -testcache can print the same. The go
// command expires results by their time, so the next run needs the new one.
func TestNextRunGetsTheTimeOfARepeatedTestResult(t *testing.T) {
	_, endpoint := newCountingStore(t)
	result := []byte("ok  \texample.com/m\t0.01s\n")
	build := filler(map[int][]byte{1: result})
	runJob(t, endpoint, true, build)

	open := func() (Options, *Cache) {
		opts := Options{Dir: t.TempDir(), Endpoint: endpoint, Namespace: "test", ShareTestResults: true}
		if err := Prefetch(opts, "job"); err != nil {
			t.Fatal(err)
		}
		c := openCache(t, opts)
		for n := range build {
			if _, ok, _ := c.Get(action(n)); !ok {
				t.Fatalf("entry %d missed", n)
			}
		}
		return opts, c
	}
	opts, c := open()
	expired := time.Now()
	put(t, c, 1, result)
	_ = c.Close()
	if _, err := SaveList(opts, "job"); err != nil {
		t.Fatal(err)
	}
	_, c = open()
	if entry, _, _ := c.Get(action(1)); entry.Time.Before(expired) {
		t.Errorf("the next run got the result stored at %v, before the results expired at %v", entry.Time, expired)
	}
	_ = c.Close()
}
