// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"container/list"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// ChunkFetcher puts missing chunks into the store (for example by having
// BuildArchiver download them from Steam). Fetch returns once every listed
// chunk is in the store, or with an error.
type ChunkFetcher interface {
	Fetch(shas []string, why string) error
}

// ErrChunkMissing is returned when a read needs a chunk the store does not
// have and there is no [ChunkFetcher].
var ErrChunkMissing = errors.New("chunk is not in the store")

// LeanStore is one build of a chunk store that may hold only some of the
// build's chunks (a "lean" store). It reads like [buildarchive]'s file system,
// but a read that needs missing chunks first asks the fetcher for them. It
// remembers every chunk a read needed, so a run on a full store can report
// exactly which chunks a lean download would take.
type LeanStore struct {
	Dir   string // store folder
	Label string // build label ("2024-02-08", "2025-12-02 prod_slim")
	Title string

	fetch ChunkFetcher
	files map[string]*leanFile // lower-case name inside data/
	names []string             // sorted lower-case names

	mu      sync.Mutex
	touched map[string]int64 // chunk sha -> length, every chunk a read needed
	fetched map[string]int64 // chunk sha -> length, chunks the fetcher was asked for
	cache   *leanCache
	why     string
}

type leanFile struct {
	Name   string
	Size   int64
	Chunks []leanChunk
	key    string // lower-case name inside data/
}

type leanChunk struct {
	SHA    string
	Offset int64
	Length int64
}

func (c *leanChunk) UnmarshalJSON(b []byte) error {
	var a []json.Number
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var raw []any
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if len(raw) != 3 {
		return fmt.Errorf("chunk entry has %v fields, want 3", len(raw))
	}
	sha, ok := raw[0].(string)
	if !ok {
		return errors.New("chunk entry is not [sha, offset, length]")
	}
	for _, v := range raw[1:] {
		n, ok := v.(json.Number)
		if !ok {
			return errors.New("chunk entry is not [sha, offset, length]")
		}
		a = append(a, n)
	}
	off, err := a[0].Int64()
	if err != nil {
		return err
	}
	ln, err := a[1].Int64()
	if err != nil {
		return err
	}
	*c = leanChunk{SHA: strings.ToLower(sha), Offset: off, Length: ln}
	return nil
}

// IndexPath gives the index file of a build label in a store, matching the
// way BuildArchiver names it ("2024-02-08" -> index/2024-02-08_None.json.gz).
func IndexPath(storeDir, label string) (string, error) {
	builds, err := Builds(storeDir)
	if err != nil {
		return "", err
	}
	want := label
	if want == "newest" {
		want = ""
	}
	if want == "" {
		for i := len(builds) - 1; i >= 0; i-- {
			if builds[i].Branch == "None" {
				return filepath.Join(storeDir, "index", builds[i].Date+"_"+builds[i].Branch+".json.gz"), nil
			}
		}
		b := builds[len(builds)-1]
		return filepath.Join(storeDir, "index", b.Date+"_"+b.Branch+".json.gz"), nil
	}
	s, err := openStore(storeDir)
	if err != nil {
		return "", err
	}
	b, err := s.Find(want)
	if err != nil {
		return "", err
	}
	return filepath.Join(storeDir, "index", b.Date+"_"+b.Branch+".json.gz"), nil
}

// OpenLeanStore opens one build of a (possibly lean) chunk store. fetch may
// be nil: then a read of a missing chunk fails with [ErrChunkMissing].
func OpenLeanStore(storeDir, build string, fetch ChunkFetcher) (*LeanStore, error) {
	idxPath, err := IndexPath(storeDir, build)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(idxPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%v: %w", filepath.Base(idxPath), err)
	}
	var idx struct {
		Date   string      `json:"date"`
		Branch string      `json:"branch"`
		Title  string      `json:"title"`
		Files  []*leanFile `json:"files"`
	}
	if err := json.NewDecoder(zr).Decode(&idx); err != nil {
		return nil, fmt.Errorf("%v: %w", filepath.Base(idxPath), err)
	}
	ls := &LeanStore{
		Dir:     storeDir,
		Title:   idx.Title,
		fetch:   fetch,
		files:   map[string]*leanFile{},
		touched: map[string]int64{},
		fetched: map[string]int64{},
		cache:   newLeanCache(256 << 20),
	}
	base := strings.TrimSuffix(filepath.Base(idxPath), ".json.gz")
	if i := strings.LastIndexByte(base, '_'); i > 0 && base[i+1:] != "None" {
		ls.Label = base[:i] + " " + base[i+1:]
	} else if i > 0 {
		ls.Label = base[:i]
	} else {
		ls.Label = base
	}
	for _, fe := range idx.Files {
		name := strings.ToLower(strings.ReplaceAll(fe.Name, "\\", "/"))
		rest, ok := strings.CutPrefix(name, "data/")
		if !ok || strings.Contains(rest, "/") || rest == "" {
			continue // only the flat data folder is read
		}
		var pos int64
		for _, c := range fe.Chunks {
			if c.Offset != pos || c.Length <= 0 || !isSHA1Hex(c.SHA) {
				return nil, fmt.Errorf("%v: %v: chunk list does not line up", filepath.Base(idxPath), fe.Name)
			}
			pos += c.Length
		}
		if pos != fe.Size {
			return nil, fmt.Errorf("%v: %v: chunks cover %v bytes, file has %v", filepath.Base(idxPath), fe.Name, pos, fe.Size)
		}
		fe.key = rest
		ls.files[rest] = fe
	}
	if len(ls.files) == 0 {
		return nil, fmt.Errorf("%v lists no data files", filepath.Base(idxPath))
	}
	ls.names = slices.Sorted(maps.Keys(ls.files))
	return ls, nil
}

