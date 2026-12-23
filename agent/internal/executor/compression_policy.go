// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/agent/internal/types"
)

type compressionPlan string

const (
	rawPages    compressionPlan = "raw"
	inlineSmall compressionPlan = "inline-256KiB"
	inlineLarge compressionPlan = "inline-1MiB"
	afterResume compressionPlan = "after-resume"
)

func (p compressionPlan) apply(settings *types.CRIUSettings) {
	settings.Compress = p == inlineSmall || p == inlineLarge
	settings.CompressBlockSize = 0
	settings.DecompressThreads = 0 // CRIU sizes its worker pool on the restore node.
	switch p {
	case inlineSmall:
		settings.CompressBlockSize = 256 << 10
	case inlineLarge:
		settings.CompressBlockSize = 1 << 20
	}
}

type measurement struct {
	count uint64
	mean  float64
}

func (m *measurement) record(value float64) {
	if m.count > 0 {
		value = (3*m.mean + value) / 4
	}
	m.mean = value
	m.count++
}

type captureSample struct {
	capture measurement    // nanoseconds per logical CRIU byte
	stored  measurement    // stored page bytes per logical CRIU byte
	restore [2]measurement // store and node-cache restores use different paths
	last    uint64
}

type compressionHistory struct {
	mu        sync.Mutex
	clock     uint64
	workloads map[string]map[compressionPlan]captureSample
}

const (
	captureObservation = -1
	storeRestore       = 0
	cacheRestore       = 1
)

var nodeCompressionHistory compressionHistory

// Keep unrelated stores, GPU transfer paths and worker configurations apart.
// The digest can travel in the manifest without exporting workload or storage identifiers.
func compressionWorkload(req CheckpointRequest, state *types.CheckpointContainerSnapshot, cfg *types.AgentConfig, dir string, gpu bool) string {
	var fs, dest unix.Stat_t
	if unix.Stat(dir, &fs) != nil {
		return ""
	}
	if req.StoreID == "" && unix.Stat(cfg.Storage.BasePath, &dest) != nil {
		return ""
	}
	products := make([]string, 0, len(state.GPUs.Devices))
	for _, device := range state.GPUs.Devices {
		products = append(products, device.ProductName)
	}
	class := fmt.Sprintf("%q/%q/%q/%q/%d/%d/%t/%t/%q/%q/%q", req.NodeName, req.PodNamespace,
		req.ContainerName, req.StoreID, fs.Dev, dest.Dev, req.ResumeSource, gpu, products,
		req.Pod.CPULimit, req.Pod.MemoryLimit)
	workload := fmt.Sprintf("%q/%q", req.SnapshotName, state.ImageID)
	return fmt.Sprintf("%x.%x", sha256.Sum256([]byte(class)), sha256.Sum256([]byte(workload)))
}

func (h *compressionHistory) choose(key string, plans []compressionPlan) compressionPlan {
	h.mu.Lock()
	defer h.mu.Unlock()
	history := h.workloads[key]
	if len(history) == 0 {
		// Most snapshots are only created once. Start a new workload from
		// this node's comparable captures before it has its own history.
		class, _, _ := strings.Cut(key, ".")
		history = h.workloads[class]
	}
	best, oldest := plans[0], plans[0]
	var count uint64
	var restores [2]uint64
	comparable := [2]bool{true, true}
	for _, p := range plans {
		s := history[p]
		if s.capture.count == 0 {
			return p
		}
		count += s.capture.count
		for i, r := range s.restore {
			comparable[i] = comparable[i] && r.count > 0
			restores[i] += r.count
		}
		if s.last < history[oldest].last {
			oldest = p
		}
	}
	if count%16 == 0 {
		return oldest // recheck when workload or I/O conditions change
	}
	score := func(p compressionPlan) float64 {
		s := history[p]
		cost := s.capture.mean
		for i, r := range s.restore {
			if comparable[i] {
				cost += r.mean * float64(restores[i]) / float64(count)
			}
		}
		return cost
	}
	for _, p := range plans[1:] {
		if score(p) < score(best) {
			best = p
		}
	}
	// Small timing differences can be noise. Prefer fewer stored bytes
	// among plans within five percent of the fastest measured option.
	cutoff := score(best) * 1.05
	for _, p := range plans {
		if score(p) <= cutoff && history[p].stored.mean < history[best].stored.mean {
			best = p
		}
	}
	return best
}

func (h *compressionHistory) observe(key string, plan compressionPlan, elapsed time.Duration, bytes, stored uint64, source int) {
	if key == "" || elapsed <= 0 || bytes == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.workloads == nil {
		h.workloads = make(map[string]map[compressionPlan]captureSample)
	}
	class, _, ok := strings.Cut(key, ".")
	if ok {
		h.record(class, plan, elapsed, bytes, stored, source)
	}
	h.record(key, plan, elapsed, bytes, stored, source)
}

func (h *compressionHistory) record(key string, plan compressionPlan, elapsed time.Duration, bytes, stored uint64, source int) {
	profiles := h.workloads[key]
	if profiles == nil {
		if source >= 0 {
			return // foreign artifact or the agent has restarted
		}
		if len(h.workloads) >= 256 {
			var oldestKey string
			oldest := ^uint64(0)
			for k, entries := range h.workloads {
				var last uint64
				for _, e := range entries {
					last = max(last, e.last)
				}
				if last < oldest {
					oldest, oldestKey = last, k
				}
			}
			delete(h.workloads, oldestKey)
		}
		profiles = make(map[compressionPlan]captureSample)
		h.workloads[key] = profiles
	}
	s := profiles[plan]
	rate := float64(elapsed) / float64(bytes)
	if source >= 0 {
		if s.capture.count == 0 {
			return
		}
		s.restore[source].record(rate)
	} else {
		s.capture.record(rate)
		s.stored.record(float64(stored) / float64(bytes))
		h.clock++
		s.last = h.clock
	}
	profiles[plan] = s
}

func selectCompression(req CheckpointRequest, state *types.CheckpointContainerSnapshot, cfg *types.AgentConfig, dir string, gpu bool) (string, compressionPlan) {
	// A fixed control must not train the adaptive selector or start conversion.
	if req.ResumeSource && cfg.Checkpoint.SourceRawPages {
		return "", rawPages
	}
	if !cfg.CRIU.AutoCompress || req.SnapshotName == "" || cfg.CRIU.AutoDedup || cfg.CRIU.LazyPages {
		return "", ""
	}
	key := compressionWorkload(req, state, cfg, dir, gpu)
	if key == "" {
		return "", ""
	}
	plans := []compressionPlan{rawPages, inlineLarge, inlineSmall}
	if cfg.CRIU.Compress {
		plans[0], plans[1] = plans[1], plans[0]
	}
	if req.ResumeSource && memoryStaging(dir) {
		plans = append([]compressionPlan{afterResume}, plans...)
	}
	return key, nodeCompressionHistory.choose(key, plans)
}
