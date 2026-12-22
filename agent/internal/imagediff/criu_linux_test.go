// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build profileintegration

package imagediff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	criurpc "github.com/checkpoint-restore/go-criu/v8/rpc"
	"github.com/go-logr/logr"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/criu"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

// Run as PID 1 in a disposable namespace. See docs/operate/image-profiles.md.
// The worker closes one input, keeps one descriptor and opens another input
// only after restore. Exercise both CRIU notifications over real RPC.
func TestCRIUImageProfile(t *testing.T) {
	require.Equal(t, 1, os.Getpid(), "use an isolated PID namespace")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	opts, _, m := fixture(t, accessprofile.PreCheckpoint)
	status := filepath.Join(opts.Root, podcontract.StatusDirPath)
	control := filepath.Join(opts.Root, podcontract.SnapshotControlMountPath)
	arm := func(opts ObserveOptions) <-chan error {
		t.Helper()
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- Observe(ctx, opts, func() { close(ready) }) }()
		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("observer stopped before it was armed: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return done
	}
	bundle := t.TempDir()
	bin, err := exec.LookPath("criu")
	require.NoError(t, err)
	require.NoError(t, os.Symlink(bin, filepath.Join(bundle, "criu")))
	require.NoError(t, os.Mkdir(filepath.Join(bundle, "criu-plugins"), 0o700))
	images := t.TempDir()
	log := logr.Discard()
	pre := opts.Output
	before := arm(opts)
	worker := exec.CommandContext(ctx, "python3", "-I", "-S", "-c", `
import os, sys, time
control = sys.argv[1]
with open("pre.py") as f:
    first = f.read()
with open("lib/app.so") as lib:
    open(os.path.join(control, "started"), "w").close()
    while not os.path.exists(sys.argv[2]):
        time.sleep(.01)
    with open("post.py") as last:
        result = first + lib.read() + last.read()
    with open(os.path.join(control, "result"), "w") as f:
        f.write(result)
`, control, filepath.Join(status, podcontract.RestoreCompleteFile))
	worker.Env = []string{}
	worker.Dir = opts.Root
	worker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, worker.Start())
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(control, "started")); return err == nil }, 5*time.Second, 10*time.Millisecond)
	b := accessprofile.Open(opts.Root, opts.Phase, m, log)
	require.NotNil(t, b)
	dump := &criurpc.CriuOpts{Pid: new(int32(worker.Process.Pid)), Unprivileged: new(true)}
	_, err = criu.ExecuteDump(dump, images, &types.CRIUSettings{}, log, nil, b)
	b.Finish(err == nil)
	require.NoError(t, err)
	_ = worker.Wait()
	require.NoError(t, <-before)

	opts.Phase = accessprofile.PostRestore
	opts.Output = filepath.Join(t.TempDir(), "post.json")
	after := arm(opts)
	b = accessprofile.Open(opts.Root, opts.Phase, m, log)
	require.NotNil(t, b)
	restore := &criurpc.CriuOpts{Unprivileged: new(true), RstSibling: new(true)}
	pid, cleanup, _, err := criu.ExecuteRestore(restore, m, images, bundle, criu.KeepPlan{}, false, nil, nil, b, log)
	b.Finish(err == nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, cleanup()) }()
	require.Positive(t, pid)
	tmp := filepath.Join(status, ".complete")
	require.NoError(t, os.WriteFile(tmp, podcontract.FormatRestoreComplete(podcontract.RestoreComplete{PID: int(pid)}), 0o600))
	require.NoError(t, os.Rename(tmp, filepath.Join(status, podcontract.RestoreCompleteFile)))
	require.Eventually(t, func() bool {
		result, err := os.ReadFile(filepath.Join(control, "result"))
		return err == nil && string(result) == "111"
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, accessprofile.Verify(opts.Root))
	require.NoError(t, <-after)
	restored, err := os.FindProcess(int(pid))
	require.NoError(t, err)
	state, err := restored.Wait()
	require.NoError(t, err)
	require.True(t, state.Success())
	img, err := readImage(opts.Store, digest.Digest(opts.Source))
	require.NoError(t, err)
	seen, err := img.readProfiles(opts.Source, accessprofile.SnapshotID(m), []string{pre, opts.Output})
	require.NoError(t, err)
	require.True(t, seen.pre["/pre.py"] && seen.pre["/lib/app.so"])
	require.False(t, seen.pre["/post.py"])
	require.True(t, seen.post["/post.py"] && seen.post["/lib/app.so"])
	require.False(t, seen.post["/pre.py"])
}
