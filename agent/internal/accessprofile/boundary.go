// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package accessprofile marks CRIU boundaries for an external image access
// observer. The agent never waits for a reply from the observer.
package accessprofile

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"

	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/compat"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

const (
	EnabledEnv     = "SNAPSHOT_PROFILE_IMAGE_ACCESSES"
	PreCheckpoint  = "pre-checkpoint"
	PostRestore    = "post-restore"
	BoundaryPrefix = "boundary-"
	Success        = "success"
	Failed         = "failed"
	Verified       = "verified"
)

func Directory(phase string) string { return "image-profile-" + phase }

// SnapshotID identifies one capture, even if two snapshots of the same
// container use the same image. No Pod environment or arguments are exported.
func SnapshotID(m *types.CheckpointManifest) string {
	return digest.FromString(strings.Join([]string{
		m.Artifact.ContentUID, m.Artifact.ContainerName, m.CreatedAt.UTC().Format(time.RFC3339Nano),
		compat.ImageDigest(m.K8s.ImageID),
	}, "\x00")).String()
}

// OpenControl opens only the control mount inside this container. The root
// itself can be a /proc/PID/root handle. The Pod cannot redirect a lookup
// below it through symlinks.
func OpenControl(root string) (*os.File, error) {
	return openInRoot(root, podcontract.SnapshotControlMountPath)
}

// OpenStatus pins the restore proxy's status directory for this container.
func OpenStatus(root string) (*os.File, error) {
	return openInRoot(root, podcontract.StatusDirPath)
}

func openInRoot(root, path string) (*os.File, error) {
	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	fd, err := unix.Openat2(dir, strings.TrimPrefix(path, "/"), &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// Boundary pins an already armed observer directory before invoking CRIU.
// With profiling disabled there is no filesystem access or extra RPC.
type Boundary struct {
	dir *os.File
	id  string
	log logr.Logger
}

func Open(root, phase string, m *types.CheckpointManifest, log logr.Logger) *Boundary {
	if os.Getenv(EnabledEnv) != "1" {
		return nil
	}
	control, err := OpenControl(root)
	if err != nil {
		log.Error(err, "Cannot open image profile control directory")
		return nil
	}
	defer control.Close()
	dir, err := OpenDirectory(int(control.Fd()), Directory(phase))
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			log.Error(err, "Cannot open image profile observer")
		}
		return nil
	}
	return &Boundary{dir: dir, id: SnapshotID(m), log: log}
}

// OpenDirectory pins an observer directory on the same control volume.
func OpenDirectory(control int, name string) (*os.File, error) {
	fd, err := unix.Openat2(control, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Mark runs in the CRIU notification while tasks are stopped. The single
// create event shares an ordered inotify queue with image access events.
func (b *Boundary) Mark() {
	if b != nil {
		b.signal(BoundaryPrefix + b.id)
	}
}

// Finish distinguishes a successful CRIU call from a failed attempt that
// reached the notification. Losing an observation must never fail CRIU.
func (b *Boundary) Finish(success bool) {
	if b == nil {
		return
	}
	defer b.dir.Close()
	if success {
		b.signal(Success)
	} else {
		b.signal(Failed)
	}
}

func (b *Boundary) signal(name string) {
	if err := createMarker(b.dir, name); err != nil {
		b.log.Error(err, "Cannot signal image profile", "directory", b.dir.Name())
	}
}

// Verify ends the post-restore window after the caller has checked the
// worker's response. A stale or absent observer cannot be started by Verify.
func Verify(root string) error {
	control, err := OpenControl(root)
	if err != nil {
		return fmt.Errorf("open snapshot control mount: %w", err)
	}
	defer control.Close()
	dir, err := OpenDirectory(int(control.Fd()), Directory(PostRestore))
	if err != nil {
		return fmt.Errorf("open post-restore observer: %w", err)
	}
	defer dir.Close()
	// A premature marker would end the observer's run. Leave the window
	// open so a caller can retry after the restored worker is ready.
	success, err := snapshotruntime.ReadSentinelInDir(dir, Success)
	if err != nil {
		return err
	}
	if success == nil {
		return errors.New("CRIU restore has not succeeded")
	}
	status, err := OpenStatus(root)
	if err != nil {
		return err
	}
	defer status.Close()
	data, err := snapshotruntime.ReadSentinelInDir(status, podcontract.RestoreCompleteFile)
	if err != nil {
		return err
	}
	if _, err := podcontract.ParseRestoreComplete(data); err != nil {
		return fmt.Errorf("cannot verify restore: %w", err)
	}
	return createMarker(dir, Verified)
}

func createMarker(dir *os.File, name string) error {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	return unix.Close(fd)
}
