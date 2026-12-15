// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	pe "github.com/IveConqueredAllTheChippy/Norftech-HD2-Patch-Exporter/patchexport"
	"github.com/xypwn/filediver/buildarchive"
)

const leanUsage = `patch-exporter lean: work out which Steam chunks hold some files of one
build (its cut content and/or a list, plus what they reference), and get only
those chunks into a chunk store.

  patch-exporter lean -source STORE -build B [-cut [-against A]] [-files ..|-list FILE]
                      [-deps full] [-fetch none|stdio] [-list-out FILE] [-chunks-out FILE] [-json]
                      [-against-ids-out FILE | -against-ids FILE]

-cut takes every file of B that build A (default: the newest main-branch build)
does not have. With -files/-list as well, only the cut files they name.

-against-ids-out writes the -against build's file list; a later run with
-against-ids FILE takes it from there instead of reading that build's tables of
contents again (BuildArchiver's "All builds" reads them once for every build).

-fetch none (default) plans only: every chunk must already be in the store, so
run it on a full game version archive to see what a lean download would take.
-fetch stdio is for BuildArchiver, which starts this command: each time chunks
are missing it prints one JSON line {"need":[sha,...],"why":"..."} and waits for
a line {"ok":true} (or {"ok":false,"error":"..."}) on its input once
BuildArchiver has put them into the store. The last line is {"result":{...}}.
Messages for people go to the error output.
`

// stdioFetcher asks the parent process (BuildArchiver) for chunks.
type stdioFetcher struct {
	in  *bufio.Reader
	out io.Writer
}

func (f *stdioFetcher) Fetch(shas []string, why string) error {
	b, err := json.Marshal(map[string]any{"need": shas, "why": why})
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f.out, "%s\n", b); err != nil {
		return err
	}
	line, err := f.in.ReadString('\n')
	if err != nil {
		return fmt.Errorf("no answer from the downloader: %w", err)
	}
	var ans struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(line), &ans); err != nil {
		return fmt.Errorf("downloader answered %q: %w", strings.TrimSpace(line), err)
	}
	if !ans.OK {
		if ans.Error == "" {
			ans.Error = "download failed"
		}
		return errors.New(ans.Error)
	}
	return nil
}

// copyFetcher copies chunks from a full store into the lean one: a stand-in
// for BuildArchiver's download, for testing a lean run without Steam.
type copyFetcher struct {
	from, to string
	batches  int
	quiet    bool
}

func (f *copyFetcher) Fetch(shas []string, why string) error {
	f.batches++
	if !f.quiet {
		fmt.Fprintf(os.Stderr, "        fetch batch %d: %d chunks (%s)\n", f.batches, len(shas), why)
	}
	for _, sha := range shas {
		if err := pe.CopyChunk(f.from, f.to, sha); err != nil {
			return err
		}
	}
	return nil
}

