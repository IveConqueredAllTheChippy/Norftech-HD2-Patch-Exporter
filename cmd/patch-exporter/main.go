// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

// Command patch-exporter writes game files from archived Helldivers 2 builds
// into a small archive in the game's own format (a .patch_N archive), for
// modding and for viewing in Filediver. It runs on its own or as a Filediver
// add-on. It only reads files and writes files: it never starts or touches
// the game, and it refuses to write into a game install.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	pe "github.com/IveConqueredAllTheChippy/Norftech-HD2-Patch-Exporter/patchexport"
	"github.com/xypwn/filediver/stingray"
)

var version = "dev"

const usage = `Norftech HD2 Patch Exporter %s

Takes game files out of archived Helldivers 2 builds (a BuildArchiver game
version archive) or a copy of a game data folder, and writes them into a
small archive in the game's own format: <archive>.patch_N plus .stream and
.gpu_resources. It only makes files. Copying a patch into a game is up to you;
the tool refuses to write into a game install.

Commands:
  builds   -source STORE                         list archived builds
  find     -source S [-build B] -match WORDS      list files whose names contain words
  deps     -source S [-build B] SELECTION         show what an export would take
  export   -source S [-build B] SELECTION -out DIR [-patch N | -loose]
  lean     -source S -build B [-cut] [SELECTION]  which Steam chunks hold those files (+ deps);
                                                  BuildArchiver's "lean" download runs this
  sizes    -source FULLSTORE -out FILE            measure lean download sizes (the shipped size table)
  inspect  FILE                                   read an archive back and check its layout
  verify   FILE -source S [-build B]              compare every entry with the build(s)
  version

SELECTION is -files a,b,c and/or -list FILE. One entry per item:
  unit:0x1234567890abcdef   type + hash      unit:content/units/x   type + name
  0x1234567890abcdef        every type with that name
-build takes one build or several (comma separated, in order): each file comes
from the first listed build that has it, and its dependencies from the same
build. "newest" is the newest main-branch build.

Run "patch-exporter COMMAND -h" for the flags of one command.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	// Allow "inspect FILE -flag": Go's flag package stops at the first
	// non-flag argument, so move a leading file name to the end.
	if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
		args = append(args[1:], args[0])
	}
	var err error
	switch cmd {
	case "builds":
		err = cmdBuilds(args)
	case "find":
		err = cmdFind(args)
	case "deps":
		err = cmdExport(args, false)
	case "export":
		err = cmdExport(args, true)
	case "lean":
		err = cmdLean(args)
	case "sizes":
		err = cmdSizes(args)
	case "inspect":
		err = cmdInspect(args)
	case "verify":
		err = cmdVerify(args)
	case "version", "-version", "--version":
		fmt.Println("patch-exporter", version)
	case "-h", "-help", "--help", "help":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		fmt.Fprintf(os.Stderr, usage, version)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type common struct {
	opened map[string]*pe.Source // by -build text, so a build is opened once
	fs     *flag.FlagSet
	source *string
	build  *string
	quiet  *bool
}

func newCommon(name string) *common {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	return &common{
		fs:     fs,
		source: fs.String("source", "", "game version archive (BuildArchiver store) or a game data folder copy"),
		build:  fs.String("build", "", "build(s) in the archive, comma separated, first has priority (default newest)"),
		quiet:  fs.Bool("q", false, "no progress output"),
	}
}

func (c *common) open(st *pe.StatusWriter) ([]*pe.Source, error) {
	return c.openBuilds(st, strings.Split(*c.build, ","))
}

func (c *common) openBuilds(st *pe.StatusWriter, builds []string) ([]*pe.Source, error) {
	if *c.source == "" {
		return nil, errors.New("-source is required")
	}
	var out []*pe.Source
	if c.opened == nil {
		c.opened = map[string]*pe.Source{}
	}
	for i, b := range builds {
		b = strings.TrimSpace(b)
		if s, ok := c.opened[b]; ok {
			out = append(out, s)
			continue
		}
		lastPct := -1
		label := b
		if label == "" {
			label = "newest"
		}
		if !*c.quiet {
			fmt.Fprintf(os.Stderr, "opening %s ...", label)
		}
		start := time.Now()
		s, err := pe.Open(context.Background(), *c.source, b, func(curr, total int) {
			if total == 0 {
				return
			}
			pct := curr * 100 / total
			st.Set("opening", fmt.Sprintf("opening build %s (%d of %d)", label, i+1, len(builds)), curr, total)
			if !*c.quiet && pct/10 != lastPct/10 {
				fmt.Fprintf(os.Stderr, " %d%%", pct)
			}
			lastPct = pct
		})
		if err != nil {
			if !*c.quiet {
				fmt.Fprintln(os.Stderr)
			}
			return nil, err
		}
		if !*c.quiet {
			fmt.Fprintf(os.Stderr, " done: %s %s, %d files (%.0f s)\n", s.Label, s.Title, len(s.Dir.Files), time.Since(start).Seconds())
		}
		c.opened[b] = s
		out = append(out, s)
	}
	return out, nil
}

func cmdBuilds(args []string) error {
	fs := flag.NewFlagSet("builds", flag.ExitOnError)
	source := fs.String("source", "", "game version archive (BuildArchiver store)")
	fs.Parse(args)
	if !pe.IsStore(*source) {
		return fmt.Errorf("%q is not a game version archive", *source)
	}
	bs, err := pe.Builds(*source)
	if err != nil {
		return err
	}
	for _, b := range bs {
		fmt.Printf("%s\t%s\t%s\n", b.Label(), b.Branch, b.Title())
	}
	return nil
}

func cmdFind(args []string) error {
	c := newCommon("find")
	match := c.fs.String("match", "", "words the name must contain (comma separated: any of them)")
	typ := c.fs.String("type", "", "only these types (comma separated)")
	c.fs.Parse(args)
	if *match == "" {
		return errors.New("-match is required")
	}
	srcs, err := c.open(nil)
	if err != nil {
		return err
	}
	types := map[stingray.Hash]bool{}
	for _, t := range strings.Split(*typ, ",") {
		if t = strings.TrimSpace(t); t != "" {
			types[pe.ParseHashOrName(t)] = true
		}
	}
	words := strings.Split(strings.ToLower(*match), ",")
	var lines []string
	for _, s := range srcs {
		for id := range s.Dir.Files {
			if len(types) > 0 && !types[id.Type] {
				continue
			}
			n := pe.Name(id.Name)
			if n == "" {
				continue
			}
			ln := strings.ToLower(n)
			for _, w := range words {
				if w != "" && strings.Contains(ln, w) {
					sz, _ := s.Sizes(id)
					lines = append(lines, fmt.Sprintf("%s:%016x\t%s\t%s\t%d/%d/%d", pe.NameOr(id.Type), id.Name.Value, n, s.Label, sz[0], sz[1], sz[2]))
					break
				}
			}
		}
	}
	slices.Sort(lines)
	for _, l := range lines {
		fmt.Println(l)
	}
	fmt.Fprintf(os.Stderr, "%d files\n", len(lines))
	return nil
}

type exportResult struct {
	Archive string     `json:"archive"`
	Outputs []string   `json:"outputs"`
	Files   []fileLine `json:"files"`
	Missing []string   `json:"missing,omitempty"`
	Notes   []string   `json:"notes,omitempty"`
	Skipped []string   `json:"skipped,omitempty"`
}

type fileLine struct {
	Type   string    `json:"type"`
	Name   string    `json:"name"`
	ID     string    `json:"id"`
	Build  string    `json:"build"`
	Asked  bool      `json:"asked"`
	Reason string    `json:"reason"`
	Sizes  [3]uint32 `json:"sizes"`
}

func cmdExport(args []string, write bool) error {
	name := "deps"
	if write {
		name = "export"
	}
	c := newCommon(name)
	files := c.fs.String("files", "", "files to take, comma separated (see SELECTION)")
	list := c.fs.String("list", "", "file with one selection entry per line (- for stdin)")
	deps := c.fs.String("deps", "full", "follow references: none, direct or full")
	sameName := c.fs.Bool("same-name", true, "with a unit, also take other files that share its name (physics etc.)")
	lean := c.fs.String("lean", "", "the build the patch is for (same -source): leave out dependencies it already has, so the patch only adds files")
	leanSame := c.fs.Bool("lean-same-only", false, "with -lean, leave out only dependencies that are byte for byte the same (changed ones replace the game's copies)")
	jsonOut := c.fs.Bool("json", false, "print the result as JSON")
	var out, baseS, status, header *string
	var patch *int
	var loose, force *bool
	var tables *string
	var maxSize *int64
	if write {
		out = c.fs.String("out", "", "output folder (never a game install)")
		baseS = c.fs.String("archive", "9ba626afa44a3aa3", "archive the patch is named after (hash or name)")
		patch = c.fs.Int("patch", 0, "patch number N in <archive>.patch_N")
		loose = c.fs.Bool("loose", false, "write a folder that opens in Filediver as a game folder: OUT\\data\\9ba626afa44a3aa3 (plain archive, no .patch_N) plus OUT\\data\\game")
		tables = c.fs.String("tables", "auto", "with -loose: copy the tables Filediver needs for kits, mounts and visibility masks (type library, entities, armour sets) into OUT\\data\\game: auto (the build of the first file asked for), none, or a build")
		force = c.fs.Bool("force", false, "replace existing output files")
		status = c.fs.String("status", "", "write progress as JSON to this file (for the Filediver add-on window)")
		header = c.fs.String("header", "base", "header's unknown fields: base (copied from the named archive in the build) or zero")
		maxSize = c.fs.Int64("maxsize", 0, "skip files larger than this many bytes (0: no limit)")
	}
	c.fs.Parse(args)
	var st *pe.StatusWriter
	if write && *status != "" {
		st = &pe.StatusWriter{Path: *status}
	}
	fail := func(err error) error {
		if st != nil {
			st.S.Stage, st.S.Error, st.S.Finished = "failed", err.Error(), true
			st.Flush()
		}
		return err
	}
	var wants []pe.Want
	if *files != "" {
		w, err := pe.ParseInline(*files)
		if err != nil {
			return fail(err)
		}
		wants = append(wants, w...)
	}
	if *list != "" {
		var r io.Reader = os.Stdin
		if *list != "-" {
			f, err := os.Open(*list)
			if err != nil {
				return fail(err)
			}
			defer f.Close()
			r = f
		}
		w, err := pe.ParseList(r)
		if err != nil {
			return fail(err)
		}
		wants = append(wants, w...)
	}
	if len(wants) == 0 {
		return fail(errors.New("nothing selected: give -files and/or -list"))
	}
	mode, err := pe.ParseDepMode(*deps)
	if err != nil {
		return fail(err)
	}
	if write {
		if *out == "" {
			return fail(errors.New("-out is required"))
		}
		if err := pe.CheckOutputDir(*out); err != nil {
			return fail(err)
		}
	}
	allNamed := true
	for _, w := range wants {
		allNamed = allNamed && w.Build != ""
	}
	var srcs []*pe.Source
	if *c.build != "" || !allNamed {
		var err error
		if srcs, err = c.open(st); err != nil {
			return fail(err)
		}
	}
	opt := pe.ResolveOptions{Deps: mode, SameName: *sameName, ByBuild: map[string]*pe.Source{}}
	var extra []string
	for _, w := range wants {
		if w.Build != "" && !slices.Contains(extra, w.Build) {
			extra = append(extra, w.Build)
		}
	}
	if len(extra) > 0 {
		es, err := c.openBuilds(st, extra)
		if err != nil {
			return fail(err)
		}
		for i, b := range extra {
			opt.ByBuild[b] = es[i]
		}
	}
	all := slices.Clone(srcs)
	for _, b := range extra {
		all = append(all, opt.ByBuild[b])
	}
	if *lean != "" {
		ls, err := c.openBuilds(st, []string{*lean})
		if err != nil {
			return fail(fmt.Errorf("-lean: %w", err))
		}
		opt.Lean = ls[0]
		opt.LeanSameOnly = *leanSame
	}
	st.Set("resolving", "following references", 0, 0)
	plan, err := pe.Resolve(srcs, wants, opt)
	if err != nil {
		return fail(err)
	}
	res := exportResult{Notes: plan.Notes}
	if opt.Lean != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("%d dependencies left out because build %s already has them (-lean)", len(plan.LeftOut), opt.Lean.Label))
	}
	for _, m := range plan.Missing {
		res.Missing = append(res.Missing, m.Text)
	}
	for _, p := range plan.Files {
		sz, _ := p.Src.Sizes(p.ID)
		res.Files = append(res.Files, fileLine{Type: pe.NameOr(p.ID.Type), Name: pe.Name(p.ID.Name), ID: fmt.Sprintf("%016x", p.ID.Name.Value), Build: p.Src.Label, Asked: p.Asked, Reason: p.Reason, Sizes: sz})
	}
	if !write {
		return report(res, *jsonOut)
	}
	if len(plan.Files) == 0 {
		return fail(errors.New("none of the selected files is in the build(s)"))
	}
	base := pe.ParseHashOrName(*baseS)
	var hdr *stingray.HeaderData
	if *header == "base" {
		for _, s := range all {
			if ar, err := s.TOC(base); err == nil {
				h := ar.Header
				hdr = &h
				break
			}
		}
	} else if *header != "zero" {
		return fail(fmt.Errorf("-header must be base or zero"))
	}
	var entries []pe.Entry
	var total int64
	for i, p := range plan.Files {
		st.Set("reading", pe.NameOr(p.ID.Name), i, len(plan.Files))
		parts, err := p.Src.ReadAll(p.ID)
		if err != nil {
			return fail(err)
		}
		n := int64(len(parts[0]) + len(parts[1]) + len(parts[2]))
		if *maxSize > 0 && n > *maxSize {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s %s (%d MiB)", pe.NameOr(p.ID.Type), pe.NameOr(p.ID.Name), n>>20))
			continue
		}
		ma, ga := p.Src.Alignment(p.ID)
		entries = append(entries, pe.Entry{ID: p.ID, Parts: parts, MainAlign: ma, GPUAlign: ga})
		total += n
	}
	pn := *patch
	archDir := *out
	if *loose {
		pn = -1
		// Filediver opens a game folder: <folder>\data holds the archives, and
		// <folder>\data\game the tables. A folder of plain archives only opens as
		// "fat" when the boot archive is among them.
		if base != pe.BootArchive {
			return fail(fmt.Errorf("-loose needs -archive 9ba626afa44a3aa3 (Filediver only opens such a folder when that archive is in it)"))
		}
		archDir = filepath.Join(*out, "data")
		if err := pe.CheckOutputDir(archDir); err != nil {
			return fail(err)
		}
		gameDir := filepath.Join(archDir, "game")
		if err := os.MkdirAll(gameDir, 0o755); err != nil {
			return fail(err)
		}
		if *tables != "none" {
			var ts *pe.Source
			if *tables == "auto" {
				ts = plan.Files[0].Src
			} else if o, err := c.openBuilds(st, []string{*tables}); err == nil {
				ts = o[0]
			} else {
				return fail(fmt.Errorf("-tables: %w", err))
			}
			st.Set("writing", "copying game tables of build "+ts.Label, 0, 1)
			n, size, err := ts.CopyTables(gameDir)
			if err != nil {
				res.Notes = append(res.Notes, fmt.Sprintf("could not copy the game tables of build %s: %v", ts.Label, err))
			} else {
				res.Notes = append(res.Notes, fmt.Sprintf("copied %d game table files (%.1f MiB) of build %s into data\\game, for viewing only", n, float64(size)/(1<<20), ts.Label))
			}
		}
	} else if *tables != "auto" && *tables != "none" {
		return fail(errors.New("-tables only goes with -loose: game tables never go into a patch"))
	}
	st.Set("writing", "writing the archive", 0, 1)
	lay, err := pe.WriteArchive(archDir, base, pn, entries, hdr, *force)
	if err != nil {
		return fail(err)
	}
	res.Archive = filepath.Base(lay.Paths[0])
	for _, p := range lay.Paths {
		res.Outputs = append(res.Outputs, p)
	}
	contents := filepath.Join(*out, "CONTENTS-"+res.Archive+".txt")
	if err := writeContents(contents, res, all, mode); err != nil {
		return fail(err)
	}
	res.Outputs = append(res.Outputs, contents)
	if st != nil {
		st.S.Files, st.S.Bytes, st.S.Outputs = len(entries), total, res.Outputs
		st.S.Stage, st.S.Message, st.S.Done, st.S.Total, st.S.Finished = "done", fmt.Sprintf("%d files, %.1f MiB", len(entries), float64(total)/(1<<20)), 1, 1, true
		st.Flush()
	}
	if err := report(res, *jsonOut); err != nil {
		return err
	}
	if !*jsonOut {
		fmt.Printf("wrote %s (%d files, %.1f MiB) to %s\n", res.Archive, len(entries), float64(total)/(1<<20), archDir)
		if *loose {
			fmt.Printf("open %s as the game folder in Filediver\n", *out)
		}
	}
	return nil
}

func report(res exportResult, asJSON bool) error {
	if asJSON {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		return e.Encode(res)
	}
	var sum [3]uint64
	for _, f := range res.Files {
		mark := " "
		if f.Asked {
			mark = "*"
		}
		name := f.Name
		if name == "" {
			name = f.ID
		}
		fmt.Printf("%s %-16s %-60s %s  %d/%d/%d  %s\n", mark, f.Type, name, f.Build, f.Sizes[0], f.Sizes[1], f.Sizes[2], f.Reason)
		for i := range 3 {
			sum[i] += uint64(f.Sizes[i])
		}
	}
	fmt.Printf("%d files (* = asked for), %.1f MiB (main %d, stream %d, gpu %d)\n", len(res.Files), float64(sum[0]+sum[1]+sum[2])/(1<<20), sum[0], sum[1], sum[2])
	for _, m := range res.Missing {
		fmt.Println("not found in any build:", m)
	}
	for _, n := range res.Notes {
		fmt.Println("note:", n)
	}
	for _, s := range res.Skipped {
		fmt.Println("skipped (too large):", s)
	}
	return nil
}

func writeContents(path string, res exportResult, srcs []*pe.Source, mode pe.DepMode) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, written by Norftech HD2 Patch Exporter %s\n", res.Archive, version)
	var labels []string
	for _, s := range srcs {
		labels = append(labels, strings.TrimSpace(s.Label+" "+s.Title))
	}
	fmt.Fprintf(&b, "Builds (first has priority): %s\nDependencies: %s\n\n", strings.Join(labels, ", "), mode)
	b.WriteString("This patch was made from game files, for your own copy of the game only.\n")
	b.WriteString("To try it, copy the three archive files (no .txt) into your game's data folder yourself.\n")
	b.WriteString("Use a free patch number; a higher number wins when two patches change the same file.\n\n")
	b.WriteString("asked\ttype\tname hash\tname\tbuild\tmain/stream/gpu bytes\twhy\n")
	for _, f := range res.Files {
		a := ""
		if f.Asked {
			a = "*"
		}
		fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s\t%d/%d/%d\t%s\n", a, f.Type, f.ID, f.Name, f.Build, f.Sizes[0], f.Sizes[1], f.Sizes[2], f.Reason)
	}
	for _, m := range res.Missing {
		fmt.Fprintf(&b, "not found: %s\n", m)
	}
	for _, n := range res.Notes {
		fmt.Fprintf(&b, "note: %s\n", n)
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(&b, "skipped (too large): %s\n", s)
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func cmdInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	list := fs.Bool("files", true, "list the entries")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("give one archive main file (e.g. 9ba626afa44a3aa3.patch_0)")
	}
	o, err := pe.OpenArchiveFiles(fs.Arg(0))
	if err != nil {
		return err
	}
	ar := o.Archive
	fmt.Printf("%s: %d types, %d files; main %d, stream %d, gpu %d bytes\n", fs.Arg(0), len(ar.Types), len(ar.Files), len(o.Data[0]), len(o.Data[1]), len(o.Data[2]))
	for _, t := range ar.Types {
		fmt.Printf("  type %-20s %5d files  align %d/%d\n", pe.NameOr(t.Name), t.Count, t.MainAlignment, t.GPUAlignment)
	}
	if *list {
		for _, f := range ar.Files {
			fmt.Printf("  %-16s %016x %-60s %d/%d/%d\n", pe.NameOr(f.ID.Type), f.ID.Name.Value, pe.Name(f.ID.Name), f.Sizes[0], f.Sizes[1], f.Sizes[2])
		}
	}
	probs := o.Check()
	for _, p := range probs {
		fmt.Println("problem:", p)
	}
	if len(probs) == 0 {
		fmt.Println("layout OK (matches the game's own archives)")
		return nil
	}
	return fmt.Errorf("%d layout problems", len(probs))
}

func cmdVerify(args []string) error {
	c := newCommon("verify")
	c.fs.Parse(args)
	if c.fs.NArg() != 1 {
		return errors.New("give one archive main file, then -source/-build")
	}
	o, err := pe.OpenArchiveFiles(c.fs.Arg(0))
	if err != nil {
		return err
	}
	probs := o.Check()
	srcs, err := c.open(nil)
	if err != nil {
		return err
	}
	same, diff, missing := 0, 0, 0
	for i, f := range o.Archive.Files {
		var src *pe.Source
		for _, s := range srcs {
			if s.Has(f.ID) {
				src = s
				break
			}
		}
		if src == nil {
			missing++
			fmt.Printf("not in the build(s): %s %s\n", pe.NameOr(f.ID.Type), pe.NameOr(f.ID.Name))
			continue
		}
		parts, err := src.ReadAll(f.ID)
		if err != nil {
			return err
		}
		ok := true
		for t := range stingray.NumDataType {
			got := o.Part(i, t)
			if string(got) != string(parts[t]) {
				ok = false
			}
		}
		if ok {
			same++
		} else {
			diff++
			fmt.Printf("differs from build %s: %s %s\n", src.Label, pe.NameOr(f.ID.Type), pe.NameOr(f.ID.Name))
		}
	}
	for _, p := range probs {
		fmt.Println("layout problem:", p)
	}
	fmt.Printf("%d entries identical to the build, %d differ, %d not in the build(s); %d layout problems\n", same, diff, missing, len(probs))
	if diff > 0 || len(probs) > 0 {
		return errors.New("verify failed")
	}
	return nil
}
