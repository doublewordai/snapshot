// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
)

func TestSourcePlacement(t *testing.T) {
	s := Source{Devices: []string{"GPU-a", "GPU-b"}}
	pids := []int{41, 42}
	require.Nil(t, distinctDevices(pids, []string{"GPU-a", "GPU-b", "GPU-c"}, "41, GPU-a\n42, GPU-b"))
	for _, rows := range []string{
		"", "41, GPU-a", "41, GPU-a\n42, GPU-a", "41, GPU-a\n42, GPU-c",
		"41, GPU-a\n42, GPU-b\n41, GPU-c", "41, GPU-a\n42, GPU-b\n43, GPU-a",
		"41, GPU-a\n42, GPU-b\n[unknown]",
	} {
		require.Nil(t, distinctDevices(pids, s.Devices, rows))
	}
	s.placement = distinctDevices(pids, s.Devices, "42, GPU-b\n43, GPU-c\n41, GPU-a")
	require.Equal(t, 2, s.width(10))
	require.Equal(t, 1, s.width(0))
	s.JobFile = "live"
	require.Equal(t, 1, s.width(2))
}

func TestSourceRankBarriers(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run("fail="+strconv.FormatBool(fail), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("RANK_STATE", dir)
			t.Setenv("FAIL_SECOND", strconv.FormatBool(fail))
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte("#!/bin/sh\necho '41, GPU-a'\necho '42, GPU-b'\n"), 0700))
			// A serial implementation times out at the rendezvous. Early unlock
			// fails if either helper has yet to finish restoring its process.
			installFakeCUDAHelper(t, `set -eu
cd "$RANK_STATE"
if [ "$1" = --get-state ]; then cat "$3"; exit; fi
pid=$4
peer=$((83-pid))
case "$2" in
 lock) echo locked > "$pid";;
 checkpoint|restore)
   if [ "$2" = checkpoint ]; then test -f "$peer"; fi
   touch "$pid.$2"
   until [ -e "$peer.$2" ]; do sleep .01; done
   if [ "$2" = checkpoint ]; then echo checkpointed > "$pid"; exit; fi
   if [ "$pid" = 42 ] && [ "$FAIL_SECOND" = true ]; then exit 7; fi
   echo locked > "$pid"
   touch "$pid.done";;
 unlock)
   touch unlocked
   test -f "$peer.done" && test -f "$pid.done" || exit 8
   echo running > "$pid";;
 *) exit 9;;
esac
`)
			s := Source{CheckpointConcurrency: 2, RestoreConcurrency: 2, Devices: []string{"GPU-a", "GPU-b"}}
			pids := []int{41, 42}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := s.CheckpointProcessTree(ctx, pids, dir, logr.Discard())
			require.NoError(t, err)
			err = s.Revive(ctx, pids, cudaCheckpointHelperBinary, time.Second, logr.Discard())
			require.FileExists(t, filepath.Join(dir, "41.done"))
			if fail {
				require.ErrorContains(t, err, "restore process 42")
				require.NoFileExists(t, filepath.Join(dir, "unlocked"))
			} else {
				require.NoError(t, err)
				require.FileExists(t, filepath.Join(dir, "unlocked"))
			}
		})
	}
}

func TestSourceInterruptedCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- runRanks(t.Context(), 3, 2, func(i int) error {
				switch i {
				case 0:
					close(entered)
					<-release
				case 1:
					<-entered
					return os.ErrInvalid
				default:
					t.Error("scheduled another rank after a failed checkpoint")
				}
				return nil
			})
		}()
		synctest.Wait()
		// The second helper failed, but the first is still in the driver.
		select {
		case <-done:
			t.Fatal("returned before all helpers finished")
		default:
		}
		close(release)
		require.ErrorIs(t, <-done, os.ErrInvalid)
	})
}

// TestSourceCUDA exercises the driver on a private process only. Set both
// paths explicitly on a host with CUDA PyTorch and the built agent helper.
func TestSourceCUDA(t *testing.T) {
	python, helper := os.Getenv("TEST_SOURCE_CUDA_PYTHON"), os.Getenv("TEST_SOURCE_CUDA_HELPER")
	if python == "" && helper == "" {
		t.Skip("set TEST_SOURCE_CUDA_PYTHON and TEST_SOURCE_CUDA_HELPER for the CUDA smoke test")
	}
	require.FileExists(t, helper)
	require.FileExists(t, python)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-u", "-c", `import torch
data = torch.arange(1 << 22, dtype=torch.int32, device="cuda")
torch.cuda.synchronize()
print("ready")
assert input() == "resume"
assert torch.equal(data + 1, torch.arange(1, data.numel() + 1, dtype=data.dtype, device="cuda"))
`)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer in.Close()
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	scanner := bufio.NewScanner(out)
	require.True(t, scanner.Scan())
	require.Equal(t, "ready", scanner.Text())
	previous := cudaCheckpointHelperBinary
	cudaCheckpointHelperBinary = helper
	defer func() { cudaCheckpointHelperBinary = previous }()
	s := Source{}
	pids := []int{cmd.Process.Pid}
	timings, err := s.CheckpointProcessTree(ctx, pids, t.TempDir(), logr.Discard())
	require.NoError(t, err)
	state, err := getState(ctx, pids[0], helper)
	require.NoError(t, err)
	require.Equal(t, StateCheckpointed, state)
	start := time.Now()
	require.NoError(t, s.Revive(ctx, pids, helper, 10*time.Second, logr.Discard()))
	t.Logf("CUDA checkpoint %s, return to source %s", timings.TotalDuration, time.Since(start))
	_, err = in.Write([]byte("resume\n"))
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
}
