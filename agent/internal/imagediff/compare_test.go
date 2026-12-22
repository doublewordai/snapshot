// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/checkpoint-restore/go-criu/v8/crit"
	criu_core "github.com/checkpoint-restore/go-criu/v8/crit/images/criu-core"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/fdinfo"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/fown"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/mnt"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/pstree"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/regfile"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/ai-dynamo/snapshot/agent/internal/types"
)

// Exercise the same manifest and binary CRIU readers used by the agent.
func testSnapshot(t *testing.T, source string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, types.WriteManifest(dir, &types.CheckpointManifest{
		Artifact: types.ArtifactManifest{ContentUID: "uid", ContainerName: "worker"},
		K8s:      types.SourcePodManifest{ImageID: "docker-pullable://example.org/worker@" + source},
	}))
	write := func(name, magic string, msg proto.Message) {
		t.Helper()
		file, err := os.Create(filepath.Join(dir, name))
		require.NoError(t, err)
		img := &crit.CriuImage{Magic: magic, Entries: []*crit.CriuEntry{{Message: msg}}}
		require.NoError(t, crit.New(nil, file, "", false, false).Encode(img))
		require.NoError(t, file.Close())
	}
	zero, one := proto.Uint32(0), proto.Uint32(1)
	write("pstree.img", "PSTREE", &pstree.PstreeEntry{Pid: one, Ppid: zero, Pgid: one, Sid: one})
	write("ids-1.img", "IDS", &criu_core.TaskKobjIdsEntry{VmId: zero, FilesId: zero, FsId: zero, SighandId: zero, MntNsId: one})
	write("mountpoints-1.img", "MNTS", &mnt.MntEntry{
		Fstype: zero, MntId: one, RootDev: zero, ParentMntId: zero, Flags: zero, Root: proto.String("/"),
		Mountpoint: proto.String("/"), Source: proto.String("none"), Options: proto.String(""),
	})
	write("files.img", "FILES", &fdinfo.FileEntry{Type: fdinfo.FdTypes_REG.Enum(), Id: one, Reg: &regfile.RegFileEntry{
		Id: one, Flags: zero, Pos: proto.Uint64(0), MntId: proto.Int32(1), Name: proto.String("/lib/app.so"),
		Fown: &fown.FownEntry{Uid: zero, Euid: zero, Signum: zero, PidType: zero, Pid: zero},
	}})
	return dir
}

func testBlob(t *testing.T, store string, data any) ocispec.Descriptor {
	t.Helper()
	raw, ok := data.([]byte)
	if !ok {
		var err error
		raw, err = json.Marshal(data)
		require.NoError(t, err)
	}
	d := digest.FromBytes(raw)
	file, err := blobPath(store, d)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	return ocispec.Descriptor{Digest: d, Size: int64(len(raw))}
}

func testImage(t *testing.T, store string, layer []byte, compress bool, env ...string) string {
	t.Helper()
	config := ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer)}},
		Config:   ocispec.ImageConfig{Env: env},
	}
	mediaType := ocispec.MediaTypeImageLayer
	if compress {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		_, err := w.Write(layer)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		layer = buf.Bytes()
		mediaType = ocispec.MediaTypeImageLayerGzip
	}
	desc := testBlob(t, store, layer)
	desc.MediaType = mediaType
	return testBlob(t, store, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		Config: testBlob(t, store, config), Layers: []ocispec.Descriptor{desc},
	}).Digest.String()
}

func testProfile(t *testing.T, source, run string, paths map[string]int) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"source": source, "run": run, "workload": digest.FromString("worker"), "launch": digest.FromString("launch"),
		"tool": digest.FromString("tool"), "complete": true, "paths": paths,
	})
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "profile.json")
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	return file
}

