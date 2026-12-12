// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

// Package patchexport reads game files from an archived build (a BuildArchiver
// chunk store) or from a copy of a game data folder, and writes them into a
// small archive in the game's own three-file format (main, .stream,
// .gpu_resources), named like a patch archive (<archive>.patch_N).
//
// It only reads and writes files. It never starts, attaches to or talks to
// the game, and it refuses to write into a game install.
package patchexport

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/xypwn/filediver/buildarchive"
	"github.com/xypwn/filediver/stingray"
)

// Source is one opened build: either a build in a game version archive
// (chunk store) or a plain game data folder.
type Source struct {
	// Label names the build ("2026-12-08", or the folder for a plain data folder).
	Label string
	// Title is the build's patch title when the archive knows it.
	Title string
	Dir   *stingray.DataDir

	mu     sync.Mutex
	tocs   map[stingray.Hash]*stingray.Archive
	byName map[stingray.Hash][]stingray.FileID
}

// IsStore reports whether path is a game version archive (chunk store).
func IsStore(path string) bool { return buildarchive.IsStore(path) }

// Builds lists the builds of a game version archive, oldest first.
func Builds(storeDir string) ([]*buildarchive.Build, error) {
	s, err := buildarchive.Open(storeDir, 0)
	if err != nil {
		return nil, err
	}
	return s.Builds, nil
}

var (
	storesMu sync.Mutex
	stores   = map[string]*buildarchive.Store{}
)

func openStore(dir string) (*buildarchive.Store, error) {
	storesMu.Lock()
	defer storesMu.Unlock()
	if s, ok := stores[dir]; ok {
		return s, nil
	}
	s, err := buildarchive.Open(dir, 0)
	if err != nil {
		return nil, err
	}
	stores[dir] = s
	return s, nil
}

