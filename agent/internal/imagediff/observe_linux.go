// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imagediff

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

// ObserveOptions selects one phase of one isolated worker. Root must already
// expose the merged filesystem and the workload's snapshot-control volume.
type ObserveOptions struct {
	Root, Store, Source, Phase, Output string
}

type observer struct {
	image                    filesystem
	result                   profile
	dirs                     map[int]string
	markers, control, status int
	success, restored        bool
}

// Observe watches image directories and CRIU markers on the same inotify
// queue. It publishes a new file only after the requested phase completes.
func Observe(ctx context.Context, opts ObserveOptions, ready func()) error {
	if opts.Phase != accessprofile.PreCheckpoint && opts.Phase != accessprofile.PostRestore {
		return fmt.Errorf("expected phase %s or %s", accessprofile.PreCheckpoint, accessprofile.PostRestore)
	}
	if opts.Root == "" || opts.Store == "" || opts.Output == "" {
		return fmt.Errorf("root, store and output are required")
	}
	if _, err := os.Lstat(opts.Output); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("output path must be new: %s", opts.Output)
	}
	source, err := parseDigest(opts.Source)
	if err != nil {
		return err
	}
	// Verifying large images can take minutes. Pin both mounts first so
	// reuse of a PID in /proc/PID/root cannot redirect the observer.
	root, err := unix.Open(opts.Root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	control, err := accessprofile.OpenControl(fdPath(root))
	if err != nil {
		return fmt.Errorf("open snapshot control mount: %w", err)
	}
	defer control.Close()
	img, err := readImageContext(ctx, opts.Store, source)
	if err != nil {
		return err
	}
	o := &observer{
		image: img.files, dirs: make(map[int]string),
		result: profile{Format: profileFormat, Phase: opts.Phase, Run: rand.Text(), Source: opts.Source, Paths: make(map[string]*int)},
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return err
	}
	events := os.NewFile(uintptr(fd), "inotify")
	defer events.Close()
	if err := o.watchImage(ctx, fd, root); err != nil {
		return err
	}
	if opts.Phase == accessprofile.PostRestore {
		status, err := accessprofile.OpenStatus(fdPath(root))
		if err != nil {
			return fmt.Errorf("open restore status directory: %w", err)
		}
		defer status.Close()
		o.status, err = unix.InotifyAddWatch(fd, fdPath(int(status.Fd())), unix.IN_MOVED_TO|unix.IN_MOVE_SELF|unix.IN_DELETE_SELF)
		if err != nil {
			return err
		}
	}
	cleanup, err := o.arm(fd, int(control.Fd()))
	if err != nil {
		return err
	}
	defer cleanup()
	if ready != nil {
		ready()
	}
	stop := context.AfterFunc(ctx, func() { _ = events.Close() })
	defer stop()
	err = o.read(ctx, events)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	o.result.Complete = true
	return o.result.publish(opts.Output)
}

func fdPath(fd int) string { return fmt.Sprintf("/proc/self/fd/%d", fd) }

// Pin each directory while adding its watch. Never follow a symlink or
// traverse a bind mount into a volume, projected Secret or another root.
func (o *observer) watchImage(ctx context.Context, fd, root int) error {
	for name, item := range o.image {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.kind != tar.TypeDir || name == podcontract.SnapshotControlMountPath {
			continue
		}
		rel := strings.TrimPrefix(name, "/")
		if rel == "" {
			rel = "."
		}
		dir, err := unix.Openat2(root, rel, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
		})
		if errors.Is(err, unix.EXDEV) {
			continue
		}
		if err != nil {
			return fmt.Errorf("open image directory %s: %w", name, err)
		}
		wd, err := unix.InotifyAddWatch(fd, fdPath(dir), unix.IN_ONLYDIR|unix.IN_OPEN|unix.IN_ACCESS|unix.IN_DELETE_SELF|unix.IN_MOVE_SELF)
		_ = unix.Close(dir)
		if err != nil {
			return fmt.Errorf("watch image directory %s: %w", name, err)
		}
		if _, ok := o.dirs[wd]; ok {
			return fmt.Errorf("multiple paths for one watched directory")
		}
		o.dirs[wd] = name
	}
	return nil
}

