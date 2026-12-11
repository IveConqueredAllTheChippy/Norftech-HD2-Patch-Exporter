// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"github.com/xypwn/filediver/stingray"
	"github.com/xypwn/filediver/stingray/state_machine"
	"github.com/xypwn/filediver/stingray/unit"
	"github.com/xypwn/filediver/stingray/unit/material"
)

// DepMode says how far to follow references.
type DepMode int

const (
	DepsNone   DepMode = iota // only the files asked for
	DepsDirect                // plus what they reference directly
	DepsFull                  // plus everything reachable
)

func ParseDepMode(s string) (DepMode, error) {
	switch s {
	case "none", "":
		return DepsNone, nil
	case "direct":
		return DepsDirect, nil
	case "full", "all":
		return DepsFull, nil
	}
	return 0, fmt.Errorf("unknown -deps %q (none, direct or full)", s)
}

func (m DepMode) String() string { return [...]string{"none", "direct", "full"}[m] }

var (
	TypeUnit          = stingray.Sum("unit")
	TypeMaterial      = stingray.Sum("material")
	TypeTexture       = stingray.Sum("texture")
	TypeBones         = stingray.Sum("bones")
	TypeStateMachine  = stingray.Sum("state_machine")
	TypeGeometryGroup = stingray.Sum("geometry_group")
	TypeAnimation     = stingray.Sum("animation")
)

// Picked is one file chosen for export.
type Picked struct {
	ID     stingray.FileID
	Src    *Source
	Asked  bool   // listed by the user (not a dependency)
	Reason string // why it is in ("asked", "texture of material x", ...)
	Depth  int
}

// Plan is the result of resolving a selection.
type Plan struct {
	Files   []Picked
	Missing []Want   // asked for, found in no source
	Notes   []string // references that could not be followed
	LeftOut []Picked // dependencies the Lean build already has
}

// Refs lists the files a file references, as far as the readers know the
// type (unit, material, state machine). Missing references are left out by
// the caller.
func Refs(src *Source, id stingray.FileID) ([]stingray.FileID, []string, error) {
	var refs []stingray.FileID
	add := func(name, typ stingray.Hash) {
		if name.Value != 0 {
			refs = append(refs, stingray.FileID{Name: name, Type: typ})
		}
	}
	switch id.Type {
	case TypeUnit, TypeMaterial, TypeStateMachine:
	default:
		return nil, nil, nil
	}
	main, err := src.Dir.Read(id, stingray.DataMain)
	if err != nil {
		return nil, nil, err
	}
	switch id.Type {
	case TypeUnit:
		info, err := unit.LoadInfo(bytes.NewReader(main))
		if err != nil {
			return nil, nil, fmt.Errorf("reading unit: %w", err)
		}
		add(info.BonesHash, TypeBones)
		add(info.StateMachine, TypeStateMachine)
		add(info.GeometryGroup, TypeGeometryGroup)
		for _, m := range info.Materials {
			add(m, TypeMaterial)
		}
	case TypeMaterial:
		m, err := material.LoadMain(bytes.NewReader(main))
		if err != nil {
			return nil, nil, fmt.Errorf("reading material: %w", err)
		}
		add(m.BaseMaterial, TypeMaterial)
		for _, t := range m.Textures {
			add(t, TypeTexture)
		}
	case TypeStateMachine:
		sm, err := state_machine.LoadStateMachine(bytes.NewReader(main))
		if err != nil {
			return nil, nil, fmt.Errorf("reading state machine: %w", err)
		}
		for _, l := range sm.Layers {
			for _, s := range l.States {
				for _, a := range s.AnimationHashes {
					add(a, TypeAnimation)
				}
			}
		}
	}
	slices.SortFunc(refs, func(a, b stingray.FileID) int { return a.Cmp(b) })
	return slices.Compact(refs), nil, nil
}

// ResolveOptions tunes [Resolve].
type ResolveOptions struct {
	Deps DepMode
	// SameName also takes the other files that share an asked-for unit's
	// name (e.g. its physics), which the game finds by name rather than by
	// a stored reference.
	SameName bool
	// Lean, when set, leaves out dependencies (never asked-for files) that
	// this build (the game the patch is meant for) already has, so the patch
	// adds files and never replaces the game's own shared files (base
	// shaders, dummy textures...) with older copies.
	Lean *Source
	// LeanSameOnly leaves out only the dependencies Lean has byte for byte;
	// changed ones go into the patch and replace the game's copies.
	LeanSameOnly bool
	// ByBuild holds the sources for entries that name their build (Want.Build).
	ByBuild map[string]*Source
}