// Open opens one build. path is a game version archive (then build picks the
// build: "" or "newest" for the newest main-branch build, else a date/label as
// BuildArchiver shows it) or a game data folder (build must be empty).
// onProgress may be nil.
func Open(ctx context.Context, path, build string, onProgress func(curr, total int)) (*Source, error) {
	if buildarchive.IsStore(path) {
		s, err := openStore(path)
		if err != nil {
			return nil, err
		}
		if build == "newest" {
			build = ""
		}
		b, err := s.Find(build)
		if err != nil {
			return nil, err
		}
		fsys, err := b.DataFS()
		if err != nil {
			return nil, err
		}
		dd, err := stingray.OpenDataDirFS(ctx, fsys, b.Label(), onProgress)
		if err != nil {
			return nil, err
		}
		return &Source{Label: b.Label(), Title: b.Title(), Dir: dd, tocs: map[stingray.Hash]*stingray.Archive{}}, nil
	}
	if build != "" && build != "newest" {
		return nil, fmt.Errorf("%s is not a game version archive, so -build %q can't be used", path, build)
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	// A game folder (as Filediver's settings name it) holds its archives in data/.
	if fi, err := os.Stat(filepath.Join(path, "data")); err == nil && fi.IsDir() {
		path = filepath.Join(path, "data")
	}
	dd, err := stingray.OpenDataDir(ctx, path, onProgress)
	if err != nil {
		return nil, err
	}
	return &Source{Label: "folder", Dir: dd, tocs: map[stingray.Hash]*stingray.Archive{}}, nil
}

// Has reports whether the build has the file.
func (s *Source) Has(id stingray.FileID) bool { return len(s.Dir.Files[id]) > 0 }

// ReadAll reads all three parts of a file (missing parts are nil).
func (s *Source) ReadAll(id stingray.FileID) ([3][]byte, error) {
	var parts [3][]byte
	if !s.Has(id) {
		return parts, stingray.ErrFileNotExist
	}
	for t := stingray.DataMain; t < stingray.NumDataType; t++ {
		b, err := s.Dir.Read(id, t)
		if err != nil && !errors.Is(err, stingray.ErrFileDataTypeNotExist) {
			return parts, fmt.Errorf("reading %v part of %016x.%016x: %w", t, id.Name.Value, id.Type.Value, err)
		}
		parts[t] = b
	}
	return parts, nil
}

// Sizes gives the sizes of a file's three parts without reading them.
func (s *Source) Sizes(id stingray.FileID) (sz [3]uint32, ok bool) {
	fi := s.Dir.Files[id]
	if len(fi) == 0 {
		return sz, false
	}
	for t := range stingray.NumDataType {
		sz[t] = fi[0].Files[t].Size
	}
	return sz, true
}

// ArchiveOf gives the archive the build reads the file from.
func (s *Source) ArchiveOf(id stingray.FileID) (stingray.Hash, bool) {
	fi := s.Dir.Files[id]
	if len(fi) == 0 {
		return stingray.Hash{}, false
	}
	return fi[0].ArchiveID, true
}

// TOC reads the table of contents (header, types, file entries) of one
// archive of the build. Results are cached.
func (s *Source) TOC(archive stingray.Hash) (*stingray.Archive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ar, ok := s.tocs[archive]; ok {
		return ar, nil
	}
	data, err := s.tocBytes(archive)
	if err != nil {
		return nil, fmt.Errorf("reading the table of contents of archive %016x: %w", archive.Value, err)
	}
	ar, err := stingray.LoadArchive(fmt.Sprintf("%016x", archive.Value), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	s.tocs[archive] = ar
	return ar, nil
}

// TOCBytes reads the raw table of contents bytes of one archive.
func (s *Source) TOCBytes(archive stingray.Hash) ([]byte, error) { return s.tocBytes(archive) }

func (s *Source) tocBytes(archive stingray.Hash) ([]byte, error) {
	d := s.Dir
	name := fmt.Sprintf("%016x", archive.Value)
	if !d.IsSlimEdition {
		f, err := d.FS.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return readTOC(f)
	}
	if dsars, ok := d.SingleArchiveBundles[archive]; ok && dsars[stingray.DataMain].Valid {
		f, err := d.FS.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		rs, ok := f.(io.ReadSeeker)
		if !ok {
			return nil, errors.New("file system does not support seeking")
		}
		var buf bytes.Buffer
		for _, chk := range dsars[stingray.DataMain].Chunks {
			b, err := stingray.ReadDSARChunkData(rs, chk)
			if err != nil {
				return nil, err
			}
			buf.Write(b)
			if n, err := stingray.LoadArchiveSize(bytes.NewReader(buf.Bytes())); err == nil && buf.Len() >= n {
				return buf.Bytes()[:n], nil
			}
		}
		return readTOC(bytes.NewReader(buf.Bytes()))
	}
	idxs, ok := d.ArchiveDSAAIndices[archive]
	if !ok || d.DSAA == nil {
		return nil, fs.ErrNotExist
	}
	item := d.DSAA.Archives[idxs[stingray.DataMain]]
	var buf bytes.Buffer
	want := -1
	for i, ent := range item.Entries {
		end := item.Header.Size
		if i+1 < len(item.Entries) {
			end = uint64(item.Entries[i+1].ArchiveOffset)
		}
		size := end - uint64(ent.ArchiveOffset)
		bundle := d.Bundles[ent.BundleIndex]
		chunks := bundle.DSAR.Chunks
		ci, found := slices.BinarySearchFunc(chunks, ent.UncompressedBundleOffset, func(c stingray.DSARChunk, off uint32) int {
			return cmp.Compare(c.UncompressedOffset, uint64(off))
		})
		if !found {
			return nil, errors.New("no bundle chunk for archive entry")
		}
		f, err := d.FS.Open(bundle.Filename)
		if err != nil {
			return nil, err
		}
		rs, ok := f.(io.ReadSeeker)
		if !ok {
			f.Close()
			return nil, errors.New("file system does not support seeking")
		}
		var written uint64
		for written < size && ci < len(chunks) {
			b, err := stingray.ReadDSARChunkData(rs, chunks[ci])
			if err != nil {
				f.Close()
				return nil, err
			}
			buf.Write(b)
			written += uint64(len(b))
			ci++
			if want < 0 {
				if n, err := stingray.LoadArchiveSize(bytes.NewReader(buf.Bytes())); err == nil {
					want = n
				}
			}
			if want >= 0 && buf.Len() >= want {
				f.Close()
				return buf.Bytes()[:want], nil
			}
		}
		f.Close()
	}
	return nil, errors.New("archive ended before its table of contents")
}

func readTOC(r io.Reader) ([]byte, error) {
	var hdr [72]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n, err := stingray.LoadArchiveSize(bytes.NewReader(hdr[:]))
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, hdr[:])
	if _, err := io.ReadFull(r, out[72:]); err != nil {
		return nil, err
	}
	return out, nil
}

// ByName lists the build's files with this name hash (any type).
func (s *Source) ByName(name stingray.Hash) []stingray.FileID {
	s.mu.Lock()
	if s.byName == nil {
		s.byName = map[stingray.Hash][]stingray.FileID{}
		for id := range s.Dir.Files {
			s.byName[id.Name] = append(s.byName[id.Name], id)
		}
		for _, v := range s.byName {
			slices.SortFunc(v, func(a, b stingray.FileID) int { return a.Cmp(b) })
		}
	}
	s.mu.Unlock()
	return s.byName[name]
}

// Alignment gives the main and GPU alignment the build's own archive uses for
// the file (16/64 when unknown).
func (s *Source) Alignment(id stingray.FileID) (mainAlign, gpuAlign uint32) {
	mainAlign, gpuAlign = 16, 64
	arID, ok := s.ArchiveOf(id)
	if !ok {
		return
	}
	ar, err := s.TOC(arID)
	if err != nil {
		return
	}
	for _, f := range ar.Files {
		if f.ID == id {
			if f.MainAlignment > 0 {
				mainAlign = f.MainAlignment
			}
			if f.GPUAlignment > 0 {
				gpuAlign = f.GPUAlignment
			}
			break
		}
	}
	return
}

// ViewerTables are the data/game files Filediver reads to show models the
// way the build had them: the type library, entity data (mounts, units,
// visibility masks) and armour kit data. Only these are copied, never the
// game's program files that also sit in data/game.
var ViewerTables = []string{
	"dl_library.dl_typelib",
	"generated_entities.dl_bin",
	"generated_customization_armor_sets.dl_bin",
	"generated_customization_passive_bonuses.dl_bin",
}

// CopyTables copies the build's [ViewerTables] into dir and returns the
// number of files and bytes; a build without one of them just lacks it. It is
// for viewing folders only: never put game tables into a patch.
func (s *Source) CopyTables(dir string) (int, int64, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, 0, err
	}
	var n int
	var total int64
	for _, name := range ViewerTables {
		b, err := fs.ReadFile(s.Dir.FS, "game/"+name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return n, total, err
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			return n, total, err
		}
		n++
		total += int64(len(b))
	}
	return n, total, nil
}
