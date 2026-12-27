package gocacheprog

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Most entries of a Go build are small, and fetching them one by one costs a
// request each. A job's post step also stores the small entries it used in a
// few packs, which its next run downloads whole. Entries keep their own key,
// so other jobs still find each one.
//
// A pack is a sequence of records: the 32-byte action ID, the size of what
// follows (8 bytes), then the entry as stored under its own key. Packs are
// named after their content and never change.
const (
	// maxPackedOutput keeps large outputs out of packs: they are few, so
	// packing them saves no request, and each job would store a copy.
	maxPackedOutput = 256 << 10
	// maxPackSize splits what a job uses into packs that download in parallel.
	maxPackSize = 32 << 20
	// minPackSize is the size under which a pack is merged into the next one
	// written, so that small changes do not add up to many packs.
	minPackSize = 8 << 20

	packRecordHeaderSize = actionIDSize + 8

	// A local pack index holds, for each record, its header and output ID.
	packIndexRecordSize = packRecordHeaderSize + outputIDSize
)

// A job's list holds the magic header, the number of packs and of single
// entries (4 bytes each), then the 32-byte names of the packs, the action IDs
// of the entries stored on their own only, and those of the packed ones.
var listMagic = []byte("RGL2")

type jobList struct {
	packs   [][sha256.Size]byte
	singles [][actionIDSize]byte
	packed  [][actionIDSize]byte
}

func (l jobList) encode() []byte {
	out := binary.BigEndian.AppendUint32(bytes.Clone(listMagic), uint32(len(l.packs)))
	out = binary.BigEndian.AppendUint32(out, uint32(len(l.singles)))
	for _, ids := range [][][32]byte{l.packs, l.singles, l.packed} {
		for _, id := range ids {
			out = append(out, id[:]...)
		}
	}
	return out
}

func decodeList(data []byte) jobList {
	var l jobList
	rest, ok := bytes.CutPrefix(data, listMagic)
	if !ok || len(rest) < 8 {
		return l
	}
	packs, singles := int(binary.BigEndian.Uint32(rest)), int(binary.BigEndian.Uint32(rest[4:]))
	ids := splitIDs(rest[8:])
	if packs+singles > len(ids) {
		return l
	}
	l.packs, l.singles, l.packed = ids[:packs], ids[packs:packs+singles], ids[packs+singles:]
	return l
}

// splitIDs splits concatenated 32-byte IDs.
func splitIDs(data []byte) [][32]byte {
	var ids [][32]byte
	for ; len(data) >= 32; data = data[32:] {
		ids = append(ids, [32]byte(data))
	}
	return ids
}

func packPath(opts Options, id [sha256.Size]byte) string {
	return opts.Namespace + "/packs/" + hex.EncodeToString(id[:])
}

// packIndexPath is the local list of the entries a downloaded pack holds,
// which the post step reads to tell what is packed already.
func packIndexPath(opts Options, id [sha256.Size]byte) string {
	return filepath.Join(opts.Dir, "pack-"+hex.EncodeToString(id[:]))
}

// fetchPack downloads a pack and writes its entries to local disk as they
// arrive. Each output is checked against its ID, as when fetched alone, and
// the pack against its name. A pack that is not whole gets no local index, so
// the post step replaces it.
func (c *Cache) fetchPack(id [sha256.Size]byte) error {
	body, ok, err := c.remote.open(c.ctx, packPath(c.opts, id))
	if err != nil {
		return err
	}
	if !ok {
		return os.ErrNotExist
	}
	defer func() { _ = body.Close() }()
	hash := sha256.New()
	pack := io.TeeReader(body, hash)
	// Writing many small files is the slow part, so records are written in
	// parallel.
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	defer wg.Wait()
	var failed atomic.Bool
	var index []byte
	header := make([]byte, packRecordHeaderSize)
	for {
		if _, err := io.ReadFull(pack, header); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		size := binary.BigEndian.Uint64(header[actionIDSize:])
		if size < headerSize || size > headerSize+maxPackedOutput {
			return errCorruptEntry
		}
		record := make([]byte, size)
		if _, err := io.ReadFull(pack, record); err != nil {
			return err
		}
		actionID := bytes.Clone(header[:actionIDSize])
		index = append(append(index, header...), record[headerSize-outputIDSize:headerSize]...)
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := c.storeRecord(actionID, record); err != nil {
				failed.Store(true)
			}
		})
	}
	wg.Wait()
	if failed.Load() || [sha256.Size]byte(hash.Sum(nil)) != id {
		return errCorruptEntry
	}
	return os.WriteFile(packIndexPath(c.opts, id), index, 0o644)
}

