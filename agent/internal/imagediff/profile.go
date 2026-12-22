// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"unicode"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
)

const profileFormat = "snapshot-image-access/v1"

// Legacy worker_prefetch.py profiles have no checkpoint boundary. Keep
// their paths separate even when the same file appears in a measured phase.
type profile struct {
	Format     string          `json:"format,omitempty"`
	Phase      string          `json:"phase,omitempty"`
	SnapshotID string          `json:"snapshotID,omitempty"`
	Source     string          `json:"source"`
	Workload   string          `json:"workload,omitempty"`
	Launch     string          `json:"launch,omitempty"`
	Tool       string          `json:"tool,omitempty"`
	Run        string          `json:"run"`
	Complete   bool            `json:"complete"`
	Paths      map[string]*int `json:"paths"`
	Unmatched  int             `json:"unmatched,omitempty"`
}

type observations struct {
	startup, pre, post map[string]bool
	unmatched          int
}

func (img *image) readProfiles(source, snapshotID string, files []string) (observations, error) {
	seen := observations{startup: make(map[string]bool), pre: make(map[string]bool), post: make(map[string]bool)}
	runs := make(map[string]bool)
	var first profile
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return seen, err
		}
		var p profile
		if err := json.Unmarshal(raw, &p); err != nil {
			return seen, fmt.Errorf("decode raw profile %s: %w", file, err)
		}
		if !p.Complete || p.Paths == nil || strings.TrimSpace(p.Run) == "" || runs[p.Run] || p.Unmatched < 0 {
			return seen, fmt.Errorf("incomplete or duplicate profile %s", file)
		}
		if p.Source != source {
			return seen, fmt.Errorf("profile %s is for another source manifest", file)
		}
		runs[p.Run] = true
		var paths map[string]bool
		switch p.Format {
		case "":
			if len(p.Paths) == 0 || p.Phase != "" || p.SnapshotID != "" || p.Unmatched != 0 {
				return seen, fmt.Errorf("invalid legacy profile %s", file)
			}
			for _, id := range []string{p.Workload, p.Launch, p.Tool} {
				if _, err := parseDigest(id); err != nil {
					return seen, fmt.Errorf("profile %s workload, launch or tool: %w", file, err)
				}
			}
			if first.Run == "" {
				first = p
			} else if p.Workload != first.Workload || p.Launch != first.Launch || p.Tool != first.Tool {
				return seen, fmt.Errorf("profile %s differs in workload, launch or tool", file)
			}
			paths = seen.startup
		case profileFormat:
			if p.SnapshotID != snapshotID || snapshotID == "" {
				return seen, fmt.Errorf("profile %s belongs to another snapshot", file)
			}
			switch p.Phase {
			case accessprofile.PreCheckpoint:
				paths = seen.pre
			case accessprofile.PostRestore:
				paths = seen.post
			default:
				return seen, fmt.Errorf("unknown phase in profile %s", file)
			}
			seen.unmatched += p.Unmatched
		default:
			return seen, fmt.Errorf("unknown format in profile %s", file)
		}
		for name, layer := range p.Paths {
			if name == "." || !fs.ValidPath(name) || strings.ContainsRune(name, 0) || (p.Format == "" && !literal(name)) {
				return seen, fmt.Errorf("invalid path in profile %s", file)
			}
			item, ok := img.files["/"+name]
			if layer == nil || *layer < 0 || *layer >= len(img.manifest.Layers) || !ok || item.layer != *layer {
				return seen, fmt.Errorf("profile %s: source layer mismatch for %q", file, name)
			}
			paths["/"+name] = true
		}
	}
	return seen, nil
}

func literal(name string) bool {
	return strings.TrimSpace(name) == name && !strings.HasPrefix(name, "#") &&
		!strings.ContainsAny(name, "*?[\\") && strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}
