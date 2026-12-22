// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package criu

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

func TestRestoreProfileBoundary(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, podcontract.SnapshotControlMountPath, accessprofile.Directory(accessprofile.PostRestore))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	m := &types.CheckpointManifest{Artifact: types.ArtifactManifest{ContentUID: "id", ContainerName: "worker"}, CreatedAt: time.Now().UTC()}
	require.NoError(t, types.WriteManifest(root, m))
	onDisk, err := types.ReadManifest(root)
	require.NoError(t, err)
	t.Setenv(accessprofile.EnabledEnv, "")
	require.Nil(t, accessprofile.Open(root, accessprofile.PostRestore, m, logr.Discard()))
	t.Setenv(accessprofile.EnabledEnv, "1")
	require.Nil(t, accessprofile.Open(root, accessprofile.PreCheckpoint, m, logr.Discard()))
	profile := accessprofile.Open(root, accessprofile.PostRestore, onDisk, logr.Discard())
	require.NotNil(t, profile)
	notify := &restoreNotify{profile: profile, log: logr.Discard()}
	marker := filepath.Join(dir, accessprofile.BoundaryPrefix+accessprofile.SnapshotID(m))
	require.NoError(t, notify.PreRestore())
	require.NoFileExists(t, marker)
	require.NoError(t, notify.PostRestore(42))
	require.FileExists(t, marker)
	require.NoFileExists(t, filepath.Join(dir, accessprofile.Success))
	require.Equal(t, int32(42), notify.restoredPID)
	profile.Finish(true)
	require.FileExists(t, filepath.Join(dir, accessprofile.Success))
}

func TestObserverCannotRedirectBoundary(t *testing.T) {
	t.Setenv(accessprofile.EnabledEnv, "1")
	root := t.TempDir()
	control := filepath.Join(root, podcontract.SnapshotControlMountPath)
	outside := t.TempDir()
	require.NoError(t, os.Mkdir(control, 0o700))
	dir := filepath.Join(control, accessprofile.Directory(accessprofile.PostRestore))
	require.NoError(t, os.Symlink(outside, dir))
	m := &types.CheckpointManifest{}
	require.Nil(t, accessprofile.Open(root, accessprofile.PostRestore, m, logr.Discard()))
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0o700))
	profile := accessprofile.Open(root, accessprofile.PostRestore, m, logr.Discard())
	require.NotNil(t, profile)
	require.NoError(t, os.Rename(dir, dir+".old"))
	require.NoError(t, os.Symlink(outside, dir))
	profile.Mark()
	profile.Finish(false)
	names, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, names)
	require.FileExists(t, filepath.Join(dir+".old", accessprofile.Failed))
}
