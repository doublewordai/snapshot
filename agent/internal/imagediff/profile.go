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
)

// A prefetch plan can omit infrequent and expensive paths. Use the raw
// worker_prefetch.py profile for every run, including paths seen only once.
type profile struct {
	Source   string          `json:"source"`
	Workload string          `json:"workload"`
	Launch   string          `json:"launch"`
	Tool     string          `json:"tool"`
	Run      string          `json:"run"`
	Complete bool            `json:"complete"`
	Paths    map[string]*int `json:"paths"`
}

func (img *image) startupPaths(source string, profiles []string) (map[string]bool, error) {
	paths := make(map[string]bool)
	runs := make(map[string]bool)
	var first profile
	for _, file := range profiles {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		var p profile
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("decode raw profile %s: %w", file, err)
		}
		if !p.Complete || len(p.Paths) == 0 || strings.TrimSpace(p.Run) == "" || runs[p.Run] {
			return nil, fmt.Errorf("incomplete or duplicate profile %s", file)
		}
		if p.Source != source {
			return nil, fmt.Errorf("profile %s is for another source manifest", file)
		}
		for _, id := range []string{p.Workload, p.Launch, p.Tool} {
			if _, err := parseDigest(id); err != nil {
				return nil, fmt.Errorf("profile %s workload, launch or tool: %w", file, err)
			}
		}
		if len(runs) == 0 {
			first = p
		} else if p.Workload != first.Workload || p.Launch != first.Launch || p.Tool != first.Tool {
			return nil, fmt.Errorf("profile %s differs in workload, launch or tool", file)
		}
		runs[p.Run] = true
		for name, layer := range p.Paths {
			if name == "." || !fs.ValidPath(name) || strings.TrimSpace(name) != name || strings.HasPrefix(name, "#") ||
				strings.ContainsAny(name, "*?[\\") || strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
				return nil, fmt.Errorf("invalid path in profile %s", file)
			}
			item, ok := img.files["/"+name]
			if layer == nil || *layer < 0 || *layer >= len(img.manifest.Layers) || !ok || item.layer != *layer {
				return nil, fmt.Errorf("profile %s: source layer mismatch for %q", file, name)
			}
			paths["/"+name] = true
		}
	}
	return paths, nil
}
