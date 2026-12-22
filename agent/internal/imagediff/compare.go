// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package imagediff compares local OCI images with the files used by a snapshot.
// The result is diagnostic and never grants permission to restore.
package imagediff

import (
	"archive/tar"
	"cmp"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/criu"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/compat"
)

type Options struct {
	Snapshot    string
	Store       string
	TargetStore string
	Source      string
	Target      string
	Profiles    []string
}

type Report struct {
	ContentUID           string   `json:"contentUID"`
	Container            string   `json:"container"`
	Source               string   `json:"source"`
	Target               string   `json:"target"`
	Recommendation       string   `json:"recommendation"`
	PlatformChanged      bool     `json:"platformChanged"`
	ConfigChanged        bool     `json:"configChanged"`
	Profiles             int      `json:"profiles"`
	CRIUPaths            int      `json:"criuPaths"`
	StartupPaths         int      `json:"startupPaths"`
	PreCheckpointPaths   int      `json:"preCheckpointPaths"`
	PostRestorePaths     int      `json:"postRestorePaths"`
	MissingPhases        []string `json:"missingPhases,omitempty"`
	Unmatched            int      `json:"unmatched,omitempty"`
	Changed              int      `json:"changed"`
	ChangedCRIU          int      `json:"changedCRIU"`
	ChangedStartup       int      `json:"changedStartup"`
	ChangedPreCheckpoint int      `json:"changedPreCheckpoint"`
	ChangedPostRestore   int      `json:"changedPostRestore"`
	Unobserved           int      `json:"unobserved"`
	Unresolved           []string `json:"unresolved,omitempty"`
	Changes              []Change `json:"changes"`
}

type Change struct {
	Path          string `json:"path"`
	Kind          string `json:"kind"`
	CRIU          bool   `json:"criu"`
	Startup       bool   `json:"startup"`
	PreCheckpoint bool   `json:"preCheckpoint"`
	PostRestore   bool   `json:"postRestore"`
}

// Compare reads a local, completed snapshot and two platform manifests. It
// never unpacks a layer or reads a file through a path supplied by an image.
func Compare(opts Options) (*Report, error) {
	if opts.Snapshot == "" || opts.Store == "" {
		return nil, fmt.Errorf("snapshot and store are required")
	}
	if opts.TargetStore == "" {
		opts.TargetStore = opts.Store
	}
	source, err := parseDigest(opts.Source)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	target, err := parseDigest(opts.Target)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	snapshot, err := types.ReadManifest(opts.Snapshot)
	if err != nil {
		return nil, err
	}
	refs, err := criu.ReadReferencedPaths(opts.Snapshot)
	if err != nil {
		return nil, fmt.Errorf("read CRIU references: %w", err)
	}
	before, err := readImage(opts.Store, source)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	if err := before.checkSource(opts.Store, source, compat.ImageDigest(snapshot.K8s.ImageID), snapshot.Host.CPUArch); err != nil {
		return nil, err
	}
	observed, err := before.readProfiles(opts.Source, accessprofile.SnapshotID(snapshot), opts.Profiles)
	if err != nil {
		return nil, err
	}
	after, err := readImage(opts.TargetStore, target)
	if err != nil {
		return nil, fmt.Errorf("target: %w", err)
	}
	report := compare(before, after, refs, observed, snapshot.Overlay)
	report.Source, report.Target = opts.Source, opts.Target
	report.ContentUID = snapshot.Artifact.ContentUID
	report.Container = snapshot.Artifact.ContainerName
	report.Profiles = len(opts.Profiles)
	return report, nil
}

type evidence uint8

const (
	atCheckpoint evidence = 1 << iota
	legacyStartup
	beforeCheckpoint
	afterRestore
)

