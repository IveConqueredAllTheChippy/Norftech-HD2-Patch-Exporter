// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/xypwn/filediver/stingray"
)

// LeanOptions describes a lean download: which files of which build.
type LeanOptions struct {
	// Build is the build to take the files from.
	Build string
	// Cut takes the build's cut content: every file the Against build (the
	// newest main-branch build when empty) does not have. With Wants as
	// well, only the cut files the Wants name.
	Cut     bool
	Against string
	// Wants names files (see [ParseWant]); entries naming another build
	// with "@BUILD" are not supported here.
	Wants    []Want
	Deps     DepMode
	SameName bool
	// Fetch puts missing chunks into the store; nil plans only (every
	// chunk must already be in the store, e.g. a full archive).
	Fetch ChunkFetcher
	// Say reports progress (may be nil).
	Say func(string)
	// AgainstIDs, when set (with Cut), are the against build's files, read
	// from a file an earlier run wrote ([WriteAgainstIDs]): its tables of
	// contents are then not read again. AgainstLabel names that build.
	AgainstIDs   map[stingray.FileID]bool
	AgainstLabel string
	// EmptyOK makes a run that picks no file (a build without cut content)
	// a success with nothing to fetch beyond its tables of contents.
	EmptyOK bool
	// Tables also fetches the build's [ViewerTables] (a few MiB), so a plain
	// archive written from the lean store can carry them (export -loose).
	Tables bool
}

// LeanResult is what a lean run picked and what it needed.
type LeanResult struct {
	Build         string    `json:"build"`
	Against       string    `json:"against,omitempty"`
	CutFiles      int       `json:"cut_files,omitempty"`
	AskedFiles    int       `json:"asked_files"`
	Files         int       `json:"files"`
	FileBytes     int64     `json:"file_bytes"`
	Missing       []string  `json:"missing,omitempty"`
	Notes         []string  `json:"notes,omitempty"`
	LateFetches   int       `json:"late_fetches"`
	TableBytes    int64     `json:"table_bytes,omitempty"`
	BuildFiles    int       `json:"build_files"`
	BuildBytes    int64     `json:"build_bytes"`
	BuildChunks   LeanStats `json:"build_chunks"`
	AgainstChunks LeanStats `json:"against_chunks"`
	NeededChunks  []string  `json:"-"`
	// AgainstIDs are the against build's files (when its tables of contents
	// were read in this run), for [WriteAgainstIDs].
	AgainstIDs map[stingray.FileID]bool `json:"-"`
}

// LeanRun is an opened lean build and the plan for it.
type LeanRun struct {
	Store   *LeanStore
	Src     *Source
	Plan    *Plan
	Result  LeanResult
	against *LeanStore
}

func say(opt LeanOptions, f string, a ...any) {
	if opt.Say != nil {
		opt.Say(fmt.Sprintf(f, a...))
	}
}

// OpenLeanSource opens a build of a (possibly lean) store for reading. For
// builds with loose archive files it first fetches the first chunk of every
// archive in one batch, which holds most tables of contents; whatever else
// opening needs is fetched as it is read.
func OpenLeanSource(ctx context.Context, storeDir, build string, fetch ChunkFetcher, sayFn func(string)) (*LeanStore, *Source, error) {
	ls, err := OpenLeanStore(storeDir, build, fetch)
	if err != nil {
		return nil, nil, err
	}
	ls.SetWhy("tables of contents of " + ls.Label)
	if err := prefetchTOCs(ls); err != nil {
		return nil, nil, err
	}
	if sayFn != nil {
		sayFn(fmt.Sprintf("opening %s (reading tables of contents)", ls.Label))
	}
	dd, err := stingray.OpenDataDirFS(ctx, ls.FS(), ls.Label, nil)
	if err != nil {
		return nil, nil, err
	}
	src := &Source{Label: ls.Label, Title: ls.Title, Dir: dd, tocs: map[stingray.Hash]*stingray.Archive{}}
	return ls, src, nil
}