// Publish the directory only after both watches exist. An already running
// or stale collector must never share a boundary with a new run.
func (o *observer) arm(fd, control int) (func(), error) {
	parent := fdPath(control)
	wd, err := unix.InotifyAddWatch(fd, parent, unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_DELETE_SELF)
	if err != nil {
		return nil, err
	}
	o.control = wd
	tmp, err := os.MkdirTemp(parent, ".image-profile-")
	if err != nil {
		return nil, err
	}
	dir, err := accessprofile.OpenDirectory(control, filepath.Base(tmp))
	if err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	wd, err = unix.InotifyAddWatch(fd, fdPath(int(dir.Fd())), unix.IN_CREATE|unix.IN_DELETE_SELF)
	if err != nil {
		_ = dir.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	o.markers = wd
	name := accessprofile.Directory(o.result.Phase)
	if err := unix.Renameat2(control, filepath.Base(tmp), control, name, unix.RENAME_NOREPLACE); err != nil {
		_ = dir.Close()
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("arm %s observer: %w", o.result.Phase, err)
	}
	return func() {
		// Keep the original handle. The workload can replace the visible
		// directory while we wait, including with another mount.
		defer dir.Close()
		for _, marker := range []string{accessprofile.BoundaryPrefix + o.result.SnapshotID, accessprofile.Success, accessprofile.Failed, accessprofile.Verified} {
			_ = unix.Unlinkat(int(dir.Fd()), marker, 0)
		}
		original, err := dir.Stat()
		current, statErr := os.Lstat(filepath.Join(parent, name))
		if err == nil && statErr == nil && os.SameFile(original, current) {
			_ = unix.Unlinkat(control, name, unix.AT_REMOVEDIR)
		}
	}, nil
}

func (o *observer) read(ctx context.Context, events *os.File) error {
	buf := make([]byte, 64*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := events.Read(buf)
		if err != nil {
			return err
		}
		for data := buf[:n]; len(data) > 0; {
			var event unix.InotifyEvent
			size, err := binary.Decode(data, binary.NativeEndian, &event)
			if err != nil || uint64(event.Len) > uint64(len(data)-size) {
				return fmt.Errorf("truncated inotify event")
			}
			end := size + int(event.Len)
			name := string(bytes.TrimRight(data[size:end], "\x00"))
			done, err := o.event(int(event.Wd), event.Mask, name)
			if err != nil || done {
				return err
			}
			data = data[end:]
		}
	}
}

func (o *observer) event(wd int, mask uint32, name string) (bool, error) {
	if mask&(unix.IN_Q_OVERFLOW|unix.IN_IGNORED|unix.IN_UNMOUNT|unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0 {
		return false, fmt.Errorf("incomplete image profile: event queue overflow or watch lost (mask %#x)", mask)
	}
	if wd == o.markers {
		return o.marker(name)
	}
	if wd == o.control {
		if mask&unix.IN_MOVED_FROM != 0 {
			if name == accessprofile.Directory(o.result.Phase) {
				return false, fmt.Errorf("observer directory moved")
			}
			return false, nil
		}
		return false, nil
	}
	if wd == o.status && o.result.Phase == accessprofile.PostRestore {
		switch name {
		case podcontract.ColdStartFile:
			return false, fmt.Errorf("cold start instead of restore")
		case podcontract.RestoreFailedFile:
			return false, fmt.Errorf("restore failed")
		case podcontract.RestoreCompleteFile:
			if !o.success {
				return false, fmt.Errorf("restore completed without a successful CRIU observation")
			}
			o.restored = true
		}
		return false, nil
	}
	// Ignore the source after post-dump, even if CRIU leaves it running.
	// Ignore restore preparation and CRIU reopening files before post-restore.
	pastBoundary := o.result.SnapshotID != ""
	if o.result.Phase == accessprofile.PreCheckpoint && pastBoundary ||
		o.result.Phase == accessprofile.PostRestore && !pastBoundary {
		return false, nil
	}
	dir, ok := o.dirs[wd]
	if !ok {
		return false, fmt.Errorf("unknown image watch")
	}
	if name == "" {
		return false, nil
	}
	full := path.Join(dir, name)
	item, ok := o.image[full]
	if !ok || item.layer < 0 {
		o.result.Unmatched++
		return false, nil
	}
	if _, seen := o.result.Paths[full[1:]]; !seen {
		layer := item.layer
		o.result.Paths[full[1:]] = &layer
	}
	return false, nil
}

func (o *observer) marker(name string) (bool, error) {
	if id, ok := strings.CutPrefix(name, accessprofile.BoundaryPrefix); ok {
		if _, err := parseDigest(id); err != nil || o.result.SnapshotID != "" {
			return false, fmt.Errorf("invalid or repeated CRIU boundary")
		}
		o.result.SnapshotID = id
		return false, nil
	}
	switch name {
	case accessprofile.Failed:
		return false, fmt.Errorf("checkpoint or restore attempt failed")
	case accessprofile.Success:
		if o.result.SnapshotID == "" || o.success {
			return false, fmt.Errorf("missing or repeated CRIU boundary")
		}
		o.success = true
		return o.result.Phase == accessprofile.PreCheckpoint, nil
	case accessprofile.Verified:
		if !o.restored {
			return false, fmt.Errorf("verification before restore completion")
		}
		return true, nil
	default:
		return false, fmt.Errorf("unexpected image profile marker")
	}
}

func (p *profile) publish(output string) error {
	tmp, err := os.CreateTemp(filepath.Dir(output), ".profile-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := json.NewEncoder(tmp).Encode(p); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(tmp.Name(), output)
}
