// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

func fixture(t *testing.T, phase string) (ObserveOptions, string, *types.CheckpointManifest) {
	t.Helper()
	t.Setenv(accessprofile.EnabledEnv, "1")
	opts := ObserveOptions{Root: t.TempDir(), Store: t.TempDir(), Phase: phase, Output: filepath.Join(t.TempDir(), "phase.json")}
	files := []member{regular("pre.py", "1"), regular("lib/app.so", "1"), regular("post.py", "1"), regular("extra", "1")}
	opts.Source = testImage(t, opts.Store, testLayer(t, files...), true)
	for _, file := range files {
		name := filepath.Join(opts.Root, file.Name)
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
		require.NoError(t, os.WriteFile(name, []byte(file.body), 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(opts.Root, podcontract.SnapshotControlMountPath), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(opts.Root, podcontract.StatusDirPath), 0o700))
	snapshot := testSnapshot(t, opts.Source)
	m, err := types.ReadManifest(snapshot)
	require.NoError(t, err)
	return opts, snapshot, m
}

func touch(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(name, nil, 0o600))
}

func TestObserveAndCompare(t *testing.T) {
	opts, snapshot, m := fixture(t, accessprofile.PreCheckpoint)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	status := filepath.Join(opts.Root, podcontract.StatusDirPath)
	read := func(name string) {
		t.Helper()
		_, err := os.ReadFile(filepath.Join(opts.Root, name))
		require.NoError(t, err)
	}
	// Queue every event before the observer reads even one. The boundary
	// must follow kernel ordering, independent of observer scheduling.
	err := Observe(ctx, opts, func() {
		b := accessprofile.Open(opts.Root, opts.Phase, m, logr.Discard())
		require.NotNil(t, b)
		read("pre.py")
		read("lib/app.so")
		b.Mark()
		read("extra")
		b.Finish(true)
	})
	require.NoError(t, err)
	pre := opts.Output
	opts.Phase = accessprofile.PostRestore
	opts.Output = filepath.Join(t.TempDir(), "post.json")
	err = Observe(ctx, opts, func() {
		b := accessprofile.Open(opts.Root, opts.Phase, m, logr.Discard())
		require.NotNil(t, b)
		read("extra")
		b.Mark()
		read("lib/app.so")
		require.ErrorContains(t, accessprofile.Verify(opts.Root), "CRIU restore has not succeeded")
		b.Finish(true)
		require.Error(t, accessprofile.Verify(opts.Root), "verification must wait for the agent")
		touch(t, filepath.Join(status, podcontract.RestoreCompleteFile))
		require.Error(t, accessprofile.Verify(opts.Root), "a malformed completion file must not close the window")
		tmp := filepath.Join(status, ".complete")
		require.NoError(t, os.WriteFile(tmp, podcontract.FormatRestoreComplete(podcontract.RestoreComplete{PID: 42}), 0o600))
		require.NoError(t, os.Rename(tmp, filepath.Join(status, podcontract.RestoreCompleteFile)))
		read("post.py")
		require.NoError(t, accessprofile.Verify(opts.Root))
		read("extra")
	})
	require.NoError(t, err)
	require.Error(t, accessprofile.Verify(opts.Root))
	info, err := os.Stat(opts.Output)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	diff := Options{Source: opts.Source, Target: opts.Source, Store: opts.Store, Snapshot: snapshot, Profiles: []string{pre, opts.Output}}
	report, err := Compare(diff)
	require.NoError(t, err)
	require.Equal(t, "reuse-candidate", report.Recommendation)
	require.Empty(t, report.MissingPhases)
	require.Equal(t, 2, report.PreCheckpointPaths)
	require.Equal(t, 2, report.PostRestorePaths)
	diff.Target = testImage(t, opts.Store, testLayer(t, regular("pre.py", "2"), regular("lib/app.so", "2"),
		regular("post.py", "2"), regular("extra", "2")), false)
	report, err = Compare(diff)
	require.NoError(t, err)
	require.Equal(t, "recapture", report.Recommendation)
	require.Equal(t, 1, report.ChangedCRIU)
	require.Equal(t, 2, report.ChangedPreCheckpoint)
	require.Equal(t, 2, report.ChangedPostRestore)
	require.Equal(t, 1, report.Unobserved)
	require.Equal(t, []Change{
		{Path: "/extra", Kind: "modified"},
		{Path: "/lib/app.so", Kind: "modified", CRIU: true, PreCheckpoint: true, PostRestore: true},
		{Path: "/post.py", Kind: "modified", PostRestore: true},
		{Path: "/pre.py", Kind: "modified", PreCheckpoint: true},
	}, report.Changes)
	diff.Profiles = []string{pre}
	report, err = Compare(diff)
	require.NoError(t, err)
	require.Equal(t, []string{accessprofile.PostRestore}, report.MissingPhases)
	m.Artifact.ContentUID = "unrelated"
	require.NoError(t, types.WriteManifest(snapshot, m))
	_, err = Compare(diff)
	require.ErrorContains(t, err, "another snapshot")
}

func TestFailedObservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		act     func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary)
		message string
	}{
		{"failed after boundary", func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary) { b.Mark(); b.Finish(false) }, "attempt failed"},
		{"no boundary", func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary) { b.Finish(true) }, "missing"},
		{"cold start", func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary) {
			status := filepath.Join(opts.Root, podcontract.StatusDirPath)
			tmp := filepath.Join(status, ".cold")
			touch(t, tmp)
			require.NoError(t, os.Rename(tmp, filepath.Join(status, podcontract.ColdStartFile)))
			require.NoError(t, os.Remove(filepath.Join(status, podcontract.ColdStartFile)))
			b.Finish(false)
		}, "cold start"},
		{"early verification", func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary) {
			b.Mark()
			b.Finish(true)
			touch(t, filepath.Join(opts.Root, podcontract.SnapshotControlMountPath, accessprofile.Directory(opts.Phase), accessprofile.Verified))
		}, "before restore completion"},
		{"lost directory", func(t *testing.T, opts ObserveOptions, b *accessprofile.Boundary) {
			require.NoError(t, os.Rename(filepath.Join(opts.Root, "lib"), filepath.Join(opts.Root, "other")))
			b.Finish(false)
		}, "watch lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, m := fixture(t, accessprofile.PostRestore)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := Observe(ctx, opts, func() {
				b := accessprofile.Open(opts.Root, opts.Phase, m, logr.Discard())
				require.NotNil(t, b)
				tc.act(t, opts, b)
			})
			require.ErrorContains(t, err, tc.message)
			require.NoFileExists(t, opts.Output)
			require.NoDirExists(t, filepath.Join(opts.Root, podcontract.SnapshotControlMountPath, accessprofile.Directory(opts.Phase)))
		})
	}
}

func TestQueueOverflowAndTimeout(t *testing.T) {
	_, err := (&observer{}).event(-1, unix.IN_Q_OVERFLOW, "")
	require.ErrorContains(t, err, "overflow")
	opts, _, _ := fixture(t, accessprofile.PreCheckpoint)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	armed := false
	err = Observe(ctx, opts, func() { armed = true })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, armed)
	require.NoFileExists(t, opts.Output)
}

func TestPhaseUnion(t *testing.T) {
	opts, _, m := fixture(t, accessprofile.PostRestore)
	img, err := readImage(opts.Store, digest.Digest(opts.Source))
	require.NoError(t, err)
	id := accessprofile.SnapshotID(m)
	p := profile{Format: profileFormat, Phase: opts.Phase, Run: "run", Source: opts.Source, Complete: true, SnapshotID: id, Paths: map[string]*int{"post.py": new(int)}}
	require.NoError(t, p.publish(opts.Output))
	require.Error(t, p.publish(opts.Output))
	next := filepath.Join(t.TempDir(), "next.json")
	p.Run = "other"
	p.Paths = map[string]*int{"extra": new(int)}
	require.NoError(t, p.publish(next))
	seen, err := img.readProfiles(opts.Source, id, []string{opts.Output, next})
	require.NoError(t, err)
	require.Len(t, seen.post, 2)
	for _, change := range []func(*profile){
		func(p *profile) { p.Phase = "unknown" },
		func(p *profile) { p.Format = "snapshot-image-access/v2" },
		func(p *profile) { p.Complete = false },
		func(p *profile) { p.Source = digest.FromString("wrong").String() },
		func(p *profile) { p.Paths = map[string]*int{"post.py": nil} },
	} {
		modified := p
		change(&modified)
		data, err := json.Marshal(modified)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(next, data, 0o600))
		_, err = img.readProfiles(opts.Source, id, []string{next})
		require.Error(t, err)
	}
}

func TestMovedObserverKeepsReplacement(t *testing.T) {
	opts, _, _ := fixture(t, accessprofile.PreCheckpoint)
	dir := filepath.Join(opts.Root, podcontract.SnapshotControlMountPath, accessprofile.Directory(opts.Phase))
	other := filepath.Join(dir, accessprofile.Success)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := Observe(ctx, opts, func() {
		require.NoError(t, os.Rename(dir, dir+".old"))
		require.NoError(t, os.Mkdir(dir, 0o700))
		touch(t, other)
	})
	require.ErrorContains(t, err, "observer directory moved")
	require.FileExists(t, other)
	require.NoFileExists(t, opts.Output)
}

func TestPhaseRecommendations(t *testing.T) {
	before := testTree(t, testLayer(t, regular("pre", "1"), regular("lib", "1"), regular("post", "1")))
	seen := observations{pre: map[string]bool{"/pre": true}, post: map[string]bool{"/post": true}}
	for _, file := range []string{"pre", "post"} {
		after := testTree(t, testLayer(t, regular("pre", "1"), regular("lib", "1"), regular("post", "1")), testLayer(t, regular(file, "2")))
		r := compare(before, after, []string{"/lib"}, seen, types.OverlayManifest{})
		require.Equal(t, "recapture", r.Recommendation)
		require.Equal(t, 0, r.ChangedCRIU)
		require.Equal(t, file == "pre", r.Changes[0].PreCheckpoint)
		require.Equal(t, file == "post", r.Changes[0].PostRestore)
	}
	seen.unmatched = 1
	r := compare(before, before, []string{"/lib"}, seen, types.OverlayManifest{})
	require.Equal(t, "review", r.Recommendation)
	require.Equal(t, 1, r.Unmatched)
}
