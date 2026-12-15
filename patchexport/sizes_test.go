// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/xypwn/filediver/stingray"
)

// addBuild chunks every file of dataDir into the store as build date.
func addBuild(t *testing.T, store, date, dataDir string, chunkSize int, withChunks bool) {
	t.Helper()
	ents, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var files []any
	for _, e := range ents {
		content, err := os.ReadFile(filepath.Join(dataDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var chunks [][]any
		for off := 0; off < len(content); off += chunkSize {
			part := content[off:min(off+chunkSize, len(content))]
			sum := sha1.Sum(part)
			sha := hex.EncodeToString(sum[:])
			chunks = append(chunks, []any{sha, off, len(part)})
			if withChunks {
				d := filepath.Join(store, "chunks", sha[:2])
				os.MkdirAll(d, 0o755)
				var b bytes.Buffer
				zw := zlib.NewWriter(&b)
				zw.Write(part)
				zw.Close()
				os.WriteFile(filepath.Join(d, sha+".z"), b.Bytes(), 0o644)
			}
		}
		files = append(files, map[string]any{"name": "data/" + e.Name(), "size": len(content), "sha": "", "chunks": chunks})
	}
	os.MkdirAll(filepath.Join(store, "chunks"), 0o755)
	os.MkdirAll(filepath.Join(store, "index"), 0o755)
	f, err := os.Create(filepath.Join(store, "index", date+"_None.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zw := gzip.NewWriter(f)
	json.NewEncoder(zw).Encode(map[string]any{"date": date, "branch": "None", "title": "t", "files": files})
	zw.Close()
	f.Close()
}

// twoBuilds: an old build with all test entries and a newest build without
// tex2 and the shader library (the old build's cut content).
func twoBuilds(t *testing.T, store string, withChunks bool) []Entry {
	es := testEntries()
	old, cur := t.TempDir(), t.TempDir()
	if _, err := WriteArchive(old, BootArchive, -1, es, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteArchive(cur, BootArchive, -1, es[:3], nil, false); err != nil {
		t.Fatal(err)
	}
	addBuild(t, store, "2024-02-08", old, 4096, withChunks)
	addBuild(t, store, "2026-12-08", cur, 4096, withChunks)
	return es
}

func TestSizesMeasureBuild(t *testing.T) {
	store := t.TempDir()
	es := twoBuilds(t, store, true)
	ctx := context.Background()
	label, ids, toc, err := AgainstIDs(ctx, store, "")
	if err != nil {
		t.Fatal(err)
	}
	if label != "2026-12-08" || len(ids) != 3 || len(toc) == 0 {
		t.Fatalf("against %s: %d files, %d toc chunks", label, len(ids), len(toc))
	}
	bs, files, bc, err := MeasureBuild(ctx, store, "2024-02-08", SizesOptions{
		Against: ids,
		Rows:    []SizeRow{{Build: "2024-02-08", ID: es[2].ID}, {Build: "2024-02-08", ID: es[3].ID}, {Build: "2024-02-08", ID: stingray.FileID{Name: stingray.Sum("nope"), Type: TypeUnit}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bs.CutFiles != 2 || bs.TOCBytes <= 0 || bs.BuildBytes <= 0 {
		t.Fatalf("%+v", bs)
	}
	if bs.CutBytes <= 0 || bs.CutBytes > bs.BuildBytes {
		t.Fatalf("cut bytes %d of %d", bs.CutBytes, bs.BuildBytes)
	}
	for sha := range bc.Cut {
		if _, ok := bc.TOC[sha]; ok {
			t.Fatal("a toc chunk is counted as cut content")
		}
	}
	if len(files) != 2 {
		t.Fatalf("%d file rows (the file the build lacks must be skipped)", len(files))
	}
	// tex1 (300 KB gpu part) is far bigger than tex2.
	if files[0].FullBytes < 290000 || files[0].OwnBytes > files[0].FullBytes || files[1].FullBytes >= files[0].FullBytes {
		t.Fatalf("%+v", files)
	}

	// Write, save, read back.
	var b bytes.Buffer
	b.WriteString("# test\nagainst\t2026-12-08\t123\n")
	if err := WriteBuildLines(&b, bs, files); err != nil {
		t.Fatal(err)
	}
	b.WriteString("all\t2\t1\t2\t3\n")
	tab, err := ReadSizeTable(&b)
	if err != nil {
		t.Fatal(err)
	}
	if tab.Against != "2026-12-08" || tab.AgainstTOC != 123 || tab.Builds["2024-02-08"] != bs || tab.AllCut != 3 {
		t.Fatalf("%+v", tab)
	}
	if got := tab.Files[SizeRow{Build: "2024-02-08", ID: es[2].ID}]; got != files[0] {
		t.Fatalf("%+v", got)
	}
	dir := t.TempDir()
	if err := SaveChunkSets(dir, "2025-12-05 prod_slim", bc); err != nil {
		t.Fatal(err)
	}
	back, err := LoadChunkSets(dir, "2025-12-05 prod_slim")
	if err != nil || len(back.TOC) != len(bc.TOC) || len(back.Cut) != len(bc.Cut) {
		t.Fatalf("chunk sets: %v", err)
	}
}

// The "All builds" path: the first run writes the newest build's file list,
// the next run takes it from there and reads no chunk of the newest build.
func TestLeanAgainstIDs(t *testing.T) {
	full, lean := t.TempDir(), t.TempDir()
	twoBuilds(t, full, true)
	twoBuilds(t, lean, false)
	ctx := context.Background()
	fe := &testFetcher{from: full, to: lean}
	run, err := Lean(ctx, lean, LeanOptions{Build: "2024-02-08", Cut: true, Deps: DepsFull, Fetch: fe})
	if err != nil {
		t.Fatal(err)
	}
	if run.Result.CutFiles != 2 || run.Result.AgainstIDs == nil || run.Result.AgainstChunks.NeededChunks == 0 {
		t.Fatalf("%+v", run.Result)
	}
	p := filepath.Join(t.TempDir(), "against.ids.gz")
	if err := WriteAgainstIDs(p, run.Result.Against, run.Result.AgainstIDs); err != nil {
		t.Fatal(err)
	}
	label, ids, err := ReadAgainstIDs(p)
	if err != nil || label != "2026-12-08" || len(ids) != 3 {
		t.Fatalf("%s %d %v", label, len(ids), err)
	}

	lean2 := t.TempDir()
	twoBuilds(t, lean2, false)
	fe2 := &testFetcher{from: full, to: lean2}
	run2, err := Lean(ctx, lean2, LeanOptions{Build: "2024-02-08", Cut: true, Deps: DepsFull, Fetch: fe2, AgainstIDs: ids, AgainstLabel: label})
	if err != nil {
		t.Fatal(err)
	}
	if run2.Result.CutFiles != 2 || run2.Result.Against != "2026-12-08" || run2.Result.AgainstChunks.NeededChunks != 0 {
		t.Fatalf("%+v", run2.Result)
	}
	if run2.Result.BuildChunks.FetchedBytes != run.Result.BuildChunks.FetchedBytes {
		t.Fatalf("second run fetched %d bytes of the build, first %d", run2.Result.BuildChunks.FetchedBytes, run.Result.BuildChunks.FetchedBytes)
	}
	if _, err := Lean(ctx, lean2, LeanOptions{Build: "2026-12-08", Cut: true, Fetch: fe2, AgainstIDs: ids, AgainstLabel: label}); err == nil {
		t.Fatal("the against build itself was accepted")
	}
}

// A build without cut content is a success with -empty-ok.
func TestLeanEmptyOK(t *testing.T) {
	full, lean := t.TempDir(), t.TempDir()
	twoBuilds(t, full, true)
	twoBuilds(t, lean, false)
	fe := &testFetcher{from: full, to: lean}
	opt := LeanOptions{Build: "2024-02-08", Cut: true, Deps: DepsFull, Fetch: fe, Wants: []Want{{Name: stingray.Sum("content/a"), Text: "a"}}}
	if _, err := Lean(context.Background(), lean, opt); err == nil {
		t.Fatal("a list with no cut file was accepted without -empty-ok")
	}
	opt.EmptyOK = true
	run, err := Lean(context.Background(), lean, opt)
	if err != nil {
		t.Fatal(err)
	}
	if run.Result.Files != 0 || run.Result.CutFiles != 2 {
		t.Fatalf("%+v", run.Result)
	}
	var b bytes.Buffer
	if err := run.WriteList(&b); err != nil {
		t.Fatal(err)
	}
}
