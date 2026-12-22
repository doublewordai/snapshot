// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"archive/tar"
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ai-dynamo/snapshot/agent/internal/types"
)

type member struct {
	tar.Header
	body string
}

func regular(name, body string) member {
	return member{tar.Header{Name: name, Mode: 0o644, Typeflag: tar.TypeReg, Size: int64(len(body))}, body}
}

func testLayer(t *testing.T, files ...member) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, m := range files {
		require.NoError(t, tw.WriteHeader(&m.Header))
		_, err := tw.Write([]byte(m.body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func testTree(t *testing.T, layers ...[]byte) *image {
	t.Helper()
	img := &image{files: newFilesystem()}
	for i, raw := range layers {
		require.NoError(t, img.files.apply(bytes.NewReader(raw), i))
	}
	return img
}

func TestWhiteouts(t *testing.T) {
	lower := testLayer(t, regular("lib/file", "1"), regular("pkg/old", "2"), regular("pkg/sub/a", "3"))
	upper := testLayer(t, regular("pkg/new", "4"), regular("pkg/.wh..wh..opq", ""), regular(".wh.lib", ""))
	tree := testTree(t, lower, upper).files
	require.Contains(t, tree, "/pkg/new")
	require.Contains(t, tree, "/pkg")
	require.Len(t, tree, 3)
	for _, name := range []string{"../bad", "dir/../../bad", "/absolute", ".wh..."} {
		require.Error(t, newFilesystem().apply(bytes.NewReader(testLayer(t, regular(name, ""))), 0))
	}
}

func TestDependencyChanges(t *testing.T) {
	link := member{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "usr/lib"}
	alias := member{Name: "alias", Typeflag: tar.TypeLink, Linkname: "usr/lib/x.so"}
	file := regular("usr/lib/x.so", "v1")
	before := testTree(t, testLayer(t, link, file, alias))
	for _, tc := range []struct {
		name   string
		change func(*member)
	}{
		{"mode", func(m *member) { m.Mode = 0o755 }},
		{"owner", func(m *member) { m.Uid = 123 }},
		{"xattr", func(m *member) { m.PAXRecords = map[string]string{"SCHILY.xattr.user.test": "yes"} }},
		{"data", func(m *member) { m.body = "v2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := file
			tc.change(&changed)
			after := testTree(t, testLayer(t, link, changed, alias))
			got := compare(before, after, []string{"/lib/x.so"}, observations{startup: map[string]bool{"/alias": true}}, types.OverlayManifest{})
			require.Equal(t, "recapture", got.Recommendation)
			require.Equal(t, 1, got.ChangedStartup)
			require.Equal(t, 1, got.ChangedCRIU)
			require.Empty(t, got.Unresolved)
		})
	}
	// Replacing the original with identical bytes detaches the alias.
	after := testTree(t, testLayer(t, link, file, alias), testLayer(t, file))
	got := compare(before, after, []string{"/alias"}, observations{}, types.OverlayManifest{})
	require.Equal(t, 1, got.ChangedCRIU)
	require.Equal(t, 1, got.Unobserved)
	link.Linkname = "/opt/lib"
	got = compare(before, testTree(t, testLayer(t, link, file, alias)), []string{"/lib/x.so"}, observations{}, types.OverlayManifest{})
	require.Equal(t, "recapture", got.Recommendation)
	require.Equal(t, "/lib", got.Changes[0].Path)
}

func TestIncompleteEvidence(t *testing.T) {
	before := testTree(t, testLayer(t, regular("cache/module", "x"), regular("cache2/app", "1")))
	after := testTree(t, testLayer(t, regular("cache/module", "y"), regular("cache2/app", "1"), regular("new", "z")))
	got := compare(before, after, []string{"/cache/module", "/generated", "/cache2/app"}, observations{startup: map[string]bool{"/cache2/app": true}},
		types.OverlayManifest{BindMountDests: []string{"/cache"}})
	require.Equal(t, []string{"/cache/module", "/generated"}, got.Unresolved)
	require.Equal(t, 2, got.Unobserved)
	require.Equal(t, "review", got.Recommendation)
}
