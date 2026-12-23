// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/errgroup"
)

// Source lives for one capture, through return of the original CUDA processes.
// Checkpoint and restore can overlap across PIDs only after verifying placement
// with all ranks locked. The driver mutates a shared launch-job file.
type Source struct {
	JobFile               string
	CheckpointConcurrency int
	RestoreConcurrency    int
	Devices               []string
	placement             map[int]string
}

func (s *Source) inspectLocked(ctx context.Context, pids []int, log logr.Logger) {
	s.placement = nil
	if max(s.CheckpointConcurrency, s.RestoreConcurrency) <= 1 {
		return
	}
	if s.JobFile != "" || len(pids) < 2 || len(pids) != len(s.Devices) {
		log.Info("Using serial CUDA helpers", "sharedJob", s.JobFile != "", "processes", len(pids), "devices", len(s.Devices))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-compute-apps=pid,gpu_uuid", "--format=csv,noheader,nounits").Output()
	if err == nil {
		s.placement = distinctDevices(pids, s.Devices, string(out))
	}
	if s.placement == nil {
		log.Info("Using serial CUDA helpers because GPU ownership was not verified")
	}
}

// Check both directions. A second process on an allocated device or a second
// device for a target PID makes the entire group ineligible.
func distinctDevices(pids []int, devices []string, output string) map[int]string {
	if len(pids) != len(devices) {
		return nil
	}
	owners := make(map[string]bool, len(devices))
	for _, device := range devices {
		if !strings.HasPrefix(device, "GPU-") || owners[device] {
			return nil
		}
		owners[device] = true
	}
	placement := make(map[int]string, len(pids))
	for _, pid := range pids {
		if _, exists := placement[pid]; exists || pid <= 0 {
			return nil
		}
		placement[pid] = ""
	}
	for row := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		id, uuid, ok := strings.Cut(row, ",")
		pid, err := strconv.Atoi(strings.TrimSpace(id))
		if !ok || err != nil || pid <= 0 {
			return nil
		}
		uuid = strings.TrimSpace(uuid)
		mapped, target := placement[pid]
		unused, allocated := owners[uuid]
		if !target && !allocated {
			continue
		}
		if !target || !unused || mapped != "" {
			return nil
		}
		placement[pid] = uuid
		owners[uuid] = false
	}
	for _, uuid := range placement {
		if uuid == "" {
			return nil
		}
	}
	return placement
}

func (s *Source) width(limit int) int {
	if s.JobFile != "" || len(s.placement) == 0 {
		return 1
	}
	return max(1, min(limit, len(s.placement)))
}

// Stop admitting work on a helper error. Do not cancel a sibling in the
// driver. Its state after interruption is unspecified. Always join the group
// before refreshing the artifact, unlocking, or attempting recovery.
func runRanks(ctx context.Context, count, width int, fn func(int) error) error {
	if width <= 1 {
		for i := range count {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(i); err != nil {
				return err
			}
		}
		return nil
	}
	var next atomic.Int64
	var group errgroup.Group
	for range min(width, count) {
		group.Go(func() error {
			for {
				i := int(next.Add(1) - 1)
				if i >= count {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := fn(i); err != nil {
					next.Store(int64(count))
					return err
				}
			}
		})
	}
	return group.Wait()
}

func (s *Source) report(log logr.Logger, pid int, action string, start time.Time, err error) {
	if s.Devices != nil {
		log.Info("Source CUDA phase", "pid", pid, "device", s.placement[pid],
			"action", action, "duration", time.Since(start).String(), "success", err == nil)
	}
}
