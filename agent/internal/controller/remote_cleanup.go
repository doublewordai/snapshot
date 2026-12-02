// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ai-dynamo/snapshot/agent/pkg/artifact"
	"github.com/ai-dynamo/snapshot/api/podcontract"
	snapshotv1alpha1 "github.com/ai-dynamo/snapshot/api/v1alpha1"
)

// cleanupRemoteContent is serialized with capture by its content queue key.
// It never scans for orphans: missing authoritative metadata is not permission
// to erase node-local state. Both APIs must be available for explicit deletion.
func (w *NodeController) cleanupRemoteContent(ctx context.Context, content *snapshotv1alpha1.PodSnapshotContent) error {
	finalizer := snapshotv1alpha1.PodSnapshotContentArtifactCleanupFinalizer
	if !slices.Contains(content.Finalizers, finalizer) {
		return nil
	}
	if err := w.remote.validateMapping(ctx); err != nil {
		return err
	}
	for _, scope := range []struct {
		reader    client.Client
		namespace string
	}{
		{w.client, w.remote.config.Namespace}, {w.podClient(), w.remote.config.ProviderNamespace},
	} {
		pods := &corev1.PodList{}
		if err := scope.reader.List(ctx, pods, client.InNamespace(scope.namespace)); err != nil {
			return fmt.Errorf("list restore users before cleanup: %w", err)
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			terminal := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
			// The protection finalizer is a reference by itself: a restore that
			// passed preflight keeps reading its artifact even if its restore-from
			// annotation is later edited. Any protected Pod defers cleanup.
			if hasFinalizer(pod, restorePodFinalizer) ||
				(pod.Annotations[podcontract.RestoreFromAnnotation] == content.Spec.PodSnapshotRef.Name && !terminal) {
				return fmt.Errorf("artifact still referenced by pod %s/%s", pod.Namespace, pod.Name)
			}
		}
	}
	current := &snapshotv1alpha1.PodSnapshotContent{}
	if err := w.client.Get(ctx, client.ObjectKeyFromObject(content), current); err != nil {
		return err
	}
	if current.IsImported() || current.UID == "" || current.UID != content.UID || current.DeletionTimestamp == nil || current.Spec.Source.NodeName != w.metadataNodeName() {
		return fmt.Errorf("content deletion identity changed")
	}
	if err := validateRemoteContentStorage(current); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bytes, err := removeOwnedArtifact(w.config.Storage.BasePath, string(current.UID))
	if err != nil {
		return err
	}
	w.log.Info("Removed checkpoint artifact", "content_uid", current.UID, "snapshot", current.Spec.PodSnapshotRef.Name, "exclusive_allocated_bytes", bytes)
	before := current.DeepCopy()
	current.Finalizers = slices.DeleteFunc(current.Finalizers, func(value string) bool { return value == finalizer })
	return w.client.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func removeOwnedArtifact(basePath, uid string) (int64, error) {
	if _, err := artifact.ResolveContentRoot(basePath, uid); err != nil {
		return 0, err
	}
	rootPath, err := artifact.ResolveRoot(basePath)
	if err != nil {
		return 0, err
	}
	if err := artifact.ValidateDirectory(rootPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	info, err := root.Lstat(uid)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("artifact root is not an ordinary directory")
	}
	// Count allocated data blocks with one link. Shared inodes and sparse
	// holes cannot be charged as storage reclaimed by deleting this artifact.
	var bytes int64
	err = fs.WalkDir(root.FS(), uid, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink == 1 {
			bytes += st.Blocks * 512
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := root.RemoveAll(uid); err != nil {
		return 0, err
	}
	return bytes, nil
}
