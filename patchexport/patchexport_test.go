// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xypwn/filediver/stingray"
)

func testEntries() []Entry {
	r := rand.New(rand.NewSource(1))
	blob := func(n int) []byte {
		b := make([]byte, n)
		r.Read(b)
		return b
	}
	return []Entry{
		{ID: stingray.FileID{Name: stingray.Sum("content/a"), Type: TypeUnit}, Parts: [3][]byte{blob(1000), nil, blob(5000)}},
		{ID: stingray.FileID{Name: stingray.Sum("content/a_mat"), Type: TypeMaterial}, Parts: [3][]byte{blob(77), nil, nil}},
		{ID: stingray.FileID{Name: stingray.Sum("content/tex1"), Type: TypeTexture}, Parts: [3][]byte{blob(192), blob(300000), blob(4096)}},
		{ID: stingray.FileID{Name: stingray.Sum("content/tex2"), Type: TypeTexture}, Parts: [3][]byte{blob(192), blob(1), blob(33)}},
		{ID: stingray.FileID{Name: stingray.Sum("content/shaders"), Type: stingray.Sum("shader_library")}, Parts: [3][]byte{blob(3000), nil, blob(700)}, MainAlign: 256, GPUAlign: 256},
	}
}

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	es := testEntries()
	hdr := &stingray.HeaderData{}
	hdr.Unk00[4] = 0xce
	lay, err := WriteArchive(dir, BootArchive, 3, es, hdr, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(lay.Paths[0]); got != "9ba626afa44a3aa3.patch_3" {
		t.Fatalf("name %s", got)
	}
	if filepath.Base(lay.Paths[2]) != "9ba626afa44a3aa3.patch_3.gpu_resources" {
		t.Fatal(lay.Paths[2])
	}
	o, err := OpenArchiveFiles(lay.Paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if p := o.Check(); len(p) > 0 {
		t.Fatal(p)
	}
	if o.Archive.Header.Unk00[4] != 0xce {
		t.Fatal("header bytes not kept")
	}
	byID := map[stingray.FileID]Entry{}
	for _, e := range es {
		byID[e.ID] = e
	}
	for i, f := range o.Archive.Files {
		e := byID[f.ID]
		for ty := range stingray.NumDataType {
			if !bytes.Equal(o.Part(i, ty), e.Parts[ty]) {
				t.Fatalf("entry %d part %v differs", i, ty)
			}
		}
		if f.ID.Type == stingray.Sum("shader_library") && (f.MainAlignment != 256 || f.Offsets[0]%256 != 0 || f.Offsets[2]%256 != 0) {
			t.Fatalf("shader library alignment %+v", f)
		}
	}
	if _, err := WriteArchive(dir, BootArchive, 3, es, nil, false); err == nil {
		t.Fatal("overwrote without force")
	}
	if _, err := WriteArchive(dir, BootArchive, 3, es, nil, true); err != nil {
		t.Fatal(err)
	}
}

// A loose archive named after the boot archive opens as a game data folder in
// Filediver's reader, and reads back the same bytes.
func TestLooseOpensAsDataDir(t *testing.T) {
	dir := t.TempDir()
	es := testEntries()
	if _, err := WriteArchive(dir, BootArchive, -1, es, nil, false); err != nil {
		t.Fatal(err)
	}
	dd, err := stingray.OpenDataDir(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dd.Files) != len(es) {
		t.Fatalf("%d files", len(dd.Files))
	}
	for _, e := range es {
		for ty := range stingray.NumDataType {
			b, err := dd.Read(e.ID, ty)
			if len(e.Parts[ty]) == 0 {
				continue
			}
			if err != nil || !bytes.Equal(b, e.Parts[ty]) {
				t.Fatalf("%v %v: %v", e.ID, ty, err)
			}
		}
	}
	src, err := Open(context.Background(), dir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ar, err := src.TOC(BootArchive)
	if err != nil || len(ar.Files) != len(es) {
		t.Fatal(err)
	}
	if ma, ga := src.Alignment(es[4].ID); ma != 256 || ga != 256 {
		t.Fatal(ma, ga)
	}
	// re-export from the loose archive with dependency mode none
	plan, err := Resolve([]*Source{src}, []Want{{Name: es[0].ID.Name, Text: "a"}, {Name: stingray.Sum("nope"), Text: "nope"}}, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 1 || len(plan.Missing) != 1 {
		t.Fatalf("%+v", plan)
	}
}

func TestGuard(t *testing.T) {
	base := t.TempDir()
	game := filepath.Join(base, "SteamLibrary", "steamapps", "common", "x", "data")
	if err := CheckOutputDir(game); err == nil {
		t.Fatal("steamapps accepted")
	}
	g2 := filepath.Join(base, "Games", "HD", "data")
	os.MkdirAll(g2, 0o755)
	os.WriteFile(filepath.Join(g2, "bundles.nxa"), nil, 0o644)
	if err := CheckOutputDir(filepath.Join(g2, "sub")); err == nil {
		t.Fatal("folder under bundles.nxa accepted")
	}
	g3 := filepath.Join(base, "copy")
	os.MkdirAll(g3, 0o755)
	for i := range 20 {
		os.WriteFile(filepath.Join(g3, strings.Repeat("a", 15)+string(rune('a'+i%6))+strings.Repeat("", i)), nil, 0o644)
	}
	for i := range 12 {
		os.WriteFile(filepath.Join(g3, "0123456789abcd"+string(rune('a'+i/6))+string(rune('a'+i%6))), nil, 0o644)
	}
	if err := CheckOutputDir(g3); err == nil {
		t.Fatal("data folder copy accepted")
	}
	if err := CheckOutputDir(filepath.Join(base, "exports", "patch")); err != nil {
		t.Fatal(err)
	}
}

func TestParseWant(t *testing.T) {
	cases := map[string]Want{
		"unit:0x1234567890abcdef":               {Type: TypeUnit, Name: stingray.Hash{Value: 0x1234567890abcdef}},
		"unit:content/x/y":                      {Type: TypeUnit, Name: stingray.Sum("content/x/y")},
		"1234567890ABCDEF":                      {Name: stingray.Hash{Value: 0x1234567890abcdef}},
		"0x1234567890abcdef.0xe0a48d0be9a7453f": {Type: stingray.Hash{Value: 0xe0a48d0be9a7453f}, Name: stingray.Hash{Value: 0x1234567890abcdef}},
		"e0a48d0be9a7453f:0x1234567890abcdef":   {Type: stingray.Hash{Value: 0xe0a48d0be9a7453f}, Name: stingray.Hash{Value: 0x1234567890abcdef}},
	}
	if w, _ := ParseWant("unit:0x1234567890abcdef@2026-12-08"); w.Build != "2026-12-08" || w.Type != TypeUnit {
		t.Errorf("%+v", w)
	}
	for in, want := range cases {
		got, err := ParseWant(in)
		if err != nil || got.Type != want.Type || got.Name != want.Name {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	ws, err := ParseList(strings.NewReader("# cut\nunit:0x1234567890abcdef  some comment\n\ntexture\t0x00000000000000ff\n0x00000000000000aa,x\nunit:0x00000000000000bb\t@2024-02-08\n"))
	if err != nil || len(ws) != 4 || ws[1].Type != TypeTexture || ws[2].Type.Value != 0 || ws[3].Build != "2024-02-08" || ws[3].Name.Value != 0xbb {
		t.Fatalf("%+v %v", ws, err)
	}
}

// Only the viewer tables are copied, never program files that share data/game.
func TestCopyTablesWhitelist(t *testing.T) {
	src := t.TempDir()
	if _, err := WriteArchive(src, BootArchive, -1, testEntries(), nil, false); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(src, "game"), 0o755)
	os.WriteFile(filepath.Join(src, "game", "game.dll"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(src, "game", "generated_entities.dl_bin"), []byte("ents"), 0o644)
	s, err := Open(context.Background(), src, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "data", "game")
	n, size, err := s.CopyTables(out)
	if err != nil || n != 1 || size != 4 {
		t.Fatal(n, size, err)
	}
	if _, err := os.Stat(filepath.Join(out, "game.dll")); err == nil {
		t.Fatal("copied a program file")
	}
}
