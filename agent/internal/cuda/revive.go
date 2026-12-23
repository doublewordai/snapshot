// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
)

// States reported by the checkpoint helper.
const (
	StateRunning      = "running"
	StateLocked       = "locked"
	StateCheckpointed = "checkpointed"
	StateFailed       = "failed"
)

// ProcessStates reads the GPU state of each process.
func ProcessStates(ctx context.Context, pids []int, helperBinaryPath string) (map[int]string, error) {
	states := make(map[int]string, len(pids))
	for _, pid := range pids {
		state, err := getState(ctx, pid, helperBinaryPath)
		if err != nil {
			return nil, err
		}
		states[pid] = state
	}
	return states, nil
}

// ReviveProcessTree hands a suspended workload back the GPUs it still holds,
// so a capture that could not be completed leaves it running rather than dead.
//
// Checkpointing is a reversible state machine, and a tree can be part way
// through it: a suspend that failed leaves some processes merely locked while
// others are already checkpointed, so each process is dispatched on its own
// state. The first failure ends the attempt: the tree is only usable if every
// process comes back, and the caller terminates it either way. No device
// remapping is needed, because the workload is being handed back the GPUs it
// never released.
func ReviveProcessTree(ctx context.Context, pids []int, helperBinaryPath string, log logr.Logger) error {
	return ReviveSource(ctx, pids, helperBinaryPath, "", 0, log)
}

// ReviveSourceCalls is the most helper calls ReviveSource makes for a tree of
// processes: a state read, a restore, an unlock and a confirming state read each.
func ReviveSourceCalls(processes int) int {
	return 4 * processes
}

// ReviveSource preserves serial recovery for callers without a verified GPU map.
//
// callTimeout bounds each helper call rather than the whole revival, so a large
// tree takes as long as its processes need; zero leaves only ctx. NVIDIA does not
// define a process's state after a restore or unlock is interrupted, so an
// expired call is not retried: the revival fails.
func ReviveSource(ctx context.Context, pids []int, helperBinaryPath, jobFile string, callTimeout time.Duration, log logr.Logger) error {
	return (&Source{JobFile: jobFile}).Revive(ctx, pids, helperBinaryPath, callTimeout, log)
}

// Revive returns each rank to its original GPU and then unlocks the tree.
func (s *Source) Revive(ctx context.Context, pids []int, helperBinaryPath string, callTimeout time.Duration, log logr.Logger) error {
	readState := func(pid int) (string, error) {
		ctx, cancel := callContext(ctx, callTimeout)
		defer cancel()
		start := time.Now()
		state, err := getStateWithJob(ctx, pid, helperBinaryPath, s.JobFile, true)
		s.report(log, pid, "state", start, err)
		return state, err
	}
	run := func(pid int, action string) error {
		ctx, cancel := callContext(ctx, callTimeout)
		defer cancel()
		start := time.Now()
		err := reviveAction(ctx, pid, action, helperBinaryPath, s.JobFile, log)
		s.report(log, pid, action, start, err)
		return err
	}
	locked := make([]bool, len(pids))
	err := runRanks(ctx, len(pids), s.width(s.RestoreConcurrency), func(i int) error {
		pid := pids[i]
		state, err := readState(pid)
		if err != nil {
			return fmt.Errorf("read GPU state of process %d: %w", pid, err)
		}
		switch state {
		case StateRunning:
			return nil
		case StateCheckpointed:
			if err := run(pid, actionRestore); err != nil {
				return fmt.Errorf("restore process %d: %w", pid, err)
			}
		case StateLocked:
			// Already restored or never checkpointed.
		default:
			return fmt.Errorf("process %d is %q and cannot be revived", pid, state)
		}
		locked[i] = true
		return nil
	})
	if err != nil {
		return err
	}
	// Rank-local restore is complete across the whole tree before any rank unlocks.
	for i, pid := range pids {
		if !locked[i] {
			continue
		}
		if err := run(pid, actionUnlock); err != nil {
			return fmt.Errorf("unlock process %d: %w", pid, err)
		}
	}
	// Revived only if every process is back to running: one left behind makes
	// the tree unusable to whatever holds the others.
	for _, pid := range pids {
		state, err := readState(pid)
		if err != nil {
			return fmt.Errorf("confirm process %d resumed: %w", pid, err)
		}
		if state != StateRunning {
			return fmt.Errorf("process %d is %q after revival, not %q", pid, state, StateRunning)
		}
	}
	return nil
}

// reviveAction runs one helper action in its own process group. restore and
// unlock normally run inside nsrestore and rely on the agent killing that
// group; revival runs them from the agent, where no such kill exists, so
// without their own group a helper child holding the output pipe would block
// past the caller's deadline.
func reviveAction(ctx context.Context, pid int, action, helperBinaryPath, jobFile string, log logr.Logger) error {
	return runJobAction(ctx, pid, action, "", helperBinaryPath, jobFile, true, log)
}

// callContext bounds one helper call; zero leaves the caller's context alone.
func callContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}
