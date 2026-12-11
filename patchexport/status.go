// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 IveConqueredAllTheChippy
// Part of Norftech HD2 Patch Exporter; see README.md and LICENSE.

package patchexport

import (
	"encoding/json"
	"os"
	"time"
)

// Status is what the exporter writes to a -status file while it runs, so a
// host program (the Filediver add-on window) can show progress.
type Status struct {
	Stage    string    `json:"stage"` // opening, resolving, reading, writing, done, failed
	Message  string    `json:"message,omitempty"`
	Done     int       `json:"done"`
	Total    int       `json:"total"`
	Files    int       `json:"files,omitempty"`
	Bytes    int64     `json:"bytes,omitempty"`
	Outputs  []string  `json:"outputs,omitempty"`
	Error    string    `json:"error,omitempty"`
	Finished bool      `json:"finished"`
	Updated  time.Time `json:"updated"`
}

// StatusWriter writes a Status file atomically; a nil writer does nothing.
type StatusWriter struct {
	Path string
	last time.Time
	S    Status
}

func (w *StatusWriter) Set(stage, msg string, done, total int) {
	if w == nil {
		return
	}
	w.S.Stage, w.S.Message, w.S.Done, w.S.Total = stage, msg, done, total
	if time.Since(w.last) < 250*time.Millisecond && done != total && done != 0 {
		return
	}
	w.Flush()
}

func (w *StatusWriter) Flush() {
	if w == nil || w.Path == "" {
		return
	}
	w.last = time.Now()
	w.S.Updated = w.last.UTC()
	b, _ := json.MarshalIndent(w.S, "", "  ")
	tmp := w.Path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, w.Path)
	}
}