// SetWhy names the step reads are made for (passed on to the fetcher).
func (ls *LeanStore) SetWhy(why string) {
	ls.mu.Lock()
	ls.why = why
	ls.mu.Unlock()
}

// FileNames lists the data files of the build (lower case).
func (ls *LeanStore) FileNames() []string { return ls.names }

// FileSize gives a data file's size (-1 if the build has no such file).
func (ls *LeanStore) FileSize(name string) int64 {
	if fe, ok := ls.files[strings.ToLower(name)]; ok {
		return fe.Size
	}
	return -1
}

// ChunksFor lists the chunks holding bytes [off, off+size) of a data file.
func (ls *LeanStore) ChunksFor(name string, off, size int64) []leanChunk {
	fe, ok := ls.files[strings.ToLower(name)]
	if !ok || size <= 0 {
		return nil
	}
	end := min(off+size, fe.Size)
	i := sort.Search(len(fe.Chunks), func(i int) bool { return fe.Chunks[i].Offset+fe.Chunks[i].Length > off })
	var out []leanChunk
	for ; i < len(fe.Chunks) && fe.Chunks[i].Offset < end; i++ {
		out = append(out, fe.Chunks[i])
	}
	return out
}

// Ensure makes sure the store holds these chunks (fetching the missing ones
// in one batch) and records them as needed.
func (ls *LeanStore) Ensure(chunks []leanChunk, why string) error {
	var missing []string
	seen := map[string]bool{}
	ls.mu.Lock()
	for _, c := range chunks {
		ls.touched[c.SHA] = c.Length
		if seen[c.SHA] {
			continue
		}
		seen[c.SHA] = true
		if !ls.hasChunk(c.SHA) {
			missing = append(missing, c.SHA)
			ls.fetched[c.SHA] = c.Length
		}
	}
	if why == "" {
		why = ls.why
	}
	ls.mu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	if ls.fetch == nil {
		return fmt.Errorf("%w: %v (and %v more)", ErrChunkMissing, missing[0], len(missing)-1)
	}
	slices.Sort(missing)
	if err := ls.fetch.Fetch(missing, why); err != nil {
		return err
	}
	for _, sha := range missing {
		if !ls.hasChunk(sha) {
			return fmt.Errorf("chunk %v is still missing after fetching it", sha)
		}
	}
	return nil
}

func (ls *LeanStore) chunkBase(sha string) string {
	return filepath.Join(ls.Dir, "chunks", sha[:2], sha)
}

func (ls *LeanStore) hasChunk(sha string) bool {
	base := ls.chunkBase(sha)
	if _, err := os.Stat(base + ".z"); err == nil {
		return true
	}
	_, err := os.Stat(base + ".raw")
	return err == nil
}

// LeanStats sums up what the reads so far needed.
type LeanStats struct {
	NeededChunks  int   `json:"needed_chunks"`
	NeededBytes   int64 `json:"needed_bytes"`
	FetchedChunks int   `json:"fetched_chunks"`
	FetchedBytes  int64 `json:"fetched_bytes"`
}

func (ls *LeanStore) Stats() LeanStats {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	var st LeanStats
	for _, n := range ls.touched {
		st.NeededChunks++
		st.NeededBytes += n
	}
	for _, n := range ls.fetched {
		st.FetchedChunks++
		st.FetchedBytes += n
	}
	return st
}

// Needed lists every chunk a read so far needed, sorted.
func (ls *LeanStore) Needed() []string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return slices.Sorted(maps.Keys(ls.touched))
}

