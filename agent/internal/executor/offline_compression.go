// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"strconv"
	"strings"
	"time"

	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/pierrec/lz4/v4"
	"github.com/prometheus/procfs"

	"github.com/checkpoint-restore/go-criu/v8/crit"
	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
)

func memoryStaging(dir string) bool {
	var s unix.Statfs_t
	return unix.Statfs(dir, &s) == nil && s.Type == unix.TMPFS_MAGIC
}

// Transform private hard links in staging. go-criu installs replacement
// inodes. A cancelled or unsuccessful conversion leaves the original usable.
// Only a complete, smaller image set is installed, before broker publication.
func compressAfterResume(ctx context.Context, dir string, rawBytes uint64, log logr.Logger) (stored uint64, changed bool, err error) {
	stored = rawBytes
	var fs unix.Statfs_t
	// Allow for a second copy and metadata. Serialize these optional jobs in
	// each agent so competing conversions cannot both spend the same headroom.
	select {
	case offlineSlot <- struct{}{}:
		defer func() { <-offlineSlot }()
	default:
		return stored, false, nil
	}
	if rawBytes == 0 || unix.Statfs(dir, &fs) != nil || fs.Type != unix.TMPFS_MAGIC ||
		rawBytes > fs.Bavail*uint64(fs.Bsize)/2 || !offlineMemoryAvailable(rawBytes) {
		return stored, false, nil
	}
	// Leave most of the remaining deadline for publication. Timing out this
	// optional transform discards its private candidate and keeps the raw dump.
	budget := time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/4)
	}
	transform, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return convertStagedPages(transform, dir, rawBytes, log)
}

// Cheaply check whether the raw pages are worth reading a second time.
// Sample one page at each of 16 evenly spaced offsets across the payload,
// so a small, zero-heavy helper process does not dominate the estimate.
func worthwhilePages(files []string, total uint64) bool {
	page := os.Getpagesize()
	pages := total / uint64(page)
	if pages == 0 {
		return false
	}
	src := make([]byte, page)
	dst := make([]byte, lz4.CompressBlockBound(page))
	var compressor lz4.Compressor
	n := min(pages, uint64(16))
	var sampled, saved, base uint64
	for _, path := range files {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size()%int64(page) != 0 {
			return false
		}
		end := base + uint64(info.Size())/uint64(page)
		for sampled < n {
			index := (2*sampled + 1) * pages / (2 * n)
			if index >= end {
				break
			}
			f, err := os.Open(path)
			if err != nil {
				return false
			}
			_, err = f.ReadAt(src, int64(index-base)*int64(page))
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				return false
			}
			size, err := compressor.CompressBlock(src, dst)
			if err != nil {
				return false
			}
			if size > 0 && size < page*7/8 {
				saved += uint64(page - size)
			}
			sampled++
		}
		base = end
	}
	return sampled == n && saved >= n*uint64(page)/8
}

func convertStagedPages(ctx context.Context, dir string, rawBytes uint64, log logr.Logger) (stored uint64, changed bool, err error) {
	stored = rawBytes
	files, err := filepath.Glob(filepath.Join(dir, "pages-*.img"))
	if err != nil || !worthwhilePages(files, rawBytes) {
		return stored, false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return stored, false, nil
	}
	for _, entry := range entries {
		if entry.Name() == "parent" {
			return stored, false, nil // go-criu requires an independent full dump.
		}
	}
	candidate, err := os.MkdirTemp(dir, ".compress-")
	if err != nil {
		return stored, false, nil
	}
	defer func() {
		if cleanupErr := os.RemoveAll(candidate); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove compression staging directory: %w", cleanupErr))
		}
	}()
	var replace []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".img") || !(name == "inventory.img" || strings.HasPrefix(name, "mm-") || strings.HasPrefix(name, "pagemap-") || strings.HasPrefix(name, "pages-")) {
			continue
		}
		if !entry.Type().IsRegular() || os.Link(filepath.Join(dir, name), filepath.Join(candidate, name)) != nil {
			return stored, false, nil
		}
		if !strings.HasPrefix(name, "mm-") && name != "inventory.img" {
			replace = append(replace, name)
		}
	}
	result, err := crit.CompressCheckpoint(ctx, candidate, crit.CompressOptions{InPlace: true})
	if err != nil {
		log.Info("Keeping raw CRIU pages after offline compression", "error", err.Error())
		return stored, false, nil
	}
	if !result.Changed {
		return stored, false, nil
	}
	bytes, sizeErr := pagesImageBytes(candidate)
	if sizeErr != nil || bytes >= rawBytes {
		return stored, false, nil
	}
	if ctx.Err() != nil {
		return stored, false, nil
	}
	for _, name := range append(replace, "inventory.img") {
		if err := os.Rename(filepath.Join(candidate, name), filepath.Join(dir, name)); err != nil {
			// A mixed set must never be published. The caller aborts this transaction.
			return 0, false, fmt.Errorf("install compressed image %s: %w", name, err)
		}
	}
	return bytes, true, nil
}

var offlineSlot = make(chan struct{}, 1)

// tmpfs space alone says nothing about a pod's memory limit. Require spare
// physical memory and headroom under every visible cgroup v2 memory limit.
func offlineMemoryAvailable(bytes uint64) bool {
	proc, err := procfs.NewDefaultFS()
	if err != nil {
		return false
	}
	m, err := proc.Meminfo()
	if err != nil || m.MemAvailableBytes == nil || bytes > *m.MemAvailableBytes/2 {
		return false
	}
	group, err := snapshotruntime.ResolveCgroupRootFromHostPID(os.Getpid())
	if err != nil {
		return false
	}
	root := snapshotruntime.HostCgroupPath
	dir := filepath.Join(root, group)
	// A cgroup namespace may report "/" while the chart mounts the host
	// hierarchy. In that case the apparent root is not our own cgroup.
	pids, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil || !slices.Contains(strings.Fields(string(pids)), strconv.Itoa(os.Getpid())) {
		return false
	}
	for {
		limit, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if dir == root && errors.Is(err, os.ErrNotExist) {
			return true // the host cgroup root has no memory.max
		}
		if err != nil {
			return false
		}
		if strings.TrimSpace(string(limit)) != "max" {
			maxBytes, err := strconv.ParseUint(strings.TrimSpace(string(limit)), 10, 64)
			if err != nil {
				return false
			}
			now, err := os.ReadFile(filepath.Join(dir, "memory.current"))
			if err != nil {
				return false
			}
			used, err := strconv.ParseUint(strings.TrimSpace(string(now)), 10, 64)
			if err != nil || used >= maxBytes || bytes > (maxBytes-used)/2 {
				return false
			}
		}
		if dir == root {
			return true
		}
		dir = filepath.Dir(dir)
	}
}
