// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/pkg/archive/compression"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type image struct {
	manifest ocispec.Manifest
	config   struct {
		ocispec.Platform
		RootFS ocispec.RootFS `json:"rootfs"`
		// Include runtime extensions such as Docker's Healthcheck.
		Config map[string]any `json:"config"`
	}
	files filesystem
}

func parseDigest(s string) (digest.Digest, error) {
	d, err := digest.Parse(s)
	if err != nil || d.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("expected a full sha256 digest")
	}
	return d, nil
}

func blobPath(store string, d digest.Digest) (string, error) {
	if _, err := parseDigest(d.String()); err != nil {
		return "", err
	}
	return filepath.Join(store, "blobs", d.Algorithm().String(), d.Encoded()), nil
}

func readJSON(store string, d digest.Digest, size int64, dest any) error {
	name, err := blobPath(store, d)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if (size >= 0 && int64(len(raw)) != size) || digest.FromBytes(raw) != d {
		return fmt.Errorf("size or digest mismatch for %s", d)
	}
	return json.Unmarshal(raw, dest)
}

func readImage(store string, manifest digest.Digest) (*image, error) {
	return readImageContext(context.Background(), store, manifest)
}

func readImageContext(ctx context.Context, store string, manifest digest.Digest) (*image, error) {
	img := &image{files: newFilesystem()}
	if err := readJSON(store, manifest, -1, &img.manifest); err != nil {
		return nil, err
	}
	m := img.manifest
	if m.SchemaVersion != 2 || m.Config.Size <= 0 || m.Layers == nil || m.ArtifactType != "" {
		return nil, fmt.Errorf("%s is not a platform image manifest", manifest)
	}
	if err := readJSON(store, m.Config.Digest, m.Config.Size, &img.config); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	root := img.config.RootFS
	if img.config.OS != "linux" || img.config.Architecture == "" || root.Type != "layers" || len(root.DiffIDs) != len(m.Layers) {
		return nil, fmt.Errorf("expected a Linux platform and one diff ID per layer")
	}
	for i, layer := range m.Layers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := img.applyLayer(ctx, store, layer, root.DiffIDs[i], i); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("layer %d (%s): %w", i, layer.Digest, err)
		}
	}
	return img, nil
}

// CRI may report the config, the platform manifest, or its parent index.
// Only accept the latter when the local index actually contains the source.
func (img *image) checkSource(store string, source digest.Digest, imageID, arch string) error {
	if arch != "" && arch != img.config.Architecture {
		return fmt.Errorf("source architecture differs from snapshot")
	}
	id, err := parseDigest(imageID)
	if err != nil {
		return fmt.Errorf("snapshot has no usable image ID: %w", err)
	}
	if id == source || id == img.manifest.Config.Digest {
		return nil
	}
	var index ocispec.Index
	if err := readJSON(store, id, -1, &index); err != nil {
		return fmt.Errorf("snapshot image ID %s differs from source and config, cannot verify index: %w", id, err)
	}
	if index.SchemaVersion != 2 || arch == "" {
		return fmt.Errorf("cannot bind image index without a valid index and snapshot architecture")
	}
	var match digest.Digest
	for _, desc := range index.Manifests {
		if desc.Platform == nil {
			return fmt.Errorf("image index contains an entry without a platform")
		}
		if desc.Platform.OS == img.config.OS && desc.Platform.Architecture == arch {
			if match != "" && match != desc.Digest {
				return fmt.Errorf("ambiguous image index for %s/%s", img.config.OS, arch)
			}
			match = desc.Digest
		}
	}
	if match == source {
		return nil
	}
	return fmt.Errorf("snapshot image ID %s does not match source %s", id, source)
}

func (img *image) applyLayer(ctx context.Context, store string, desc ocispec.Descriptor, diffID digest.Digest, index int) error {
	name, err := blobPath(store, desc.Digest)
	if err != nil {
		return err
	}
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != desc.Size || desc.Size <= 0 {
		return fmt.Errorf("invalid blob or size mismatch")
	}
	compressed := digest.SHA256.Digester()
	stream, err := compression.DecompressStream(io.TeeReader(file, compressed.Hash()))
	if err != nil {
		return err
	}
	defer stream.Close()
	uncompressed := digest.SHA256.Digester()
	reader := io.TeeReader(stream, uncompressed.Hash())
	if err := img.files.apply(reader, index); err != nil {
		return err
	}
	// tar stops at the end marker. Include any padding and check the
	// compression trailer before accepting either digest.
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return err
	}
	if compressed.Digest() != desc.Digest || uncompressed.Digest() != diffID {
		return fmt.Errorf("layer digest or diff ID mismatch")
	}
	return nil
}
