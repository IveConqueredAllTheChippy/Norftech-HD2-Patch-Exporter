// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/xypwn/filediver/hashes"
	"github.com/xypwn/filediver/stingray"
)

// Want is one requested file. Type is zero when any type with that name is
// wanted.
type Want struct {
	Name stingray.Hash
	Type stingray.Hash
	Text string // as written by the user
	// Build, when set, is the build this file must come from (instead of the
	// -build list), as written after "@".
	Build string
}

var hexHash = regexp.MustCompile(`^(0x)?[0-9a-fA-F]{16}$`)

// ParseHashOrName reads a 16-digit hex hash (with or without 0x) or hashes
// a name such as "unit" or "content/fac_helldivers/.../x".
func ParseHashOrName(s string) stingray.Hash {
	s = strings.TrimSpace(s)
	if hexHash.MatchString(s) {
		v, _ := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(s), "0x"), 16, 64)
		return stingray.Hash{Value: v}
	}
	return stingray.Sum(s)
}

// ParseWant reads one selection token:
//
//	unit:0x1234567890abcdef    type name + hash
//	unit:content/units/x       type name + file name
//	0x1234567890abcdef         every type with that name hash
//	0xe0a48d0be9a7453f.0x...   name.type as two hashes (Filediver's file id order)
func ParseWant(tok string) (Want, error) {
	tok = strings.TrimSpace(tok)
	if i := strings.LastIndexByte(tok, '@'); i > 0 {
		w, err := ParseWant(tok[:i])
		w.Build, w.Text = strings.TrimSpace(tok[i+1:]), tok
		return w, err
	}
	if tok == "" {
		return Want{}, fmt.Errorf("empty entry")
	}
	if t, n, ok := strings.Cut(tok, ":"); ok && !strings.Contains(t, "/") {
		return Want{Type: ParseHashOrName(t), Name: ParseHashOrName(n), Text: tok}, nil
	}
	if n, t, ok := strings.Cut(tok, "."); ok && hexHash.MatchString(n) && hexHash.MatchString(t) {
		return Want{Type: ParseHashOrName(t), Name: ParseHashOrName(n), Text: tok}, nil
	}
	return Want{Name: ParseHashOrName(tok), Text: tok}, nil
}

// ParseList reads a selection list: one entry per line (the first field;
// tabs, spaces or commas separate fields), "#" starts a comment. A tab
// separated "type<TAB>hash" pair from Filediver's lists is read as type:hash.
// A later field "@BUILD" names the build that entry must come from.
func ParseList(r io.Reader) ([]Want, error) {
	var out []Want
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	line := 0
	for sc.Scan() {
		line++
		s := sc.Text()
		if i := strings.IndexByte(s, '#'); i >= 0 {
			s = s[:i]
		}
		f := strings.FieldsFunc(s, func(r rune) bool { return r == '\t' || r == ',' || r == ' ' })
		if len(f) == 0 {
			continue
		}
		tok := f[0]
		if len(f) >= 2 && !strings.Contains(f[0], ":") && !hexHash.MatchString(f[0]) && hexHash.MatchString(f[1]) {
			tok = f[0] + ":" + f[1]
		}
		for _, x := range f[1:] {
			if strings.HasPrefix(x, "@") && len(x) > 1 && !strings.Contains(tok, "@") {
				tok += x
			}
		}
		w, err := ParseWant(tok)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", line, err)
		}
		out = append(out, w)
	}
	return out, sc.Err()
}

// ParseInline reads a comma separated selection from a flag.
func ParseInline(s string) ([]Want, error) {
	var out []Want
	for _, tok := range strings.Split(s, ",") {
		if strings.TrimSpace(tok) == "" {
			continue
		}
		w, err := ParseWant(tok)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, nil
}

var (
	namesOnce sync.Once
	names     map[stingray.Hash]string
)

// Name gives the known name of a hash (file names and type names from
// Filediver's hash list), or "" when unknown.
func Name(h stingray.Hash) string {
	namesOnce.Do(func() {
		names = map[stingray.Hash]string{}
		for _, s := range hashes.ParseHashes(hashes.Hashes) {
			names[stingray.Sum(s)] = s
		}
	})
	return names[h]
}

// NameOr gives the known name or the hash as 16 hex digits.
func NameOr(h stingray.Hash) string {
	if n := Name(h); n != "" {
		return n
	}
	return fmt.Sprintf("%016x", h.Value)
}

// AllNames calls fn for every known name.
func AllNames(fn func(stingray.Hash, string)) {
	Name(stingray.Hash{})
	for h, s := range names {
		fn(h, s)
	}
}
