// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/xypwn/filediver/stingray"
)

// BootArchive is the archive most patch mods are named after
// (9ba626afa44a3aa3.patch_0); it is also the archive whose presence makes a
// folder open as a game data folder in Filediver.
var BootArchive = stingray.Hash{Value: 0x9ba626afa44a3aa3}

// Entry is one game file to put into an archive.
type Entry struct {
	ID    stingray.FileID
	Parts [stingray.NumDataType][]byte
	// MainAlign and GPUAlign come from the source archive's entry (16/64 for
	// almost every type; 256/256 for shader libraries and flow). Zero means
	// 16/64.
	MainAlign, GPUAlign uint32
}

// Layout describes where everything went in a written archive.
type Layout struct {
	Archive stingray.Archive
	// Paths of the main, .stream and .gpu_resources files.
	Paths [stingray.NumDataType]string
	Sizes [stingray.NumDataType]int64
}

// ArchiveFileNames gives the three file names of an archive. patch < 0 means
// a plain archive (<hash>, <hash>.stream, <hash>.gpu_resources); else a patch
// archive (<hash>.patch_N, <hash>.patch_N.stream, <hash>.patch_N.gpu_resources).
func ArchiveFileNames(base stingray.Hash, patch int) [stingray.NumDataType]string {
	main := fmt.Sprintf("%016x", base.Value)
	if patch >= 0 {
		main += fmt.Sprintf(".patch_%d", patch)
	}
	var n [stingray.NumDataType]string
	for t := range stingray.NumDataType {
		n[t] = main + t.ArchiveFileExtension()
	}
	return n
}

const (
	headerSize = 72
	typeSize   = 32
	entrySize  = 80
)

func alignUp(v, a uint64) uint64 {
	if a <= 1 {
		return v
	}
	return (v + a - 1) / a * a
}

