// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	pe "github.com/IveConqueredAllTheChippy/Norftech-HD2-Patch-Exporter/patchexport"
	"github.com/xypwn/filediver/buildarchive"
	"github.com/xypwn/filediver/stingray"
)

const sizesUsage = `patch-exporter sizes: measure what lean downloads take, on a full game
version archive, and write the size table BuildArchiver and Filediver ship.

  patch-exporter sizes -source FULLSTORE -out lean-sizes.tsv [-cut-list cut-content.tsv]
                       [-against B] [-builds a,b,..] [-resume]

For every build: the chunks of its tables of contents (every lean download of
the build reads them), of its viewing tables, and of its cut content (files
the -against build, default the newest main-branch build, does not have) with
everything it uses. With -cut-list (Filediver's cut-content.tsv) also each
listed file in its first and last build, with and without what it uses.
The last line counts every chunk once over all builds ("All builds").

The table holds sizes, build labels and the list's file hashes only. Each
build's chunk ids are kept next to the table (-chunk-sets, default
OUT.chunks/) so -resume can go on after a stop and still count "all builds";
they are not part of the table.
`

func cmdSizes(args []string) error {
	fs := flag.NewFlagSet("sizes", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, sizesUsage); fs.PrintDefaults() }
	source := fs.String("source", "", "a full game version archive (required)")
	out := fs.String("out", "", "the size table to write (required; .gz is gzipped)")
	cutList := fs.String("cut-list", "", "Filediver's cut-content.tsv: also measure each listed file")
	against := fs.String("against", "", "build that defines cut content (default: newest main-branch build)")
	builds := fs.String("builds", "", "only these builds (comma separated; default all)")
	chunkSets := fs.String("chunk-sets", "", "folder for each build's chunk ids (default OUT.chunks)")
	resume := fs.Bool("resume", false, "keep the builds OUT already has and measure the rest")
	sameName := fs.Bool("same-name", true, "with a unit, also take other files that share its name (as lean does)")
	fs.Parse(args)
	if *source == "" || *out == "" {
		fs.Usage()
		return errors.New("-source and -out are required")
	}
	if *chunkSets == "" {
		*chunkSets = *out + ".chunks"
	}
	store, err := buildarchive.Open(*source, 0)
	if err != nil {
		return err
	}
	ctx := context.Background()
	start := time.Now()
	sayf := func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, "[%6.0fs] %s\n", time.Since(start).Seconds(), fmt.Sprintf(f, a...))
	}

	var rows []pe.SizeRow
	if *cutList != "" {
		if rows, err = readCutList(*cutList); err != nil {
			return err
		}
		sayf("%d file/build pairs from %s", len(rows), filepath.Base(*cutList))
	}

	// Lines already measured (-resume) are kept as they are.
	plain := strings.TrimSuffix(*out, ".gz") + ".part"
	done := map[string]bool{}
	var kept []string
	var partAgainst string // the against build the kept lines were measured with
	if *resume {
		if f, err := os.Open(plain); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1<<16), 1<<20)
			for sc.Scan() {
				l := sc.Text()
				p := strings.Split(l, "\t")
				if p[0] == "against" && len(p) > 1 {
					partAgainst = p[1]
				}
				if p[0] == "build" && len(p) > 1 {
					// a build counts as done once its chunk sets are saved
					if _, err := os.Stat(filepath.Join(*chunkSets, strings.NewReplacer(" ", "_", ":", "-").Replace(p[1])+".chunks.gz")); err == nil {
						done[p[1]] = true
					}
				}
				kept = append(kept, l)
			}
			f.Close()
			// drop the lines of builds that were not finished
			var k2 []string
			for _, l := range kept {
				p := strings.Split(l, "\t")
				if (p[0] == "build" || p[0] == "file") && len(p) > 1 && !done[p[1]] {
					continue
				}
				if p[0] == "against" || p[0] == "all" || strings.HasPrefix(l, "#") {
					continue
				}
				k2 = append(k2, l)
			}
			kept = k2
			sayf("resuming: %d builds already measured", len(done))
		}
	}

	ab, err := store.Find(*against)
	if err != nil {
		return err
	}
	if len(done) > 0 && partAgainst != ab.Label() {
		// cut sizes of the kept lines were measured against another build: start over
		sayf("resume: the kept lines were measured against %q, not %s; measuring every build again", partAgainst, ab.Label())
		done, kept = map[string]bool{}, nil
	}
	// The against build's files and ToC chunks are kept next to the chunk
	// sets, so -resume does not read its tables of contents again.
	idsPath := filepath.Join(*chunkSets, "against.ids.gz")
	var againstLabel string
	var againstIDs map[stingray.FileID]bool
	var againstTOC pe.ChunkSet
	if *resume {
		if l, ids, err := pe.ReadAgainstIDs(idsPath); err == nil && l == ab.Label() {
			if bc, err := pe.LoadChunkSets(*chunkSets, "against"); err == nil && len(bc.TOC) > 0 {
				againstLabel, againstIDs, againstTOC = l, ids, bc.TOC
			}
		}
	}
	if againstIDs == nil {
		againstLabel, againstIDs, againstTOC, err = pe.AgainstIDs(ctx, *source, ab.Label())
		if err != nil {
			return fmt.Errorf("opening %s: %w", ab.Label(), err)
		}
		if err := pe.SaveChunkSets(*chunkSets, "against", pe.BuildChunks{TOC: againstTOC}); err != nil {
			return err
		}
		if err := pe.WriteAgainstIDs(idsPath, againstLabel, againstIDs); err != nil {
			return err
		}
	}
	sayf("cut content is measured against %s (%d files, tables of contents %.1f MiB)", againstLabel, len(againstIDs), mib(againstTOC.Bytes(nil)))

	var want map[string]bool
	if *builds != "" {
		want = map[string]bool{}
		for _, b := range strings.Split(*builds, ",") {
			fb, err := store.Find(strings.TrimSpace(b))
			if err != nil {
				return err
			}
			want[fb.Label()] = true
		}
	}

	pf, err := os.Create(plain + ".tmp")
	if err != nil {
		return err
	}
	pw := bufio.NewWriter(pf)
	writeHeader := func(w io.Writer) {
		fmt.Fprintf(w, "# Norftech HD2 lean download sizes (patch-exporter %s sizes, %s). Sizes only: no game data.\n", version, time.Now().UTC().Format("2006-01-02"))
		fmt.Fprintf(w, "# against <label> <toc bytes> | build <label> <toc> <tables> <cut files> <cut bytes> <build bytes> | file <label> <name> <type> <full bytes> <own bytes> | all <builds> <toc> <tables> <cut>\n")
		fmt.Fprintf(w, "against\t%s\t%d\n", againstLabel, againstTOC.Bytes(nil))
	}
	writeHeader(pw)
	for _, l := range kept {
		fmt.Fprintln(pw, l)
	}
	pw.Flush()
	pf.Close()
	if err := os.Rename(plain+".tmp", plain); err != nil {
		return err
	}
	appendLines := func(fn func(io.Writer) error) error {
		f, err := os.OpenFile(plain, os.O_APPEND|os.O_WRONLY, 0666)
		if err != nil {
			return err
		}
		bw := bufio.NewWriter(f)
		if err := fn(bw); err != nil {
			f.Close()
			return err
		}
		if err := bw.Flush(); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}

	byBuild := map[string][]pe.SizeRow{}
	for _, r := range rows {
		byBuild[r.Build] = append(byBuild[r.Build], r)
	}
	var measured []string
	for i, b := range store.Builds {
		label := b.Label()
		if want != nil && !want[label] {
			continue
		}
		if done[label] {
			measured = append(measured, label)
			continue
		}
		opt := pe.SizesOptions{Rows: byBuild[label], SameName: *sameName}
		if label != againstLabel {
			opt.Against = againstIDs
		}
		sayf("build %d of %d: %s (%d listed files)", i+1, len(store.Builds), label, len(opt.Rows))
		bs, files, bc, err := pe.MeasureBuild(ctx, *source, label, opt)
		if err != nil {
			sayf("  %s skipped: %v", label, err)
			continue
		}
		// Lines first, then the chunk sets: a build counts as done (-resume)
		// only once both are written.
		if err := appendLines(func(w io.Writer) error { return pe.WriteBuildLines(w, bs, files) }); err != nil {
			return err
		}
		if err := pe.SaveChunkSets(*chunkSets, label, bc); err != nil {
			return err
		}
		measured = append(measured, label) // only builds measured now or kept count in "all"
		sayf("  tables of contents %.1f MiB, viewing tables %.1f MiB, %d cut files %.1f MiB, %d listed files measured",
			mib(bs.TOCBytes), mib(bs.TablesBytes), bs.CutFiles, mib(bs.CutBytes), len(files))
	}

	// "All builds": every chunk once.
	toc, tables, cut := pe.ChunkSet{}, pe.ChunkSet{}, pe.ChunkSet{}
	for sha, n := range againstTOC {
		toc[sha] = n
	}
	n := 0
	for _, label := range measured {
		bc, err := pe.LoadChunkSets(*chunkSets, label)
		if err != nil {
			continue
		}
		n++
		for sha, l := range bc.TOC {
			toc[sha] = l
		}
		for sha, l := range bc.Tables {
			tables[sha] = l
		}
		for sha, l := range bc.Cut {
			cut[sha] = l
		}
	}
	allTOC, allTables, allCut := toc.Bytes(nil), tables.Bytes(toc), cut.Bytes(toc)
	sayf("all %d builds: tables of contents %.1f MiB, viewing tables %.1f MiB, cut content %.1f MiB (each chunk once)", n, mib(allTOC), mib(allTables), mib(allCut))

	// The finished table: the .part lines plus "all", gzipped if asked.
	src, err := os.ReadFile(plain)
	if err != nil {
		return err
	}
	return writeOut(*out, func(w io.Writer) error {
		if _, err := w.Write(src); err != nil {
			return err
		}
		_, err := fmt.Fprintf(w, "all\t%d\t%d\t%d\t%d\n", n, allTOC, allTables, allCut)
		return err
	})
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }

func writeOut(path string, fn func(io.Writer) error) error {
	return writeFileWith(path, func(w io.Writer) error {
		if !strings.HasSuffix(path, ".gz") {
			return fn(w)
		}
		zw, _ := gzip.NewWriterLevel(w, gzip.BestCompression)
		if err := fn(zw); err != nil {
			return err
		}
		return zw.Close()
	})
}

// readCutList reads Filediver's cut-content.tsv: each file in its first and last build.
func readCutList(path string) ([]pe.SizeRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	col := map[string]int{}
	var rows []pe.SizeRow
	for line := 1; sc.Scan(); line++ {
		fields := strings.Split(strings.TrimRight(sc.Text(), "\r"), "\t")
		if line == 1 {
			for i, h := range fields {
				col[strings.TrimSpace(h)] = i
			}
			for _, need := range []string{"hash", "type", "first build"} {
				if _, ok := col[need]; !ok {
					return nil, fmt.Errorf("%s: no %q column in the first line", path, need)
				}
			}
			continue
		}
		get := func(name string) string {
			if i, ok := col[name]; ok && i < len(fields) {
				return strings.TrimSpace(fields[i])
			}
			return ""
		}
		if get("hash") == "" {
			continue
		}
		name, err := stingray.ParseHash(get("hash"))
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, line, err)
		}
		tn := get("type")
		typ := stingray.Sum(tn)
		if len(tn) == 16 {
			if h, err := stingray.ParseHash(tn); err == nil {
				typ = h
			}
		}
		id := stingray.FileID{Name: name, Type: typ}
		first, last := get("first build"), get("last build")
		if first != "" {
			rows = append(rows, pe.SizeRow{Build: first, ID: id})
		}
		if last != "" && last != first {
			rows = append(rows, pe.SizeRow{Build: last, ID: id})
		}
	}
	return rows, sc.Err()
}