// prefetchTOCs fetches, in a few batches, the chunks that opening the build
// reads (the archives' tables of contents), so they are not fetched one by
// one as they are read. Anything it misses is still fetched on reading.
func prefetchTOCs(ls *LeanStore) error {
	var archives []string
	for _, n := range ls.FileNames() {
		if path.Ext(n) == "" {
			archives = append(archives, n)
		}
	}
	firstChunks := func(names []string, why string) error {
		var c []leanChunk
		for _, n := range names {
			c = append(c, ls.ChunksFor(n, 0, 1)...)
		}
		return ls.Ensure(c, why)
	}
	fsys := ls.FS()
	if ls.FileSize("bundles.nxa") < 0 {
		// Loose archives: the table of contents is at the start of each.
		if err := firstChunks(archives, "first chunk of each archive of "+ls.Label); err != nil {
			return err
		}
		var rest []leanChunk
		for _, n := range archives {
			var hdr [72]byte
			if err := readAtFS(fsys, n, hdr[:], 0); err != nil {
				continue
			}
			if size, err := stingray.LoadArchiveSize(bytes.NewReader(hdr[:])); err == nil {
				rest = append(rest, ls.ChunksFor(n, 0, int64(size))...)
			}
		}
		return ls.Ensure(rest, "rest of the tables of contents of "+ls.Label)
	}

	// prod_slim edition: bundles.nxa (the bundle index) whole, the chunk table
	// at the start of every bundle, then the bundle chunks that hold the start
	// of each archive (its table of contents).
	if err := ls.Ensure(ls.ChunksFor("bundles.nxa", 0, ls.FileSize("bundles.nxa")), "bundle index of "+ls.Label); err != nil {
		return err
	}
	f, err := fsys.Open("bundles.nxa")
	if err != nil {
		return err
	}
	defer f.Close()
	rs := f.(io.ReadSeeker)
	dsar, err := stingray.LoadDSARStructure(rs)
	if err != nil {
		return fmt.Errorf("bundles.nxa: %w", err)
	}
	var b bytes.Buffer
	for _, chk := range dsar.Chunks {
		data, err := stingray.ReadDSARChunkData(rs, chk)
		if err != nil {
			return fmt.Errorf("bundles.nxa: %w", err)
		}
		b.Write(data)
	}
	dsaa, err := stingray.LoadDSAA(bytes.NewReader(b.Bytes()))
	if err != nil {
		return fmt.Errorf("bundles.nxa: %w", err)
	}
	bundleNames := append(slices.Clone(dsaa.NXAFilenames), archives...)
	if err := firstChunks(bundleNames, "chunk tables of the bundles of "+ls.Label); err != nil {
		return err
	}
	// A chunk table longer than one Steam chunk.
	var rest []leanChunk
	tables := map[string]stingray.DSARStructure{}
	for _, n := range bundleNames {
		var hdr [32]byte
		if err := readAtFS(fsys, n, hdr[:], 0); err != nil {
			continue
		}
		size := int64(binary.LittleEndian.Uint32(hdr[12:16]))
		rest = append(rest, ls.ChunksFor(n, 0, size)...)
	}
	if err := ls.Ensure(rest, "chunk tables of the bundles of "+ls.Label); err != nil {
		return err
	}
	rest = rest[:0]
	for _, n := range bundleNames {
		bf, err := fsys.Open(n)
		if err != nil {
			continue
		}
		st, err := stingray.LoadDSARStructure(bf)
		bf.Close()
		if err != nil || len(st.Chunks) == 0 {
			continue
		}
		tables[strings.ToLower(n)] = st
		if slices.Contains(archives, n) {
			// A single-archive bundle: its table of contents is in its first chunk.
			c := st.Chunks[0]
			rest = append(rest, ls.ChunksFor(n, int64(c.CompressedOffset), int64(c.CompressedSize))...)
		}
	}
	var starts []tocStart
	for _, item := range dsaa.Archives {
		if path.Ext(item.Filename) != "" || len(item.Entries) == 0 {
			continue
		}
		ent := item.Entries[0]
		if int(ent.BundleIndex) >= len(dsaa.NXAFilenames) {
			continue
		}
		bname := dsaa.NXAFilenames[ent.BundleIndex]
		st, ok := tables[strings.ToLower(bname)]
		if !ok {
			continue
		}
		i, found := slices.BinarySearchFunc(st.Chunks, uint64(ent.UncompressedBundleOffset), func(c stingray.DSARChunk, off uint64) int {
			return cmp.Compare(c.UncompressedOffset, off)
		})
		if !found {
			continue
		}
		c := st.Chunks[i]
		rest = append(rest, ls.ChunksFor(bname, int64(c.CompressedOffset), int64(c.CompressedSize))...)
		starts = append(starts, tocStart{bname, st, i})
	}
	if err := ls.Ensure(rest, "tables of contents of "+ls.Label); err != nil {
		return err
	}
	// Tables of contents longer than their first bundle chunk: the header
	// (now here) gives the size; fetch the following chunks in one batch.
	rest = rest[:0]
	for _, t := range starts {
		bf, err := fsys.Open(t.bundle)
		if err != nil {
			continue
		}
		data, err := stingray.ReadDSARChunkData(bf.(io.ReadSeeker), t.st.Chunks[t.i])
		bf.Close()
		if err != nil {
			continue
		}
		size, err := stingray.LoadArchiveSize(bytes.NewReader(data))
		if err != nil {
			continue
		}
		have := int(t.st.Chunks[t.i].UncompressedSize)
		for j := t.i + 1; have < size && j < len(t.st.Chunks); j++ {
			c := t.st.Chunks[j]
			rest = append(rest, ls.ChunksFor(t.bundle, int64(c.CompressedOffset), int64(c.CompressedSize))...)
			have += int(c.UncompressedSize)
		}
	}
	return ls.Ensure(rest, "rest of the tables of contents of "+ls.Label)
}