// BuildArchive lays out entries the way the game's own archives are laid out
// (checked against every archive of the 2024-02-08 and 2026-12-08 builds):
//   - entries sorted by type hash, then name hash; types in the same order;
//   - type records: alignment 16/64 (or what the source used);
//   - main data after the table of contents, which is padded to 256 bytes;
//     each file's main part aligned to its main alignment;
//   - .stream parts aligned to 64, .gpu_resources parts to the GPU alignment
//     (at least 64);
//   - per-file "buffer offsets" and the header's two size fields are the
//     running sums of the main / GPU sizes each rounded up to 256, as in the
//     game's archives.
//
// header supplies the header's unknown bytes (copied from the archive the
// patch is named after when known); it may be nil.
func BuildArchive(id stingray.Hash, entries []Entry, header *stingray.HeaderData) (stingray.Archive, [stingray.NumDataType][]byte, error) {
	var bufs [stingray.NumDataType][]byte
	es := slices.Clone(entries)
	slices.SortFunc(es, func(a, b Entry) int {
		if c := cmp.Compare(a.ID.Type.Value, b.ID.Type.Value); c != 0 {
			return c
		}
		return cmp.Compare(a.ID.Name.Value, b.ID.Name.Value)
	})
	for i := 1; i < len(es); i++ {
		if es[i].ID == es[i-1].ID {
			return stingray.Archive{}, bufs, fmt.Errorf("file %016x.%016x listed twice", es[i].ID.Name.Value, es[i].ID.Type.Value)
		}
	}
	ar := stingray.Archive{ID: id}
	if header != nil {
		ar.Header = *header
	}
	for i := range es {
		if es[i].MainAlign == 0 {
			es[i].MainAlign = 16
		}
		if es[i].GPUAlign == 0 {
			es[i].GPUAlign = 64
		}
		if n := len(ar.Types); n == 0 || ar.Types[n-1].Name != es[i].ID.Type {
			ar.Types = append(ar.Types, stingray.TypeData{Name: es[i].ID.Type, MainAlignment: es[i].MainAlign, GPUAlignment: es[i].GPUAlign})
		}
		t := &ar.Types[len(ar.Types)-1]
		t.Count++
		t.MainAlignment = max(t.MainAlignment, es[i].MainAlign)
		t.GPUAlignment = max(t.GPUAlignment, es[i].GPUAlign)
	}
	tocLen := uint64(headerSize + typeSize*len(ar.Types) + entrySize*len(es))
	var main, stream, gpu bytes.Buffer
	main.Write(make([]byte, alignUp(tocLen, 256)))
	var mainBuf, gpuBuf uint64
	for i, e := range es {
		fd := stingray.FileData{
			ID:               e.ID,
			MainBufferOffset: mainBuf,
			GPUBufferOffset:  gpuBuf,
			MainAlignment:    e.MainAlign,
			GPUAlignment:     e.GPUAlign,
			Index:            uint32(i),
		}
		for t, x := range []struct {
			buf   *bytes.Buffer
			align uint64
		}{{&main, uint64(e.MainAlign)}, {&stream, max(64, uint64(e.GPUAlign))}, {&gpu, max(64, uint64(e.GPUAlign))}} {
			data := e.Parts[t]
			if uint64(len(data)) > 0xffffffff {
				return ar, bufs, fmt.Errorf("file %016x.%016x: %v part is over 4 GiB", e.ID.Name.Value, e.ID.Type.Value, stingray.DataType(t))
			}
			if len(data) > 0 {
				x.buf.Write(make([]byte, alignUp(uint64(x.buf.Len()), x.align)-uint64(x.buf.Len())))
			}
			fd.Offsets[t] = uint64(x.buf.Len())
			fd.Sizes[t] = uint32(len(data))
			x.buf.Write(data)
		}
		mainBuf += alignUp(uint64(len(e.Parts[stingray.DataMain])), 256)
		gpuBuf += alignUp(uint64(len(e.Parts[stingray.DataGPU])), 256)
		ar.Files = append(ar.Files, fd)
	}
	ar.Header.MagicNum = [4]byte{0x11, 0x00, 0x00, 0xf0}
	ar.Header.NumTypes = uint32(len(ar.Types))
	ar.Header.NumFiles = uint32(len(ar.Files))
	ar.Header.ApproxMainSize = mainBuf
	ar.Header.ApproxGPUSize = gpuBuf
	var toc bytes.Buffer
	for _, v := range []any{ar.Header, ar.Types, ar.Files} {
		if err := binary.Write(&toc, binary.LittleEndian, v); err != nil {
			return ar, bufs, err
		}
	}
	if uint64(toc.Len()) != tocLen {
		return ar, bufs, fmt.Errorf("table of contents is %d bytes, expected %d", toc.Len(), tocLen)
	}
	bufs[stingray.DataMain] = main.Bytes()
	copy(bufs[stingray.DataMain], toc.Bytes())
	// Patch archives written by the community's Blender SDK are padded to at
	// least 256 bytes per entry; the game accepts them, so do the same.
	if min := 256 * len(es); len(bufs[stingray.DataMain]) < min {
		bufs[stingray.DataMain] = append(bufs[stingray.DataMain], make([]byte, min-len(bufs[stingray.DataMain]))...)
	}
	bufs[stingray.DataStream] = stream.Bytes()
	bufs[stingray.DataGPU] = gpu.Bytes()
	return ar, bufs, nil
}

// WriteArchive builds the archive and writes its three files into dir.
// Existing files are only replaced when overwrite is set.
func WriteArchive(dir string, base stingray.Hash, patch int, entries []Entry, header *stingray.HeaderData, overwrite bool) (*Layout, error) {
	if err := CheckOutputDir(dir); err != nil {
		return nil, err
	}
	ar, bufs, err := BuildArchive(base, entries, header)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	names := ArchiveFileNames(base, patch)
	lay := &Layout{Archive: ar}
	for t := range stingray.NumDataType {
		p := filepath.Join(dir, names[t])
		if !overwrite {
			if _, err := os.Stat(p); err == nil {
				return nil, fmt.Errorf("%s already exists (use -force to replace it)", p)
			}
		}
		lay.Paths[t] = p
		lay.Sizes[t] = int64(len(bufs[t]))
	}
	for t := range stingray.NumDataType {
		tmp := lay.Paths[t] + ".tmp"
		if err := os.WriteFile(tmp, bufs[t], 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, lay.Paths[t]); err != nil {
			return nil, err
		}
	}
	return lay, nil
}
