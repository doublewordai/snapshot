// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"fmt"
	"math"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/ai-dynamo/snapshot/agent/internal/cuda"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
)

// The source may move GPU allocations into host memory after admission. Its
// memory limit budgets for that working set even when no pages are resident yet.
// Without a container limit use the node's RAM. This is a memory budget, not
// a prediction of compression or the size of the writable layer.
func captureMemoryBudget(limit string) (uint64, error) {
	if limit != "" {
		q, err := resource.ParseQuantity(limit)
		if err != nil || q.Sign() <= 0 || q.CmpInt64(math.MaxInt64) > 0 {
			return 0, fmt.Errorf("invalid source memory limit %q", limit)
		}
		return uint64(q.Value()), nil
	}
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0, fmt.Errorf("read node memory for source without a limit: %w", err)
	}
	return info.Totalram * uint64(info.Unit), nil
}

// A dedicated worker without a limit writes directly to disk when it can. Its
// current anonymous memory gives a floor without refusing a small job merely
// because its node has more RAM than the disk. Never use that floor to admit RAM staging.
func checkpointSpaceBudget(ctx context.Context, req CheckpointRequest, state *types.CheckpointContainerSnapshot, bound, customStorage bool) (uint64, error) {
	var bytes uint64
	var err error
	if !req.ResumeSource && !bound && req.Pod.MemoryLimit == "" {
		var minimum int64
		minimum, err = snapshotruntime.MinimumImageSize(snapshotruntime.HostProcPath, snapshotruntime.ProcessTreePIDs(state.PID))
		bytes = uint64(max(minimum, 0))
	} else {
		bytes, err = captureMemoryBudget(req.Pod.MemoryLimit)
	}
	if err != nil {
		return 0, err
	}
	// CustomStorage writes GPU allocations separately from the host pages.
	if customStorage {
		deviceBytes, err := cuda.DeviceMemoryCapacity(ctx, cuda.GPUUUIDs(state.GPUs))
		if err != nil {
			return 0, err
		}
		if deviceBytes > math.MaxUint64-bytes {
			return 0, fmt.Errorf("GPU and host memory exceed the checkpoint budget range")
		}
		bytes += deviceBytes
	}
	// The mutable layer accompanies the CRIU images. First-worker filesystem
	// captures go straight to disk and need no layer walk during their offer.
	if state.UpperDir != "" && (bound || (!req.ResumeSource && req.Pod.MemoryLimit != "")) {
		layer, err := regularFileBytes(state.UpperDir)
		if err != nil {
			return 0, fmt.Errorf("size checkpoint writable layer: %w", err)
		}
		if layer > math.MaxUint64-bytes {
			return 0, fmt.Errorf("writable layer exceeds the checkpoint budget range")
		}
		bytes += layer
	}
	return bytes, nil
}

// CheckServingCaptureSpace checks the filesystem that will receive the dump.
// Other users and the writable layer can still exhaust the store during capture.
func CheckServingCaptureSpace(dir, memoryLimit string, reservedStaging bool) error {
	required, err := captureMemoryBudget(memoryLimit)
	if err != nil {
		return err
	}
	return checkCaptureSpace(dir, required, reservedStaging)
}

func checkCaptureSpace(dir string, required uint64, reservedStaging bool) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return fmt.Errorf("measure checkpoint space at %s: %w", dir, err)
	}
	block := stat.Frsize
	if block <= 0 {
		block = stat.Bsize
	}
	if block <= 0 {
		return fmt.Errorf("invalid filesystem block size at %s", dir)
	}
	available := uint64(math.MaxUint64)
	if stat.Bavail <= math.MaxUint64/uint64(block) {
		available = stat.Bavail * uint64(block)
	}
	if available < required {
		return &DumpSpaceError{Dir: dir, Err: fmt.Errorf("%s has %d bytes available for a checkpoint budget of %d bytes: %w", dir, available, required, unix.ENOSPC)}
	}
	if stat.Type == unix.TMPFS_MAGIC && !reservedStaging {
		return fmt.Errorf("filesystem checkpoint store %s is RAM-backed and has no staging reservation", dir)
	}
	if stat.Type == unix.TMPFS_MAGIC && !stagingMemoryAvailable(required) {
		return &DumpSpaceError{Dir: dir, Err: fmt.Errorf("insufficient node or agent memory to stage %d bytes on %s", required, dir)}
	}
	return nil
}