type tocStart struct {
	bundle string
	st     stingray.DSARStructure
	i      int
}

func readAtFS(fsys fs.FS, name string, p []byte, off int64) error {
	f, err := fsys.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	ra, ok := f.(io.ReaderAt)
	if !ok {
		return errors.New("no ReadAt")
	}
	_, err = ra.ReadAt(p, off)
	return err
}

// partChunks lists the chunks holding one part of a file.
func partChunks(ls *LeanStore, src *Source, id stingray.FileID, t stingray.DataType) ([]leanChunk, error) {
	fi := src.Dir.Files[id]
	if len(fi) == 0 {
		return nil, nil
	}
	ranges, err := src.Dir.RawRanges(fi[0], t)
	if err != nil {
		return nil, err
	}
	var out []leanChunk
	for _, r := range ranges {
		out = append(out, ls.ChunksFor(r.File, r.Offset, r.Size)...)
	}
	return out, nil
}

// Lean opens the build, works out the files (cut content and/or a list,
// plus dependencies) and makes sure every chunk they need is in the store.
func Lean(ctx context.Context, storeDir string, opt LeanOptions) (*LeanRun, error) {
	ls, src, err := OpenLeanSource(ctx, storeDir, opt.Build, opt.Fetch, opt.Say)
	if err != nil {
		return nil, err
	}
	run := &LeanRun{Store: ls, Src: src}
	res := &run.Result
	res.Build = ls.Label
	res.BuildFiles, res.BuildBytes = ls.BuildSize()

	wants := opt.Wants
	for _, w := range wants {
		if w.Build != "" {
			return nil, fmt.Errorf("%s: a lean download takes files from one build (-build), not @%s", w.Text, w.Build)
		}
	}
	if opt.Cut {
		againstIDs := opt.AgainstIDs
		if againstIDs != nil {
			res.Against = opt.AgainstLabel
			say(opt, "files of %s read from the earlier run (its tables of contents are not read again)", opt.AgainstLabel)
		} else {
			als, asrc, err := OpenLeanSource(ctx, storeDir, opt.Against, opt.Fetch, opt.Say)
			if err != nil {
				return nil, fmt.Errorf("opening the build to compare with: %w", err)
			}
			run.against = als
			res.Against = als.Label
			againstIDs = make(map[stingray.FileID]bool, len(asrc.Dir.Files))
			for id := range asrc.Dir.Files {
				againstIDs[id] = true
			}
			res.AgainstIDs = againstIDs
		}
		if res.Against == ls.Label {
			return nil, fmt.Errorf("build %s is the build it is compared with, so it has no cut content", ls.Label)
		}
		var cut []stingray.FileID
		for id := range src.Dir.Files {
			if !againstIDs[id] {
				cut = append(cut, id)
			}
		}
		slices.SortFunc(cut, func(a, b stingray.FileID) int { return a.Cmp(b) })
		res.CutFiles = len(cut)
		say(opt, "%s has %d files that %s does not have (cut content)", ls.Label, len(cut), res.Against)
		var keep []stingray.FileID
		if len(wants) == 0 {
			keep = cut
		} else {
			for _, id := range cut {
				for _, w := range wants {
					if w.Name == id.Name && (w.Type.Value == 0 || w.Type == id.Type) {
						keep = append(keep, id)
						break
					}
				}
			}
			say(opt, "%d of them are on the list", len(keep))
		}
		wants = make([]Want, 0, len(keep))
		for _, id := range keep {
			wants = append(wants, Want{Name: id.Name, Type: id.Type, Text: fmt.Sprintf("%016x.%016x", id.Name.Value, id.Type.Value)})
		}
	}
	if len(wants) == 0 && !opt.EmptyOK {
		return nil, fmt.Errorf("nothing to download: no files asked for")
	}

	// Follow references level by level, fetching each level's file bodies
	// in one batch, so Resolve below reads only what is already here.
	if opt.Deps != DepsNone {
		seen := map[stingray.FileID]bool{}
		var frontier []stingray.FileID
		addID := func(id stingray.FileID) {
			if !seen[id] && src.Has(id) {
				seen[id] = true
				frontier = append(frontier, id)
			}
		}
		for _, w := range wants {
			if w.Type.Value != 0 {
				addID(stingray.FileID{Name: w.Name, Type: w.Type})
			} else {
				for _, id := range src.ByName(w.Name) {
					addID(id)
				}
			}
		}
		if opt.SameName {
			for _, id := range slices.Clone(frontier) {
				if id.Type == TypeUnit {
					for _, o := range src.ByName(id.Name) {
						addID(o)
					}
				}
			}
		}
		for depth := 0; len(frontier) > 0; depth++ {
			if opt.Deps == DepsDirect && depth >= 1 {
				break
			}
			var chunks []leanChunk
			for _, id := range frontier {
				switch id.Type {
				case TypeUnit, TypeMaterial, TypeStateMachine:
					c, err := partChunks(ls, src, id, stingray.DataMain)
					if err != nil {
						return nil, err
					}
					chunks = append(chunks, c...)
				}
			}
			say(opt, "references, level %d: %d files", depth+1, len(frontier))
			if err := ls.Ensure(chunks, fmt.Sprintf("references, level %d", depth+1)); err != nil {
				return nil, err
			}
			next := frontier
			frontier = nil
			for _, id := range next {
				refs, _, err := Refs(src, id)
				if err != nil {
					continue // Resolve notes it
				}
				for _, r := range refs {
					addID(r)
				}
			}
		}
	}

	ls.SetWhy("references")
	plan, err := Resolve([]*Source{src}, wants, ResolveOptions{Deps: opt.Deps, SameName: opt.SameName})
	if err != nil {
		return nil, err
	}
	run.Plan = plan
	for _, w := range plan.Missing {
		res.Missing = append(res.Missing, w.Text)
	}
	res.Notes = plan.Notes

	// Every part of every picked file, in one batch.
	var chunks []leanChunk
	for _, pk := range plan.Files {
		if pk.Asked {
			res.AskedFiles++
		}
		for t := stingray.DataMain; t < stingray.NumDataType; t++ {
			c, err := partChunks(ls, src, pk.ID, t)
			if err != nil {
				return nil, err
			}
			chunks = append(chunks, c...)
		}
		if sz, ok := src.Sizes(pk.ID); ok {
			res.FileBytes += int64(sz[0]) + int64(sz[1]) + int64(sz[2])
		}
	}
	res.Files = len(plan.Files)
	say(opt, "%d files picked (%d asked for), %.1f MiB", res.Files, res.AskedFiles, float64(res.FileBytes)/(1<<20))
	if err := ls.Ensure(chunks, "the picked files"); err != nil {
		return nil, err
	}
	// Read every picked file back: anything the ranges missed is fetched now
	// (counted as late), and every byte is SHA-checked through its chunk.
	before := ls.Stats().FetchedChunks
	ls.SetWhy("reading the picked files back")
	for _, pk := range plan.Files {
		if _, err := src.ReadAll(pk.ID); err != nil {
			return nil, fmt.Errorf("%s %s: %w", NameOr(pk.ID.Type), NameOr(pk.ID.Name), err)
		}
	}
	res.LateFetches = ls.Stats().FetchedChunks - before
	if opt.Tables {
		ls.SetWhy("the build's tables for viewing (type library, entities, armour sets)")
		for _, name := range ViewerTables {
			b, err := fs.ReadFile(src.Dir.FS, "game/"+name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				res.Notes = append(res.Notes, fmt.Sprintf("table game/%s could not be fetched: %v", name, err))
				continue
			}
			res.TableBytes += int64(len(b))
		}
	}
	res.BuildChunks = ls.Stats()
	res.NeededChunks = ls.Needed()
	if run.against != nil {
		res.AgainstChunks = run.against.Stats()
		res.NeededChunks = append(res.NeededChunks, run.against.Needed()...)
		slices.Sort(res.NeededChunks)
		res.NeededChunks = slices.Compact(res.NeededChunks)
	}
	return run, nil
}

