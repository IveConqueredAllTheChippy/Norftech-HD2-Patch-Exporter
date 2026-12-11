// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/xypwn/filediver/stingray"
)

// Opened is an archive read back from disk (any archive in the game's
// three-file format, plain or patch).
type Opened struct {
	Archive stingray.Archive
	Paths   [stingray.NumDataType]string
	Data    [stingray.NumDataType][]byte
}

// OpenArchiveFiles reads an archive's three files. mainPath is the main file
// (e.g. 9ba626afa44a3aa3.patch_0); a missing .stream / .gpu_resources file
// counts as empty.
func OpenArchiveFiles(mainPath string) (*Opened, error) {
	o := &Opened{}
	for t := range stingray.NumDataType {
		p := mainPath + t.ArchiveFileExtension()
		o.Paths[t] = p
		b, err := os.ReadFile(p)
		if err != nil {
			if t != stingray.DataMain && os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		o.Data[t] = b
	}
	base := filepath.Base(mainPath)
	hashPart, _, _ := strings.Cut(base, ".")
	ar, err := stingray.LoadArchive(hashPart, bytes.NewReader(o.Data[stingray.DataMain]))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", mainPath, err)
	}
	o.Archive = *ar
	return o, nil
}

// Part returns one part of one entry.
func (o *Opened) Part(i int, t stingray.DataType) []byte {
	f := o.Archive.Files[i]
	off, n := f.Offsets[t], uint64(f.Sizes[t])
	if n == 0 || off+n > uint64(len(o.Data[t])) {
		return nil
	}
	return o.Data[t][off : off+n]
}

// Check lists everything about the archive that differs from how the game
// lays out its own archives. An empty result means it is well formed.
func (o *Opened) Check() []string {
	var probs []string
	add := func(f string, a ...any) { probs = append(probs, fmt.Sprintf(f, a...)) }
	ar := o.Archive
	tocLen := uint64(headerSize + typeSize*len(ar.Types) + entrySize*len(ar.Files))
	counts := map[stingray.Hash]uint32{}
	var mainBuf, gpuBuf uint64
	for i, f := range ar.Files {
		counts[f.ID.Type]++
		if i > 0 {
			p := ar.Files[i-1].ID
			if c := cmp.Compare(p.Type.Value, f.ID.Type.Value); c > 0 || (c == 0 && p.Name.Value >= f.ID.Name.Value) {
				add("entry %d is not sorted by type, then name", i)
			}
		}
		for t := range stingray.NumDataType {
			if end := f.Offsets[t] + uint64(f.Sizes[t]); f.Sizes[t] > 0 && end > uint64(len(o.Data[t])) {
				add("entry %d (%016x.%016x): %v part ends at %d, file is %d bytes", i, f.ID.Name.Value, f.ID.Type.Value, t, end, len(o.Data[t]))
			}
		}
		if f.Sizes[0] > 0 && f.Offsets[0] < tocLen {
			add("entry %d: main part overlaps the table of contents", i)
		}
		if f.MainAlignment > 0 && f.Offsets[0]%uint64(f.MainAlignment) != 0 {
			add("entry %d: main part not aligned to %d", i, f.MainAlignment)
		}
		if f.Sizes[2] > 0 && f.GPUAlignment > 0 && f.Offsets[2]%uint64(f.GPUAlignment) != 0 {
			add("entry %d: GPU part not aligned to %d", i, f.GPUAlignment)
		}
		if f.MainBufferOffset != mainBuf || f.GPUBufferOffset != gpuBuf {
			add("entry %d: buffer offsets %d/%d, game layout would be %d/%d", i, f.MainBufferOffset, f.GPUBufferOffset, mainBuf, gpuBuf)
		}
		mainBuf += alignUp(uint64(f.Sizes[0]), 256)
		gpuBuf += alignUp(uint64(f.Sizes[2]), 256)
	}
	for i, t := range ar.Types {
		if counts[t.Name] != t.Count {
			add("type %d (%016x): count %d, entries %d", i, t.Name.Value, t.Count, counts[t.Name])
		}
		if i > 0 && ar.Types[i-1].Name.Value >= t.Name.Value {
			add("type %d is not sorted", i)
		}
	}
	if ar.Header.ApproxMainSize != mainBuf || ar.Header.ApproxGPUSize != gpuBuf {
		add("header sizes %d/%d, game layout would be %d/%d", ar.Header.ApproxMainSize, ar.Header.ApproxGPUSize, mainBuf, gpuBuf)
	}
	return probs
}
