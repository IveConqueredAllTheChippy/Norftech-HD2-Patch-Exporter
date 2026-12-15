// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xypwn/filediver/stingray"
)

// The lean download size table (patch-exporter sizes): measured once on a
// full game version archive, shipped with BuildArchiver and Filediver so
// users see about how much a lean download takes before they start one.
// It holds sizes, build labels and the file hashes of the cut-content list
// only: no game data, no chunk ids.
//
// Lines (tab separated, # starts a comment):
//
//	against <label> <toc bytes>
//	build   <label> <toc bytes> <tables bytes> <cut files> <cut bytes> <build bytes>
//	file    <label> <name hash> <type hash> <full bytes> <own bytes>
//	all     <builds> <toc bytes> <tables bytes> <cut bytes>
//
// toc = the chunks that hold the build's tables of contents (every lean
// download of the build reads them); tables = the viewing tables (export
// -tables); cut = the chunks of the build's cut content (files the against
// build lacks) and everything it uses, beyond the toc chunks; full = one file
// and everything it uses, own = the file alone (both beyond the toc chunks).
// "all" counts every chunk once over all builds (what "All builds" takes,
// with the against build's tables of contents read once).

// SizeRow is one file to measure in one build.
type SizeRow struct {
	Build string
	ID    stingray.FileID
}

// BuildSizes is one build's line of the table.
type BuildSizes struct {
	Label       string
	TOCBytes    int64
	TablesBytes int64
	CutFiles    int
	CutBytes    int64
	BuildBytes  int64
}

// FileSizes is one file's line.
type FileSizes struct {
	Build     string
	ID        stingray.FileID
	FullBytes int64
	OwnBytes  int64
}

func (ls *LeanStore) neededSet() ChunkSet {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return maps.Clone(ChunkSet(ls.touched))
}

// SizesOptions tunes [MeasureBuild].
type SizesOptions struct {
	Against  map[stingray.FileID]bool // the against build's files (nil: no cut content)
	Rows     []SizeRow                // files to measure in this build (others are skipped)
	SameName bool
	Say      func(string)
}

// ChunkSet maps chunk SHA-1 to its length.
type ChunkSet map[string]int64

func (c ChunkSet) add(chunks []leanChunk) {
	for _, k := range chunks {
		c[k.SHA] = k.Length
	}
}

// Bytes sums the chunks not in skip.
func (c ChunkSet) Bytes(skip ChunkSet) int64 {
	var n int64
	for sha, l := range c {
		if _, ok := skip[sha]; !ok {
			n += l
		}
	}
	return n
}

// BuildChunks is what [MeasureBuild] found, chunk by chunk (kept on the
// planner's machine to count "all builds" once each).
type BuildChunks struct {
	TOC, Tables, Cut ChunkSet
}

// AgainstIDs opens a build of a full store and lists its files (and the
// chunks of its tables of contents).
func AgainstIDs(ctx context.Context, storeDir, build string) (string, map[stingray.FileID]bool, ChunkSet, error) {
	ls, src, err := OpenLeanSource(ctx, storeDir, build, nil, nil)
	if err != nil {
		return "", nil, nil, err
	}
	toc := ls.neededSet()
	ids := make(map[stingray.FileID]bool, len(src.Dir.Files))
	for id := range src.Dir.Files {
		ids[id] = true
	}
	return ls.Label, ids, toc, nil
}