func cmdLean(args []string) error {
	fs := flag.NewFlagSet("lean", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, leanUsage); fs.PrintDefaults() }
	source := fs.String("source", "", "chunk store (a full game version archive, or BuildArchiver's lean store)")
	build := fs.String("build", "", "the build to take files from (required)")
	cut := fs.Bool("cut", false, "take the build's cut content (files the -against build does not have)")
	against := fs.String("against", "", "build that defines cut content (default: newest main-branch build)")
	files := fs.String("files", "", "files to take, comma separated (see SELECTION)")
	list := fs.String("list", "", "file with one selection entry per line (- for stdin)")
	deps := fs.String("deps", "full", "follow references: none, direct or full")
	sameName := fs.Bool("same-name", true, "with a unit, also take other files that share its name (physics etc.)")
	fetch := fs.String("fetch", "none", "none (plan on a full store), stdio (BuildArchiver downloads) or copy:FULLSTORE (test: copy chunks from a full store)")
	listOut := fs.String("list-out", "", "write the picked files here as a list for 'export -deps none'")
	chunksOut := fs.String("chunks-out", "", "write the SHA-1 of every needed chunk here, one per line")
	jsonOut := fs.Bool("json", false, "print the result as JSON")
	quiet := fs.Bool("q", false, "no progress output")
	tables := fs.Bool("tables", true, "also fetch the build's tables Filediver uses for kits, mounts and masks (tens of MiB), for export -loose")
	againstIDsOut := fs.String("against-ids-out", "", "with -cut: write the -against build's file list here (for -against-ids)")
	againstIDsIn := fs.String("against-ids", "", "with -cut: take the -against build's files from this list (written by -against-ids-out)")
	emptyOK := fs.Bool("empty-ok", false, "a build with nothing to take (no cut content) is not an error")
	fs.Parse(args)
	if *source == "" || *build == "" {
		fs.Usage()
		return errors.New("-source and -build are required")
	}
	mode, err := pe.ParseDepMode(*deps)
	if err != nil {
		return err
	}
	var wants []pe.Want
	if *files != "" {
		w, err := pe.ParseInline(*files)
		if err != nil {
			return err
		}
		wants = append(wants, w...)
	}
	if *list != "" {
		if *list == "-" && *fetch == "stdio" {
			return errors.New("-list - can't be used with -fetch stdio (the input carries the downloader's answers)")
		}
		var r io.Reader = os.Stdin
		if *list != "-" {
			f, err := os.Open(*list)
			if err != nil {
				return err
			}
			defer f.Close()
			r = f
		}
		w, err := pe.ParseList(r)
		if err != nil {
			return err
		}
		wants = append(wants, w...)
	}
	if !*cut && len(wants) == 0 {
		return errors.New("nothing asked for: give -cut and/or -files/-list")
	}

	var fetcher pe.ChunkFetcher
	switch *fetch {
	case "none", "":
	case "stdio":
		fetcher = &stdioFetcher{in: bufio.NewReader(os.Stdin), out: os.Stdout}
		*jsonOut = true
	default:
		from, ok := strings.CutPrefix(*fetch, "copy:")
		if !ok {
			return fmt.Errorf("unknown -fetch %q (none, stdio or copy:FULLSTORE)", *fetch)
		}
		cf := &copyFetcher{from: from, to: *source, quiet: *quiet}
		defer func() {
			if !*quiet {
				fmt.Fprintf(os.Stderr, "%d fetch batches\n", cf.batches)
			}
		}()
		fetcher = cf
	}
	start := time.Now()
	sayFn := func(s string) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, "[%5.1fs] %s\n", time.Since(start).Seconds(), s)
		}
	}
	opt := pe.LeanOptions{
		Build: *build, Cut: *cut, Against: *against, Wants: wants,
		Deps: mode, SameName: *sameName, Fetch: fetcher, Say: sayFn, Tables: *tables,
		EmptyOK: *emptyOK,
	}
	if *againstIDsIn != "" {
		if !*cut {
			return errors.New("-against-ids needs -cut")
		}
		label, ids, err := pe.ReadAgainstIDs(*againstIDsIn)
		if err != nil {
			return err
		}
		if *against != "" {
			// resolve -against the way the store does (prefix, '_'/':' spellings)
			want := *against
			if st, err := buildarchive.Open(*source, 0); err == nil {
				if fb, err := st.Find(*against); err == nil {
					want = fb.Label()
				}
			}
			if !strings.EqualFold(strings.ReplaceAll(want, "_", " "), strings.ReplaceAll(label, "_", " ")) {
				return fmt.Errorf("%s lists the files of %s, not of -against %s", *againstIDsIn, label, *against)
			}
		}
		opt.AgainstIDs, opt.AgainstLabel = ids, label
	}
	run, err := pe.Lean(context.Background(), *source, opt)
	if err != nil {
		if errors.Is(err, pe.ErrChunkMissing) {
			return fmt.Errorf("%w\n(with -fetch none every chunk must be in the store: plan on a full game version archive)", err)
		}
		return err
	}
	if *againstIDsOut != "" && run.Result.AgainstIDs != nil {
		if err := pe.WriteAgainstIDs(*againstIDsOut, run.Result.Against, run.Result.AgainstIDs); err != nil {
			return err
		}
	}
	if *listOut != "" {
		if err := writeFileWith(*listOut, run.WriteList); err != nil {
			return err
		}
	}
	if *chunksOut != "" {
		err := writeFileWith(*chunksOut, func(w io.Writer) error {
			for _, s := range run.Result.NeededChunks {
				if _, err := fmt.Fprintln(w, s); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	r := run.Result
	if *jsonOut {
		b, err := json.Marshal(map[string]any{"result": r})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(os.Stdout, "%s\n", b)
		return err
	}
	mib := func(n int64) float64 { return float64(n) / (1 << 20) }
	fmt.Printf("Build %s: %d files, %.1f MiB in all.\n", r.Build, r.BuildFiles, mib(r.BuildBytes))
	if r.Against != "" {
		fmt.Printf("Cut content against %s: %d files.\n", r.Against, r.CutFiles)
	}
	fmt.Printf("Picked %d files (%d asked for, the rest referenced), %.1f MiB of game files.\n", r.Files, r.AskedFiles, mib(r.FileBytes))
	fmt.Printf("Chunks needed from %s: %d (%.1f MiB)", r.Build, r.BuildChunks.NeededChunks, mib(r.BuildChunks.NeededBytes))
	if r.Against != "" {
		fmt.Printf("; from %s (tables of contents only): %d (%.1f MiB)", r.Against, r.AgainstChunks.NeededChunks, mib(r.AgainstChunks.NeededBytes))
	}
	fmt.Println(".")
	all := r.BuildChunks.NeededBytes + r.AgainstChunks.NeededBytes
	if r.BuildBytes > 0 {
		fmt.Printf("A lean download takes %.1f MiB, %.2f%% of the whole build.\n", mib(all), 100*float64(all)/float64(r.BuildBytes))
	}
	if r.BuildChunks.FetchedChunks+r.AgainstChunks.FetchedChunks > 0 {
		fmt.Printf("Fetched now: %d chunks (%.1f MiB).\n", r.BuildChunks.FetchedChunks+r.AgainstChunks.FetchedChunks, mib(r.BuildChunks.FetchedBytes+r.AgainstChunks.FetchedBytes))
	}
	for _, m := range r.Missing {
		fmt.Printf("not in the build: %s\n", m)
	}
	if len(r.Notes) > 0 {
		fmt.Printf("%d references could not be followed (see -json for the list).\n", len(r.Notes))
	}
	return nil
}

func writeFileWith(path string, fn func(io.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	if err := fn(w); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