// WriteList writes the picked files as a selection list ("name.type" hash
// pairs with a comment), which patch-exporter export reads with -deps none.
func (run *LeanRun) WriteList(w io.Writer) error {
	if _, err := fmt.Fprintf(w, "# lean download of build %s: %d files\n", run.Result.Build, len(run.Plan.Files)); err != nil {
		return err
	}
	for _, pk := range run.Plan.Files {
		if _, err := fmt.Fprintf(w, "0x%016x.0x%016x\t# %s %s (%s)\n", pk.ID.Name.Value, pk.ID.Type.Value, NameOr(pk.ID.Type), NameOr(pk.ID.Name), pk.Reason); err != nil {
			return err
		}
	}
	return nil
}

// WriteAgainstIDs writes a build's file list (name and type hashes, gzip)
// so later lean runs against the same build skip its tables of contents.
func WriteAgainstIDs(path, label string, ids map[stingray.FileID]bool) error {
	return writeFileAtomic(path, func(w io.Writer) error {
		zw := gzip.NewWriter(w)
		if _, err := fmt.Fprintf(zw, "# files of build\t%s\n", label); err != nil {
			return err
		}
		sorted := slices.SortedFunc(maps.Keys(ids), func(a, b stingray.FileID) int { return a.Cmp(b) })
		for _, id := range sorted {
			if _, err := fmt.Fprintf(zw, "%016x.%016x\n", id.Name.Value, id.Type.Value); err != nil {
				return err
			}
		}
		return zw.Close()
	})
}

// ReadAgainstIDs reads what [WriteAgainstIDs] wrote: the build label and its files.
func ReadAgainstIDs(path string) (string, map[stingray.FileID]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	sc := bufio.NewScanner(zr)
	label := ""
	ids := map[stingray.FileID]bool{}
	for line := 1; sc.Scan(); line++ {
		s := sc.Text()
		if l, ok := strings.CutPrefix(s, "# files of build\t"); ok && line == 1 {
			label = l
			continue
		}
		n, t, ok := strings.Cut(s, ".")
		name, err1 := stingray.ParseHash(n)
		typ, err2 := stingray.ParseHash(t)
		if !ok || err1 != nil || err2 != nil {
			return "", nil, fmt.Errorf("%s line %d: not a file id", path, line)
		}
		ids[stingray.FileID{Name: name, Type: typ}] = true
	}
	if err := sc.Err(); err != nil {
		return "", nil, err
	}
	if label == "" || len(ids) == 0 {
		return "", nil, fmt.Errorf("%s: not a build file list", path)
	}
	return label, ids, nil
}