// MeasureBuild measures one build of a full store (no fetching: every
// chunk must be there).
func MeasureBuild(ctx context.Context, storeDir, build string, opt SizesOptions) (BuildSizes, []FileSizes, BuildChunks, error) {
	var bs BuildSizes
	var bc BuildChunks
	ls, src, err := OpenLeanSource(ctx, storeDir, build, nil, nil)
	if err != nil {
		return bs, nil, bc, err
	}
	bs.Label = ls.Label
	_, bs.BuildBytes = ls.BuildSize()
	bc.TOC = ls.neededSet()
	bs.TOCBytes = bc.TOC.Bytes(nil)
	bc.Tables = ChunkSet{}
	for _, name := range ViewerTables {
		if n := ls.FileSize("game/" + name); n > 0 {
			bc.Tables.add(ls.ChunksFor("game/"+name, 0, n))
		}
	}
	bs.TablesBytes = bc.Tables.Bytes(bc.TOC)

	refs := map[stingray.FileID][]stingray.FileID{}
	refsOf := func(id stingray.FileID) []stingray.FileID {
		if r, ok := refs[id]; ok {
			return r
		}
		r, _, err := Refs(src, id)
		if err != nil {
			r = nil // the lean run notes it and goes on the same way
		}
		var have []stingray.FileID
		for _, x := range r {
			if src.Has(x) {
				have = append(have, x)
			}
		}
		refs[id] = have
		return have
	}
	// closure: the files a lean run with -deps full picks for these.
	closure := func(start []stingray.FileID) []stingray.FileID {
		seen := map[stingray.FileID]bool{}
		var q []stingray.FileID
		push := func(id stingray.FileID) {
			if !seen[id] && src.Has(id) {
				seen[id] = true
				q = append(q, id)
			}
		}
		for _, id := range start {
			push(id)
			if opt.SameName && id.Type == TypeUnit {
				for _, o := range src.ByName(id.Name) {
					push(o)
				}
			}
		}
		for i := 0; i < len(q); i++ {
			for _, r := range refsOf(q[i]) {
				push(r)
			}
		}
		return q
	}
	chunksOf := func(ids []stingray.FileID) (ChunkSet, error) {
		cs := ChunkSet{}
		for _, id := range ids {
			for t := stingray.DataMain; t < stingray.NumDataType; t++ {
				c, err := partChunks(ls, src, id, t)
				if err != nil {
					return nil, err
				}
				cs.add(c)
			}
		}
		return cs, nil
	}

	if opt.Against != nil {
		var cut []stingray.FileID
		for id := range src.Dir.Files {
			if !opt.Against[id] {
				cut = append(cut, id)
			}
		}
		slices.SortFunc(cut, func(a, b stingray.FileID) int { return a.Cmp(b) })
		bs.CutFiles = len(cut)
		if len(cut) > 0 {
			if opt.Say != nil {
				opt.Say(fmt.Sprintf("%s: %d cut files, following what they use", ls.Label, len(cut)))
			}
			cs, err := chunksOf(closure(cut))
			if err != nil {
				return bs, nil, bc, err
			}
			for sha := range bc.TOC {
				delete(cs, sha)
			}
			bc.Cut = cs
			bs.CutBytes = cs.Bytes(nil)
		}
	}

	var files []FileSizes
	for _, r := range opt.Rows {
		if !src.Has(r.ID) {
			continue
		}
		full, err := chunksOf(closure([]stingray.FileID{r.ID}))
		if err != nil {
			return bs, nil, bc, err
		}
		own, err := chunksOf([]stingray.FileID{r.ID})
		if err != nil {
			return bs, nil, bc, err
		}
		files = append(files, FileSizes{Build: ls.Label, ID: r.ID, FullBytes: full.Bytes(bc.TOC), OwnBytes: own.Bytes(bc.TOC)})
	}
	return bs, files, bc, nil
}

// WriteBuildLines writes one build's lines of the size table.
func WriteBuildLines(w io.Writer, bs BuildSizes, files []FileSizes) error {
	if _, err := fmt.Fprintf(w, "build\t%s\t%d\t%d\t%d\t%d\t%d\n", bs.Label, bs.TOCBytes, bs.TablesBytes, bs.CutFiles, bs.CutBytes, bs.BuildBytes); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := fmt.Fprintf(w, "file\t%s\t%016x\t%016x\t%d\t%d\n", f.Build, f.ID.Name.Value, f.ID.Type.Value, f.FullBytes, f.OwnBytes); err != nil {
			return err
		}
	}
	return nil
}

// SizeTable is a read size table.
type SizeTable struct {
	Against    string
	AgainstTOC int64
	Builds     map[string]BuildSizes
	Order      []string // builds as listed
	Files      map[SizeRow]FileSizes
	AllBuilds  int
	AllTOC     int64
	AllTables  int64
	AllCut     int64
}

