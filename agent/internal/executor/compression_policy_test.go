// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-dynamo/snapshot/agent/internal/types"

	"github.com/checkpoint-restore/go-criu/v8/crit"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/inventory"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/mm"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/pagemap"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestCompressionHistoryUsesComparableRestores(t *testing.T) {
	var h compressionHistory
	modes := []compressionPlan{rawPages, inlineLarge, inlineSmall}
	for i, p := range modes {
		require.Equal(t, p, h.choose("worker", modes))
		h.observe("worker", p, time.Duration(3-i)*time.Second, 4096, 4096, captureObservation)
	}
	require.Equal(t, inlineSmall, h.choose("worker", modes))
	h.observe("worker", inlineSmall, 20*time.Second, 4096, 0, storeRestore)
	require.Equal(t, inlineSmall, h.choose("worker", modes))
	h.observe("worker", inlineLarge, 4*time.Second, 4096, 0, storeRestore)
	h.observe("worker", rawPages, time.Second, 4096, 0, storeRestore)
	require.Equal(t, rawPages, h.choose("worker", modes))
	require.Equal(t, rawPages, h.choose("different-store", modes))
}

func TestCompressionHistoryLearnsAcrossFirstCaptures(t *testing.T) {
	var h compressionHistory
	plans := []compressionPlan{rawPages, inlineLarge}
	require.Equal(t, rawPages, h.choose("staging.first", plans))
	h.observe("staging.first", rawPages, time.Second, 8192, 8192, captureObservation)
	require.Equal(t, inlineLarge, h.choose("staging.second", plans))
	h.observe("staging.second", inlineLarge, time.Second, 8192, 2048, captureObservation)
	require.Equal(t, inlineLarge, h.choose("staging.third", plans))
	require.Equal(t, rawPages, h.choose("other-store.first", plans))
}

func TestCompressionSelectionAtCapture(t *testing.T) {
	dir := t.TempDir()
	cfg := &types.AgentConfig{}
	cfg.Storage.BasePath = dir
	req := CheckpointRequest{SnapshotName: "worker"}
	source := &types.CheckpointContainerSnapshot{}
	key, p := selectCompression(req, source, cfg, dir, false)
	require.Empty(t, key)
	require.Empty(t, p)
	cfg.CRIU.AutoCompress = true
	cfg.CRIU.Compress = true
	key, p = selectCompression(req, source, cfg, dir, false)
	require.NotEmpty(t, key)
	require.Equal(t, inlineLarge, p)
	resolved := cfg.CRIU
	p.apply(&resolved)
	require.True(t, resolved.Compress)
	require.EqualValues(t, 1<<20, resolved.CompressBlockSize)
	require.Zero(t, cfg.CRIU.CompressBlockSize)
	other, _ := selectCompression(req, source, cfg, dir, true)
	require.NotEqual(t, key, other)
	cfg.CRIU.AutoDedup = true
	key, p = selectCompression(req, source, cfg, dir, false)
	require.Empty(t, key)
	require.Empty(t, p)
}

func TestOfflinePageConversionRoundTrip(t *testing.T) {
	dir := t.TempDir()
	writeImage := func(name, magic string, messages ...proto.Message) {
		t.Helper()
		img := &crit.CriuImage{Magic: magic}
		for _, m := range messages {
			img.Entries = append(img.Entries, &crit.CriuEntry{Message: m})
		}
		f, err := os.Create(filepath.Join(dir, name))
		require.NoError(t, err)
		require.NoError(t, crit.New(nil, f, dir, false, false).Encode(img))
		require.NoError(t, f.Close())
	}
	page := os.Getpagesize()
	raw := bytes.Repeat([]byte("process memory.."), page)
	n := len(raw) / page
	writeImage("inventory.img", "INVENTORY", &inventory.InventoryEntry{ImgVersion: proto.Uint32(2)})
	writeImage("pagemap-1.img", "PAGEMAP", &pagemap.PagemapHead{PagesId: proto.Uint32(1)}, &pagemap.PagemapEntry{
		Vaddr: proto.Uint64(uint64(page)), CompatNrPages: proto.Uint32(uint32(n)), Flags: proto.Uint32(uint32(crit.PagemapPresent))})
	zero := proto.Uint64(0)
	writeImage("mm-1.img", "MM", &mm.MmEntry{MmStartCode: zero, MmEndCode: zero, MmStartData: zero, MmEndData: zero, MmStartStack: zero, MmStartBrk: zero, MmBrk: zero, MmArgStart: zero, MmArgEnd: zero, MmEnvStart: zero, MmEnvEnd: zero, ExeFileId: proto.Uint32(0)})
	path := filepath.Join(dir, "pages-1.img")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	stored, changed, err := convertStagedPages(t.Context(), dir, uint64(len(raw)), logr.Discard())
	require.NoError(t, err)
	require.True(t, changed)
	require.Less(t, stored, uint64(len(raw)))
	_, err = crit.DecompressCheckpoint(t.Context(), dir, crit.DecompressOptions{InPlace: true})
	require.NoError(t, err)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, got)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "pagemap-1.img"), []byte("truncated"), 0600))
	_, changed, err = convertStagedPages(t.Context(), dir, uint64(len(raw)), logr.Discard())
	require.NoError(t, err)
	require.False(t, changed)
	got, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, raw, got)
}

func TestRawPagesOnlyForContinuingSource(t *testing.T) {
	dir := t.TempDir()
	cfg := &types.AgentConfig{}
	cfg.Checkpoint.SourceRawPages = true
	cfg.Storage.BasePath = dir
	cfg.CRIU.Compress = true
	cfg.CRIU.AutoCompress = true
	state := &types.CheckpointContainerSnapshot{}
	request := CheckpointRequest{SnapshotName: "worker", ResumeSource: true}
	key, plan := selectCompression(request, state, cfg, dir, false)
	require.Empty(t, key)
	require.Equal(t, rawPages, plan)
	settings := cfg.CRIU
	plan.apply(&settings)
	require.False(t, settings.Compress)

	request.ResumeSource = false
	key, plan = selectCompression(request, state, cfg, dir, false)
	require.NotEmpty(t, key)
	require.Equal(t, inlineLarge, plan)
}