// Resolve picks the files for a selection. Sources are tried in order: each
// asked-for file comes from the first source that has it, and its
// dependencies come from that same source.
func Resolve(srcs []*Source, wants []Want, opt ResolveOptions) (*Plan, error) {
	p := &Plan{}
	seen := map[stingray.FileID]bool{}
	var queue []Picked
	push := func(pk Picked) {
		if seen[pk.ID] {
			return
		}
		seen[pk.ID] = true
		queue = append(queue, pk)
	}
	for _, w := range wants {
		found := false
		try := srcs
		if w.Build != "" {
			s, ok := opt.ByBuild[w.Build]
			if !ok {
				return nil, fmt.Errorf("%s: build %q was not opened", w.Text, w.Build)
			}
			try = []*Source{s}
		}
		for _, s := range try {
			var ids []stingray.FileID
			if w.Type.Value != 0 {
				if s.Has(stingray.FileID{Name: w.Name, Type: w.Type}) {
					ids = append(ids, stingray.FileID{Name: w.Name, Type: w.Type})
				}
			} else {
				ids = s.ByName(w.Name)
			}
			if len(ids) == 0 {
				continue
			}
			found = true
			for _, id := range ids {
				push(Picked{ID: id, Src: s, Asked: true, Reason: "asked"})
				if opt.SameName && id.Type == TypeUnit {
					for _, other := range s.ByName(id.Name) {
						if other != id {
							push(Picked{ID: other, Src: s, Reason: "same name as unit " + NameOr(id.Name), Depth: 1})
						}
					}
				}
			}
			break
		}
		if !found {
			p.Missing = append(p.Missing, w)
		}
	}
	for i := 0; i < len(queue); i++ {
		pk := queue[i]
		if opt.Deps == DepsNone || (opt.Deps == DepsDirect && pk.Depth >= 1) {
			continue
		}
		refs, _, err := Refs(pk.Src, pk.ID)
		if err != nil {
			p.Notes = append(p.Notes, fmt.Sprintf("%s %s: %v", NameOr(pk.ID.Type), NameOr(pk.ID.Name), err))
			continue
		}
		for _, r := range refs {
			if !pk.Src.Has(r) {
				if !seen[r] {
					p.Notes = append(p.Notes, fmt.Sprintf("%s %s refers to %s %s, which build %s does not have", NameOr(pk.ID.Type), NameOr(pk.ID.Name), NameOr(r.Type), NameOr(r.Name), pk.Src.Label))
					seen[r] = true
				}
				continue
			}
			push(Picked{ID: r, Src: pk.Src, Reason: NameOr(r.Type) + " of " + NameOr(pk.ID.Type) + " " + NameOr(pk.ID.Name), Depth: pk.Depth + 1})
		}
	}
	for _, pk := range queue {
		if !pk.Asked && opt.Lean != nil && opt.Lean.Has(pk.ID) {
			drop := true
			if opt.LeanSameOnly {
				same, err := SameBytes(pk.Src, opt.Lean, pk.ID)
				if err != nil {
					return nil, err
				}
				drop = same
			}
			if drop {
				p.LeftOut = append(p.LeftOut, pk)
				continue
			}
		}
		p.Files = append(p.Files, pk)
	}
	slices.SortStableFunc(p.Files, func(a, b Picked) int {
		if a.Asked != b.Asked {
			if a.Asked {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Depth, b.Depth)
	})
	return p, nil
}

// SameBytes reports whether two builds have the same bytes for a file.
func SameBytes(a, b *Source, id stingray.FileID) (bool, error) {
	sa, ok := a.Sizes(id)
	if !ok {
		return false, nil
	}
	sb, ok := b.Sizes(id)
	if !ok || sa != sb {
		return false, nil
	}
	pa, err := a.ReadAll(id)
	if err != nil {
		return false, err
	}
	pb, err := b.ReadAll(id)
	if err != nil {
		return false, err
	}
	for t := range stingray.NumDataType {
		if !bytes.Equal(pa[t], pb[t]) {
			return false, nil
		}
	}
	return true, nil
}