// ReadSizeTable reads a size table (plain or gzip).
func ReadSizeTable(r io.Reader) (*SizeTable, error) {
	br := bufio.NewReader(r)
	if b, err := br.Peek(2); err == nil && b[0] == 0x1f && b[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		br = bufio.NewReader(zr)
	}
	t := &SizeTable{Builds: map[string]BuildSizes{}, Files: map[SizeRow]FileSizes{}}
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	num := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	line := 0
	for sc.Scan() {
		line++
		s := strings.TrimRight(sc.Text(), "\r")
		if s == "" || s[0] == '#' {
			continue
		}
		f := strings.Split(s, "\t")
		bad := func() error { return fmt.Errorf("size table line %d: %q", line, s) }
		switch f[0] {
		case "against":
			if len(f) < 3 {
				return nil, bad()
			}
			t.Against, t.AgainstTOC = f[1], num(f[2])
		case "build":
			if len(f) < 7 {
				return nil, bad()
			}
			if _, ok := t.Builds[f[1]]; !ok {
				t.Order = append(t.Order, f[1])
			}
			t.Builds[f[1]] = BuildSizes{Label: f[1], TOCBytes: num(f[2]), TablesBytes: num(f[3]), CutFiles: int(num(f[4])), CutBytes: num(f[5]), BuildBytes: num(f[6])}
		case "file":
			if len(f) < 6 {
				return nil, bad()
			}
			name, err1 := stingray.ParseHash(f[2])
			typ, err2 := stingray.ParseHash(f[3])
			if err1 != nil || err2 != nil {
				return nil, bad()
			}
			k := SizeRow{Build: f[1], ID: stingray.FileID{Name: name, Type: typ}}
			t.Files[k] = FileSizes{Build: f[1], ID: k.ID, FullBytes: num(f[4]), OwnBytes: num(f[5])}
		case "all":
			if len(f) < 5 {
				return nil, bad()
			}
			t.AllBuilds, t.AllTOC, t.AllTables, t.AllCut = int(num(f[1])), num(f[2]), num(f[3]), num(f[4])
		}
	}
	return t, sc.Err()
}

// SaveChunkSets keeps one build's chunk sets (planner side only) so a later
// run can count "all builds" without measuring every build again.
func SaveChunkSets(dir, label string, bc BuildChunks) error {
	if err := os.MkdirAll(dir, 0777); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, chunkSetFile(label)), func(w io.Writer) error {
		zw := gzip.NewWriter(w)
		for _, part := range []struct {
			k string
			c ChunkSet
		}{{"toc", bc.TOC}, {"tables", bc.Tables}, {"cut", bc.Cut}} {
			for _, sha := range slices.Sorted(maps.Keys(part.c)) {
				if _, err := fmt.Fprintf(zw, "%s\t%s\t%d\n", part.k, sha, part.c[sha]); err != nil {
					return err
				}
			}
		}
		return zw.Close()
	})
}

// LoadChunkSets reads what [SaveChunkSets] wrote.
func LoadChunkSets(dir, label string) (BuildChunks, error) {
	bc := BuildChunks{TOC: ChunkSet{}, Tables: ChunkSet{}, Cut: ChunkSet{}}
	f, err := os.Open(filepath.Join(dir, chunkSetFile(label)))
	if err != nil {
		return bc, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return bc, err
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		p := strings.Split(sc.Text(), "\t")
		if len(p) != 3 {
			continue
		}
		n, _ := strconv.ParseInt(p[2], 10, 64)
		switch p[0] {
		case "toc":
			bc.TOC[p[1]] = n
		case "tables":
			bc.Tables[p[1]] = n
		case "cut":
			bc.Cut[p[1]] = n
		}
	}
	return bc, sc.Err()
}

func chunkSetFile(label string) string {
	return strings.NewReplacer(" ", "_", ":", "-").Replace(label) + ".chunks.gz"
}

func writeFileAtomic(path string, fn func(io.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(f)
	if err := fn(bw); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := bw.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