// Resolve links within the source image. A changed parent directory or an
// intermediate symlink can break a lookup even if the file bytes still match.
func (tree filesystem) trace(name string, deps map[string]evidence, phase evidence, mounts map[string]bool) bool {
	if mounts["/"] {
		return false
	}
	deps["/"] |= phase
	dir := "/"
	links := 0
	remaining := strings.Split(name, "/")
	for len(remaining) != 0 {
		part := remaining[0]
		remaining = remaining[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			dir = path.Dir(dir)
			continue
		}
		current := path.Join(dir, part)
		item, ok := tree[current]
		if !ok || mounts[current] {
			return false
		}
		deps[current] |= phase
		if item.kind == tar.TypeSymlink {
			links++
			if links > 40 || item.link == "" {
				return false
			}
			if path.IsAbs(item.link) {
				dir = "/"
			}
			remaining = append(strings.Split(item.link, "/"), remaining...)
			continue
		}
		if len(remaining) > 0 && item.kind != tar.TypeDir {
			return false
		}
		dir = current
	}
	return true
}

func compare(before, after *image, refs []string, observed observations, overlay types.OverlayManifest) *Report {
	r := &Report{
		PlatformChanged:    !reflect.DeepEqual(before.config.Platform, after.config.Platform),
		ConfigChanged:      !reflect.DeepEqual(before.config.Config, after.config.Config),
		CRIUPaths:          len(refs),
		StartupPaths:       len(observed.startup),
		PreCheckpointPaths: len(observed.pre),
		PostRestorePaths:   len(observed.post),
		Unmatched:          observed.unmatched,
		Changes:            []Change{},
	}
	if len(observed.pre) == 0 {
		r.MissingPhases = append(r.MissingPhases, accessprofile.PreCheckpoint)
	}
	if len(refs) == 0 {
		r.MissingPhases = append(r.MissingPhases, "checkpoint")
	}
	if len(observed.post) == 0 {
		r.MissingPhases = append(r.MissingPhases, accessprofile.PostRestore)
	}
	mounts := make(map[string]bool)
	for _, dest := range slices.Concat(overlay.BindMountDests, overlay.ExternalPaths) {
		mounts[path.Clean(dest)] = true
	}
	deps := make(map[string]evidence)
	trace := func(name string, phase evidence) {
		if !before.files.trace(name, deps, phase, mounts) {
			r.Unresolved = append(r.Unresolved, name)
		}
	}
	for _, name := range refs {
		trace(name, atCheckpoint)
	}
	for name := range observed.startup {
		trace(name, legacyStartup)
	}
	for name := range observed.pre {
		trace(name, beforeCheckpoint)
	}
	for name := range observed.post {
		trace(name, afterRestore)
	}
	slices.Sort(r.Unresolved)
	r.Unresolved = slices.Compact(r.Unresolved)

	oldLinks, newLinks := before.files.linkGroups(), after.files.linkGroups()
	for name, old := range before.files {
		if now, ok := after.files[name]; !ok {
			r.add(name, "removed", deps[name])
		} else if !old.equal(now) || !slices.Equal(oldLinks[old.inode], newLinks[now.inode]) {
			r.add(name, "modified", deps[name])
		}
	}
	for name := range after.files {
		if _, ok := before.files[name]; !ok {
			r.add(name, "added", deps[name])
		}
	}
	slices.SortFunc(r.Changes, func(a, b Change) int { return cmp.Compare(a.Path, b.Path) })
	switch {
	case r.PlatformChanged || r.ConfigChanged || r.Changed > r.Unobserved:
		r.Recommendation = "recapture"
	case r.Unobserved > 0 || len(r.Unresolved) > 0 || len(r.MissingPhases) > 0 || r.Unmatched > 0:
		r.Recommendation = "review"
	default:
		r.Recommendation = "reuse-candidate"
	}
	return r
}

func (r *Report) add(name, kind string, e evidence) {
	c := Change{Path: name, Kind: kind, CRIU: e&atCheckpoint != 0, Startup: e&legacyStartup != 0,
		PreCheckpoint: e&beforeCheckpoint != 0, PostRestore: e&afterRestore != 0}
	r.Changes = append(r.Changes, c)
	r.Changed++
	if c.CRIU {
		r.ChangedCRIU++
	}
	if c.Startup {
		r.ChangedStartup++
	}
	if c.PreCheckpoint {
		r.ChangedPreCheckpoint++
	}
	if c.PostRestore {
		r.ChangedPostRestore++
	}
	if e == 0 {
		r.Unobserved++
	}
}