// BuildSize sums the sizes of all the build's data files.
func (ls *LeanStore) BuildSize() (files int, bytes int64) {
	for _, fe := range ls.files {
		files++
		bytes += fe.Size
	}
	return
}

func (ls *LeanStore) readChunk(sha string) ([]byte, error) {
	if b, ok := ls.cache.get(sha); ok {
		return b, nil
	}
	base := ls.chunkBase(sha)
	var data []byte
	var lastErr error
	for attempt := range 4 {
		if attempt > 0 {
			time.Sleep(time.Duration(250<<attempt) * time.Millisecond)
		}
		data, lastErr = readChunkFile(base)
		if lastErr == nil {
			sum := sha1.Sum(data)
			if hex.EncodeToString(sum[:]) == sha {
				ls.cache.put(sha, data)
				return data, nil
			}
			lastErr = errors.New("contents do not match the chunk's SHA-1")
		}
		if errors.Is(lastErr, os.ErrNotExist) {
			break
		}
	}
	return nil, fmt.Errorf("chunk %v: %w", sha, lastErr)
}

func readChunkFile(base string) ([]byte, error) {
	if b, err := readWhole(base + ".z"); err == nil {
		zr, err := zlib.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		return io.ReadAll(io.LimitReader(zr, 64<<20))
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return readWhole(base + ".raw")
}

// readWhole reads a whole chunk file. Some network and virtual-machine file
// systems report end of file before the file's size is reached while they are
// still fetching it; then it waits (up to 30 s) and reads on.
func readWhole(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() < 0 || st.Size() > 64<<20 {
		return nil, fmt.Errorf("chunk file %v has an unexpected size of %v bytes", filepath.Base(name), st.Size())
	}
	buf := make([]byte, st.Size())
	off := 0
	var waited time.Duration
	wait := 10 * time.Millisecond
	for off < len(buf) {
		n, err := f.ReadAt(buf[off:], int64(off))
		off += n
		if err != nil && err != io.EOF {
			return nil, err
		}
		if n > 0 || off == len(buf) {
			wait = 10 * time.Millisecond
			continue
		}
		if waited >= 30*time.Second {
			return nil, fmt.Errorf("chunk file %v: read only %v of %v bytes", filepath.Base(name), off, len(buf))
		}
		time.Sleep(wait)
		waited += wait
		wait = min(2*wait, time.Second)
	}
	return buf, nil
}

// readAt reads bytes of a data file, fetching missing chunks first.
func (ls *LeanStore) readAt(fe *leanFile, p []byte, off int64) (int, error) {
	if off >= fe.Size {
		return 0, io.EOF
	}
	want := min(int64(len(p)), fe.Size-off)
	chunks := ls.ChunksFor(fe.key, off, want)
	if err := ls.Ensure(chunks, ""); err != nil {
		return 0, err
	}
	n := 0
	for _, c := range chunks {
		data, err := ls.readChunk(c.SHA)
		if err != nil && ls.fetch != nil {
			// A damaged chunk file (cut short by a crash, a bad copy): get it again.
			if ferr := ls.fetch.Fetch([]string{c.SHA}, "damaged chunk, fetched again"); ferr != nil {
				return n, fmt.Errorf("%w (fetching it again failed: %v)", err, ferr)
			}
			data, err = ls.readChunk(c.SHA)
		}
		if err != nil {
			return n, err
		}
		if int64(len(data)) != c.Length {
			return n, fmt.Errorf("chunk %v has %v bytes, the index says %v", c.SHA, len(data), c.Length)
		}
		start := max(off+int64(n)-c.Offset, 0)
		n += copy(p[n:want], data[start:])
	}
	if int64(n) < int64(len(p)) {
		return n, io.EOF
	}
	return n, nil
}

// FS returns the build's data folder as a file system for
// stingray.OpenDataDirFS.
func (ls *LeanStore) FS() fs.FS { return leanFS{ls} }

type leanFS struct{ ls *LeanStore }

func (f leanFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return &leanDir{ls: f.ls}, nil
	}
	fe, ok := f.ls.files[strings.ToLower(name)]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return &leanOpen{ls: f.ls, fe: fe, name: path.Base(name)}, nil
}

