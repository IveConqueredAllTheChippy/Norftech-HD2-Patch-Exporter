// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrGameFolder is returned when the output folder is (inside) a game
// install. The tool only makes files; copying a patch into a game is up to
// the user.
var ErrGameFolder = errors.New("refusing to write into a game install: write somewhere else and copy the files yourself")

var archiveName = regexp.MustCompile(`^[0-9a-f]{16}$`)

// CheckOutputDir refuses output folders that are, or are inside, a game
// install: any path part named "steamapps" or "Helldivers 2", or a folder
// (or one of its parents) that holds bundles.nxa, game.dll or helldivers2.exe,
// or that looks like a game data folder (many archives and no export marker).
func CheckOutputDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	for _, part := range strings.FieldsFunc(abs, func(r rune) bool { return r == '/' || r == '\\' }) {
		p := strings.ToLower(part)
		if p == "steamapps" || p == "helldivers 2" || p == "helldivers2" {
			return fmt.Errorf("%s: %w", dir, ErrGameFolder)
		}
	}
	for d := abs; ; d = filepath.Dir(d) {
		for _, marker := range []string{"bundles.nxa", "game.dll", "helldivers2.exe", "steam_api64.dll"} {
			if _, err := os.Stat(filepath.Join(d, marker)); err == nil {
				return fmt.Errorf("%s (found %s): %w", dir, marker, ErrGameFolder)
			}
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	ents, err := os.ReadDir(abs)
	if err != nil {
		return nil // does not exist yet
	}
	n := 0
	for _, e := range ents {
		if archiveName.MatchString(e.Name()) {
			n++
		}
	}
	if n > 8 {
		return fmt.Errorf("%s holds %d archives: %w", dir, n, ErrGameFolder)
	}
	return nil
}