// storeRecord writes one packed entry to local disk, unless this job may not
// use it.
func (c *Cache) storeRecord(actionID, record []byte) error {
	magic, rest := record[:magicSize], record[magicSize:]
	if !bytes.Equal(magic, buildMagic) && !(c.opts.ShareTestResults && bytes.Equal(magic, testMagic)) {
		return nil
	}
	stored := time.Unix(0, int64(binary.BigEndian.Uint64(rest[:timeSize])))
	rest = rest[timeSize:]
	return c.disk.putStream(actionID, rest[:outputIDSize], bytes.NewReader(rest[outputIDSize:]), stored)
}

// planPacks returns the list of a job that used these entries, with the packs
// it downloaded that are worth keeping, and which of its packed entries need a
// new pack. A pack stays when it is large enough and most of it is still used.
// One that holds an earlier output of a used entry never stays, and outdated
// tells that there was one: the go command rewrites some test records under the
// same action ID, and the next run must get the last one.
func planPacks(opts Options, disk *diskStore, old [][sha256.Size]byte, used [][actionIDSize]byte) (list jobList, add [][actionIDSize]byte, outdated bool) {
	inUse := make(map[[actionIDSize]byte]Entry, len(used))
	for _, id := range used {
		if entry, _, ok := disk.get(id[:]); ok {
			inUse[id] = entry
		}
	}
	packed := map[[actionIDSize]byte]bool{}
	for _, pack := range old {
		index, err := os.ReadFile(packIndexPath(opts, pack))
		if err != nil {
			continue
		}
		var total, live uint64
		var ids [][actionIDSize]byte
		old := false
		for ; len(index) >= packIndexRecordSize; index = index[packIndexRecordSize:] {
			id := [actionIDSize]byte(index)
			size := packRecordHeaderSize + binary.BigEndian.Uint64(index[actionIDSize:])
			total += size
			entry, ok := inUse[id]
			if !ok {
				continue
			}
			if !bytes.Equal(entry.OutputID, index[packRecordHeaderSize:packIndexRecordSize]) {
				old = true
			} else if !packed[id] {
				live += size
				ids = append(ids, id)
			}
		}
		outdated = outdated || old
		if old || total < minPackSize || live < total/2 {
			continue
		}
		list.packs = append(list.packs, pack)
		for _, id := range ids {
			packed[id] = true
		}
	}
	for _, id := range used {
		if packed[id] {
			list.packed = append(list.packed, id)
		} else if entry, ok := inUse[id]; ok && entry.Size <= maxPackedOutput {
			list.packed = append(list.packed, id)
			add = append(add, id)
		} else {
			list.singles = append(list.singles, id)
		}
	}
	return list, add, outdated
}

// writePacks stores entries, read from local disk, in new packs.
func writePacks(opts Options, disk *diskStore, put func(key string, body io.Reader, size int64) error, entries [][actionIDSize]byte) ([][sha256.Size]byte, error) {
	var packs [][sha256.Size]byte
	for len(entries) > 0 {
		f, err := os.CreateTemp(filepath.Join(opts.Dir, "tmp"), "pack-*")
		if err != nil {
			return packs, err
		}
		id, written, err := writePack(f, disk, entries)
		if err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
		var info os.FileInfo
		if err == nil {
			info, err = f.Stat()
		}
		if err == nil && info.Size() > 0 {
			err = put(packPath(opts, id), f, info.Size())
			packs = append(packs, id)
		}
		_ = f.Close()
		_ = os.Remove(f.Name())
		if err != nil {
			return packs, err
		}
		entries = entries[written:]
	}
	return packs, nil
}

// writePack writes entries to w until the pack is full, and returns the
// pack's name and how many entries it went through.
func writePack(w io.Writer, disk *diskStore, entries [][actionIDSize]byte) (id [sha256.Size]byte, n int, err error) {
	hash := sha256.New()
	out := io.MultiWriter(w, hash)
	size := 0
	for n < len(entries) && size < maxPackSize {
		actionID := entries[n]
		n++
		entry, local, ok := disk.get(actionID[:])
		if !ok || local {
			continue
		}
		body, err := os.ReadFile(entry.DiskPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return id, n, err
		}
		magic := buildMagic
		if isTestRecord(body) {
			magic = testMagic
		}
		record := make([]byte, 0, packRecordHeaderSize+headerSize+len(body))
		record = append(record, actionID[:]...)
		record = binary.BigEndian.AppendUint64(record, uint64(headerSize+len(body)))
		record = append(record, magic...)
		record = binary.BigEndian.AppendUint64(record, uint64(entry.Time.UnixNano()))
		record = append(record, entry.OutputID...)
		record = append(record, body...)
		if _, err := out.Write(record); err != nil {
			return id, n, err
		}
		size += len(record)
	}
	return [sha256.Size]byte(hash.Sum(nil)), n, nil
}