func (f leanFS) Stat(name string) (fs.FileInfo, error) {
	if name == "." {
		return leanInfo{name: ".", dir: true}, nil
	}
	fe, ok := f.ls.files[strings.ToLower(name)]
	if !ok {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return leanInfo{name: path.Base(name), size: fe.Size}, nil
}

func (f leanFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name != "." {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	out := make([]fs.DirEntry, 0, len(f.ls.names))
	for _, n := range f.ls.names {
		out = append(out, fs.FileInfoToDirEntry(leanInfo{name: n, size: f.ls.files[n].Size}))
	}
	return out, nil
}

type leanInfo struct {
	name string
	size int64
	dir  bool
}

func (i leanInfo) Name() string       { return i.name }
func (i leanInfo) Size() int64        { return i.size }
func (i leanInfo) ModTime() time.Time { return time.Time{} }
func (i leanInfo) IsDir() bool        { return i.dir }
func (i leanInfo) Sys() any           { return nil }
func (i leanInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}

type leanOpen struct {
	ls   *LeanStore
	fe   *leanFile
	name string
	pos  int64
}

func (o *leanOpen) Stat() (fs.FileInfo, error) { return leanInfo{name: o.name, size: o.fe.Size}, nil }
func (o *leanOpen) Close() error               { return nil }
func (o *leanOpen) Read(p []byte) (int, error) {
	n, err := o.ls.readAt(o.fe, p, o.pos)
	o.pos += int64(n)
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}
func (o *leanOpen) ReadAt(p []byte, off int64) (int, error) { return o.ls.readAt(o.fe, p, off) }
func (o *leanOpen) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += o.pos
	case io.SeekEnd:
		offset += o.fe.Size
	default:
		return 0, errors.New("bad whence")
	}
	if offset < 0 {
		return 0, errors.New("negative position")
	}
	o.pos = offset
	return offset, nil
}

type leanDir struct {
	ls  *LeanStore
	pos int
}

func (d *leanDir) Stat() (fs.FileInfo, error) { return leanInfo{name: ".", dir: true}, nil }
func (d *leanDir) Close() error               { return nil }
func (d *leanDir) Read([]byte) (int, error)   { return 0, errors.New("is a directory") }
func (d *leanDir) ReadDir(count int) ([]fs.DirEntry, error) {
	all, _ := leanFS{d.ls}.ReadDir(".")
	rest := all[d.pos:]
	if count <= 0 {
		d.pos = len(all)
		return rest, nil
	}
	if len(rest) == 0 {
		return nil, io.EOF
	}
	n := min(count, len(rest))
	d.pos += n
	return rest[:n], nil
}

// leanCache keeps recently read chunks in memory.
type leanCache struct {
	mu    sync.Mutex
	max   int64
	used  int64
	lru   *list.List
	byKey map[string]*list.Element
}

type leanCached struct {
	sha  string
	data []byte
}

func newLeanCache(max int64) *leanCache {
	return &leanCache{max: max, lru: list.New(), byKey: map[string]*list.Element{}}
}

func (c *leanCache) get(sha string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.byKey[sha]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*leanCached).data, true
	}
	return nil, false
}

func (c *leanCache) put(sha string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.byKey[sha]; ok {
		return
	}
	c.byKey[sha] = c.lru.PushFront(&leanCached{sha: sha, data: data})
	c.used += int64(len(data))
	for c.used > c.max && c.lru.Len() > 1 {
		el := c.lru.Back()
		cc := el.Value.(*leanCached)
		c.lru.Remove(el)
		delete(c.byKey, cc.sha)
		c.used -= int64(len(cc.data))
	}
}

// isSHA1Hex reports whether s is exactly 40 lower-case hex digits, so a chunk
// name from an index can never become a path outside the store.
func isSHA1Hex(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CopyChunk copies one chunk from a full store into another store, checking
// it against its SHA-1 first (used to test lean runs without Steam).
func CopyChunk(fromStore, toStore, sha string) error {
	if !isSHA1Hex(sha) {
		return fmt.Errorf("bad chunk name %q", sha)
	}
	for _, ext := range []string{".z", ".raw"} {
		src := filepath.Join(fromStore, "chunks", sha[:2], sha+ext)
		var b []byte
		var err error
		for attempt := range 4 {
			if attempt > 0 {
				time.Sleep(time.Duration(250<<attempt) * time.Millisecond)
			}
			b, err = readWhole(src)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				continue
			}
			data := b
			if ext == ".z" {
				zr, zerr := zlib.NewReader(bytes.NewReader(b))
				if zerr != nil {
					err = zerr
					continue
				}
				data, err = io.ReadAll(io.LimitReader(zr, 64<<20))
				if err != nil {
					continue
				}
			}
			sum := sha1.Sum(data)
			if hex.EncodeToString(sum[:]) != sha {
				err = errors.New("contents do not match the chunk's SHA-1")
				continue
			}
			break
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("chunk %s: %w", sha, err)
		}
		dir := filepath.Join(toStore, "chunks", sha[:2])
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		tmp := filepath.Join(dir, sha+ext+".tmp")
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, filepath.Join(dir, sha+ext))
	}
	return fmt.Errorf("chunk %s is not in %s", sha, fromStore)
}
