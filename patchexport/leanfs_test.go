// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// makeStore writes a store with one build whose data/a file is split into
// chunks of chunkSize bytes; withChunks says whether the chunks are stored.
func makeStore(t *testing.T, dir string, content []byte, chunkSize int, withChunks bool) []string {
	t.Helper()
	var chunks [][]any
	var shas []string
	for off := 0; off < len(content); off += chunkSize {
		part := content[off:min(off+chunkSize, len(content))]
		sum := sha1.Sum(part)
		sha := hex.EncodeToString(sum[:])
		shas = append(shas, sha)
		chunks = append(chunks, []any{sha, off, len(part)})
		if withChunks {
			d := filepath.Join(dir, "chunks", sha[:2])
			os.MkdirAll(d, 0o755)
			var b bytes.Buffer
			zw := zlib.NewWriter(&b)
			zw.Write(part)
			zw.Close()
			os.WriteFile(filepath.Join(d, sha+".z"), b.Bytes(), 0o644)
		}
	}
	os.MkdirAll(filepath.Join(dir, "chunks"), 0o755)
	os.MkdirAll(filepath.Join(dir, "index"), 0o755)
	idx := map[string]any{"date": "2024-02-08", "branch": "None", "title": "t",
		"files": []any{map[string]any{"name": "data/a", "size": len(content), "sha": "", "chunks": chunks}}}
	f, _ := os.Create(filepath.Join(dir, "index", "2024-02-08_None.json.gz"))
	zw := gzip.NewWriter(f)
	json.NewEncoder(zw).Encode(idx)
	zw.Close()
	f.Close()
	return shas
}

type testFetcher struct {
	from, to string
	asked    [][]string
}

func (f *testFetcher) Fetch(shas []string, why string) error {
	f.asked = append(f.asked, shas)
	for _, s := range shas {
		if err := CopyChunk(f.from, f.to, s); err != nil {
			return err
		}
	}
	return nil
}

func TestLeanStoreFetchesOnlyWhatIsRead(t *testing.T) {
	content := make([]byte, 10000)
	for i := range content {
		content[i] = byte(i * 7)
	}
	full, lean := t.TempDir(), t.TempDir()
	makeStore(t, full, content, 1000, true)
	makeStore(t, lean, content, 1000, false)

	// No fetcher: a read of a missing chunk fails clearly.
	ls, err := OpenLeanStore(lean, "2024-02-08", nil)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := ls.FS().Open("a")
	if _, err := f.(io.ReaderAt).ReadAt(make([]byte, 10), 0); !errors.Is(err, ErrChunkMissing) {
		t.Fatalf("want ErrChunkMissing, got %v", err)
	}

	fe := &testFetcher{from: full, to: lean}
	ls, err = OpenLeanStore(lean, "2024-02-08", fe)
	if err != nil {
		t.Fatal(err)
	}
	f, _ = ls.FS().Open("a")
	buf := make([]byte, 1500)
	if _, err := f.(io.ReaderAt).ReadAt(buf, 2500); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, content[2500:4000]) {
		t.Fatal("wrong bytes")
	}
	if len(fe.asked) != 1 || len(fe.asked[0]) != 2 {
		t.Fatalf("want one batch of 2 chunks, got %v", fe.asked)
	}
	st := ls.Stats()
	if st.NeededChunks != 2 || st.FetchedChunks != 2 || st.FetchedBytes != 2000 {
		t.Fatalf("stats %+v", st)
	}
	// Read again: nothing more is fetched.
	f.(io.ReaderAt).ReadAt(buf, 2500)
	if len(fe.asked) != 1 {
		t.Fatal("fetched again")
	}
	// Sequential read of the whole file.
	all, err := io.ReadAll(f.(io.Reader))
	if err != nil || !bytes.Equal(all, content) {
		t.Fatalf("whole read: %v", err)
	}
}

func TestLeanStoreRejectsBadChunkNames(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "chunks"), 0o755)
	os.MkdirAll(filepath.Join(dir, "index"), 0o755)
	idx := map[string]any{"date": "2024-02-08", "branch": "None",
		"files": []any{map[string]any{"name": "data/a", "size": 3, "chunks": []any{[]any{"../../../../etc/passwd/aaaaaaaaaaaaaaaaaa", 0, 3}}}}}
	f, _ := os.Create(filepath.Join(dir, "index", "2024-02-08_None.json.gz"))
	zw := gzip.NewWriter(f)
	json.NewEncoder(zw).Encode(idx)
	zw.Close()
	f.Close()
	if _, err := OpenLeanStore(dir, "2024-02-08", nil); err == nil {
		t.Fatal("a chunk name that is not 40 hex digits was accepted")
	}
	if err := CopyChunk(dir, dir, "../x"); err == nil {
		t.Fatal("CopyChunk took a bad name")
	}
}

func TestLeanStoreLabelKeepsBranchNames(t *testing.T) {
	dir := t.TempDir()
	makeStore(t, dir, []byte("abc"), 2, false)
	os.Rename(filepath.Join(dir, "index", "2024-02-08_None.json.gz"), filepath.Join(dir, "index", "2025-12-02_prod_slim.json.gz"))
	ls, err := OpenLeanStore(dir, "2025-12-02 prod_slim", nil)
	if err != nil {
		t.Fatal(err)
	}
	if ls.Label != "2025-12-02 prod_slim" {
		t.Fatalf("label %q", ls.Label)
	}
}