func TestCompare(t *testing.T) {
	store, targetStore := t.TempDir(), t.TempDir()
	original := testLayer(t, regular("lib/app.so", "v1"), regular("app/main.py", "x"), regular("app/keep", ""), regular("readme", "a"))
	source := testImage(t, store, original, true)
	opts := Options{
		Source: source, Store: store, Snapshot: testSnapshot(t, source), TargetStore: targetStore,
		Profiles: []string{testProfile(t, source, "a", map[string]int{"lib/app.so": 0}),
			testProfile(t, source, "b", map[string]int{"app/main.py": 0})},
	}
	opts.Target = testImage(t, targetStore, testLayer(t, regular("lib/app.so", "v2"), regular("app/keep", ""), regular("readme", "b")), false)
	got, err := Compare(opts)
	require.NoError(t, err)
	require.Equal(t, &Report{
		ContentUID: "uid", Container: "worker", Source: source, Target: opts.Target, Recommendation: "recapture",
		Profiles: 2, CRIUPaths: 1, StartupPaths: 2, Changed: 3, ChangedCRIU: 1, ChangedStartup: 2, Unobserved: 1,
		Changes: []Change{
			{Path: "/app/main.py", Kind: "removed", Startup: true},
			{Path: "/lib/app.so", Kind: "modified", CRIU: true, Startup: true},
			{Path: "/readme", Kind: "modified"},
		},
	}, got)
	opts.Target = testImage(t, targetStore, original, false)
	got, err = Compare(opts)
	require.NoError(t, err)
	require.NotEqual(t, source, opts.Target)
	require.Equal(t, "reuse-candidate", got.Recommendation)
	require.Empty(t, got.Changes)

	opts.Target = testImage(t, targetStore, original, false, "FLAG=new")
	got, err = Compare(opts)
	require.NoError(t, err)
	require.True(t, got.ConfigChanged)
	require.Equal(t, "recapture", got.Recommendation)
	out, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(out), "FLAG=")

	opts.Target = testImage(t, targetStore, original, false)
	opts.Profiles = nil
	got, err = Compare(opts)
	require.NoError(t, err)
	require.Equal(t, "review", got.Recommendation)
	opts.Snapshot = testSnapshot(t, opts.Target)
	_, err = Compare(opts)
	require.ErrorContains(t, err, "snapshot image ID")
}

func TestProfileBinding(t *testing.T) {
	store := t.TempDir()
	source := testImage(t, store, testLayer(t, regular("a", "x")), false)
	img, err := readImage(store, digest.Digest(source))
	require.NoError(t, err)
	first := testProfile(t, source, "1", map[string]int{"a": 0})
	for _, next := range []string{first, testProfile(t, source, "2", map[string]int{"a": 1}),
		testProfile(t, source, "2", map[string]int{"../a": 0}), testProfile(t, source, "2", nil),
		testProfile(t, digest.FromString("another").String(), "2", map[string]int{"a": 0})} {
		_, err = img.startupPaths(source, []string{first, next})
		require.Error(t, err)
	}
	file, err := blobPath(store, img.manifest.Layers[0].Digest)
	require.NoError(t, err)
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	raw[512]++
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	_, err = readImage(store, digest.Digest(source))
	require.ErrorContains(t, err, "digest")
}

func TestSourceBinding(t *testing.T) {
	store := t.TempDir()
	source := digest.Digest(testImage(t, store, testLayer(t, regular("a", "x")), false))
	img, err := readImage(store, source)
	require.NoError(t, err)
	require.NoError(t, img.checkSource(store, source, img.manifest.Config.Digest.String(), "amd64"))
	require.Error(t, img.checkSource(store, source, source.String(), "arm64"))
	require.Error(t, img.checkSource(store, source, "", "amd64"))
	index := ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []ocispec.Descriptor{
			{Digest: source, Platform: &img.config.Platform},
			{Digest: digest.FromString("arm"), Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"}},
		},
	}
	parent := testBlob(t, store, index).Digest.String()
	require.NoError(t, img.checkSource(store, source, parent, "amd64"))
	require.Error(t, img.checkSource(store, source, parent, ""))
	index.Manifests[1].Platform = &img.config.Platform
	ambiguous := testBlob(t, store, index).Digest.String()
	require.ErrorContains(t, img.checkSource(store, source, ambiguous, "amd64"), "ambiguous")
}

func TestIndependentEvidence(t *testing.T) {
	before := testTree(t, testLayer(t, regular("app", "1"), regular("lib", "1")))
	for _, tc := range []struct {
		name           string
		update         member
		recommendation string
		criu, startup  int
	}{
		{"startup only", regular("app", "2"), "recapture", 0, 1},
		{"CRIU only", regular("lib", "2"), "recapture", 1, 0},
		{"unobserved addition", regular("plugin", "2"), "review", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after := testTree(t, testLayer(t, regular("app", "1"), regular("lib", "1")), testLayer(t, tc.update))
			got := compare(before, after, []string{"/lib"}, map[string]bool{"/app": true}, types.OverlayManifest{})
			require.Equal(t, tc.recommendation, got.Recommendation)
			require.Equal(t, tc.criu, got.ChangedCRIU)
			require.Equal(t, tc.startup, got.ChangedStartup)
			require.Equal(t, 1, got.Changed)
		})
	}
}
