// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"archive/tar"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/checkpoint-restore/go-criu/v8/crit"
	criu_core "github.com/checkpoint-restore/go-criu/v8/crit/images/criu-core"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/fdinfo"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/fown"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/mnt"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/pstree"
	"github.com/checkpoint-restore/go-criu/v8/crit/images/regfile"
	criurpc "github.com/checkpoint-restore/go-criu/v8/rpc"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/ai-dynamo/snapshot/agent/internal/accessprofile"
	"github.com/ai-dynamo/snapshot/agent/internal/cuda"
	snapshotruntime "github.com/ai-dynamo/snapshot/agent/internal/runtime"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

const (
	overlayTestRootMount  = 100
	overlayTestCacheMount = 200
)

// Use the real go-criu client. The worker changes the upperdir as soon as
// the agent acknowledges post-dump, just as a released writer could.
func TestCaptureCheckpointReadsOverlayAtPostDump(t *testing.T) {
	if len(os.Args) >= 2 && os.Args[len(os.Args)-2] == "swrk" {
		serveOverlayDump(t)
		return
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("OVERLAY_TEST_BINARY", binary)
	worker := filepath.Join(t.TempDir(), "criu")
	require.NoError(t, os.WriteFile(worker, []byte(`#!/bin/sh
[ "$1" = swrk ] || exit 1
exec "$OVERLAY_TEST_BINARY" -test.run='^TestCaptureCheckpointReadsOverlayAtPostDump$' -- "$@"
`), 0o700))

	for _, tc := range []struct {
		name         string
		leaveRunning bool
		wantStep     Step
		wantErrs     []string
	}{
		{"serving", true, "", nil},
		{"missing notification", true, StepDumpCRIU, []string{"without the post-dump notification"}},
		{"unreadable image", true, StepCaptureOverlay, []string{"files.img"}},
		{"dump fails after unreadable image", true, StepDumpCRIU, []string{"CRIU dump failed", "files.img"}},
		{"terminating", false, "", nil},
		{"profile terminating", false, "", nil},
		{"profile serving", true, "", nil},
		{"profile overlay failure", false, StepCaptureOverlay, []string{"files.img"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("OVERLAY_TEST_CASE", tc.name)
			writeOverlayTestFile(t, "upper", "original", "as dumped")
			writeOverlayTestWhiteout(t, "upper", "removed")
			require.NoError(t, os.Mkdir("images", 0o700))
			opts := &criurpc.CriuOpts{LeaveRunning: proto.Bool(tc.leaveRunning)}
			data := &types.CheckpointManifest{Artifact: types.ArtifactManifest{ContentUID: "uid", ContainerName: "main"}}
			profiling := strings.HasPrefix(tc.name, "profile ")
			profileDir := filepath.Join("root", podcontract.SnapshotControlMountPath, accessprofile.Directory(accessprofile.PreCheckpoint))
			var profile *accessprofile.Boundary
			if profiling {
				t.Setenv(accessprofile.EnabledEnv, "1")
				require.NoError(t, os.MkdirAll(profileDir, 0o700))
				t.Setenv("OVERLAY_TEST_BOUNDARY", filepath.Join(profileDir, accessprofile.BoundaryPrefix+accessprofile.SnapshotID(data)))
				profile = accessprofile.Open("root", accessprofile.PreCheckpoint, data, logr.Discard())
				require.NotNil(t, profile)
				defer profile.Finish(false)
			}
			timings, err := captureCheckpoint(t.Context(), opts, &types.CRIUSettings{BinaryPath: worker, WorkDir: "/logs"}, data,
				&types.CheckpointContainerSnapshot{RootFS: "root", UpperDir: "upper"}, "images", &cuda.Source{}, logr.Discard(), profile, nil, CheckpointRequest{ResumeSource: tc.leaveRunning}, nil)
			if profiling {
				require.NoFileExists(t, filepath.Join(profileDir, accessprofile.Success), "still awaiting publication")
			}
			if tc.wantStep != "" {
				require.Error(t, err)
				require.Equal(t, tc.wantStep, StepOf(err))
				for _, want := range tc.wantErrs {
					require.ErrorContains(t, err, want)
				}
				if tc.leaveRunning && tc.name != "missing notification" {
					require.FileExists(t, "upper/resumed")
				}
				require.NoFileExists(t, "images/rootfs-diff.tar")
				return
			}
			require.NoError(t, err)
			assert.Positive(t, timings.OverlayCaptureDuration)
			assert.Positive(t, timings.CRIUDumpDuration)
			members := overlayTestArchiveMembers(t, "images/rootfs-diff.tar")
			assert.Contains(t, members, "./original")
			assert.NotContains(t, members, "./logs/restore-0123456789.log")
			assert.Contains(t, members, "./logs/restore.log")
			assert.Contains(t, data.Overlay.Exclusions.Exclusions, "/logs/restore-0123456789.log")
			assert.NotContains(t, members, "./resumed")
			assert.NotContains(t, members, "./removed")
			deleted, err := os.ReadFile("images/deleted-files.json")
			require.NoError(t, err)
			assert.JSONEq(t, `["removed"]`, string(deleted))
		})
	}
}

func serveOverlayDump(t *testing.T) {
	t.Helper()
	fd, err := strconv.Atoi(os.Args[len(os.Args)-1])
	require.NoError(t, err)
	socket := os.NewFile(uintptr(fd), "swrk")
	defer socket.Close()
	read := func() *criurpc.CriuReq {
		buf := make([]byte, 4096)
		n, err := socket.Read(buf)
		require.NoError(t, err)
		req := new(criurpc.CriuReq)
		require.NoError(t, req.UnmarshalVT(buf[:n]))
		return req
	}
	send := func(resp *criurpc.CriuResp) {
		buf, err := resp.MarshalVT()
		require.NoError(t, err)
		_, err = socket.Write(buf)
		require.NoError(t, err)
	}
	req := read()
	require.Equal(t, criurpc.CriuReqType_DUMP, req.GetType())
	// The kept log exists only during the dump. A scan before post-dump
	// or after the source resumes would miss it.
	writeOverlayTestFile(t, "upper", "logs/restore-0123456789.log", "kept")
	writeOverlayTestFile(t, "upper", "logs/restore.log", "ordinary")
	boundary := os.Getenv("OVERLAY_TEST_BOUNDARY")
	if boundary != "" {
		require.True(t, req.Opts.GetNotifyScripts())
		require.NoFileExists(t, boundary)
	} else if !req.Opts.GetLeaveRunning() {
		require.False(t, req.Opts.GetNotifyScripts())
	}
	writeOverlayTestDump(t, "images", newOverlayTestRegFile(1, "/original", overlayTestRootMount))
	scenario := os.Getenv("OVERLAY_TEST_CASE")
	if scenario == "unreadable image" || scenario == "dump fails after unreadable image" || scenario == "profile overlay failure" {
		require.NoError(t, os.Remove("images/files.img"))
	}
	if req.Opts.GetNotifyScripts() && scenario != "missing notification" {
		send(&criurpc.CriuResp{Type: criurpc.CriuReqType_NOTIFY.Enum(), Success: proto.Bool(true),
			Notify: &criurpc.CriuNotify{Script: proto.String("post-dump")}})
		require.True(t, read().GetNotifySuccess())
		if boundary != "" {
			require.FileExists(t, boundary, "profile window must close before the source resumes")
		}
	}
	if req.Opts.GetLeaveRunning() {
		require.NoError(t, os.Remove("upper/logs/restore-0123456789.log"))
		require.NoError(t, os.Rename("upper/original", "upper/resumed"))
		require.NoError(t, os.Rename("upper/removed", "upper/later"))
	}
	// CRIU reports a failure such as a DUMP_FINISH plugin error only after
	// post-dump.
	send(&criurpc.CriuResp{Type: criurpc.CriuReqType_DUMP.Enum(),
		Success: proto.Bool(scenario != "dump fails after unreadable image")})
}

// A dump that restore cannot decode fails the capture, so captureCheckpoint
// returns before the PageBroker commit and checkpoint aborts the transaction.
func TestCaptureOverlayFailsWhenTheDumpCannotBeRead(t *testing.T) {
	upperDir := t.TempDir()
	checkpointDir := t.TempDir()
	writeOverlayTestFile(t, upperDir, "root/kept.txt", "kept")
	writeOverlayTestDump(t, checkpointDir)
	require.NoError(t, os.WriteFile(filepath.Join(checkpointDir, "files.img"), []byte("not a CRIU image"), 0o600))

	err := captureOverlay(upperDir, types.OverlayManifest{}, checkpointDir, logr.Discard())
	require.ErrorContains(t, err, "read the files the dump references")
	require.ErrorContains(t, err, "files.img")
	assert.NoFileExists(t, filepath.Join(checkpointDir, "rootfs-diff.tar"))
}

func TestCaptureOverlayFailsWhenDeletionsCannotBeRecorded(t *testing.T) {
	upper, images := t.TempDir(), t.TempDir()
	writeOverlayTestDump(t, images)
	writeOverlayTestWhiteout(t, upper, "removed")
	writeOverlayTestFile(t, images, "deleted-files.json/occupied", "")
	err := captureOverlay(upper, types.OverlayManifest{}, images, logr.Discard())
	require.ErrorIs(t, err, snapshotruntime.ErrIncompleteOverlay)
	require.ErrorContains(t, err, "record deleted files")
}

func TestOverlayCannotPublishAfterArchiveRunsOutOfSpace(t *testing.T) {
	upper, images, bin := t.TempDir(), t.TempDir(), t.TempDir()
	writeOverlayTestDump(t, images)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tar"), []byte("#!/bin/sh\necho 'tar: write error: Disk quota exceeded' >&2\nexit 2\n"), 0700))
	t.Setenv("PATH", bin)
	err := captureOverlay(upper, types.OverlayManifest{}, images, logr.Discard())
	require.ErrorIs(t, withDumpDirectory(err, images), unix.EDQUOT)
	assert.NoFileExists(t, filepath.Join(images, "rootfs-diff.tar"))
}

// A file open on a tmpfs at /cache keeps a different upperdir file at the same
// path out of the archive: restore reopens it through the tmpfs, not the rootfs.
func TestCaptureOverlayKeepsOnlyRootMountFiles(t *testing.T) {
	upperDir := t.TempDir()
	checkpointDir := t.TempDir()
	writeOverlayTestFile(t, upperDir, "cache/model.bin", "hidden by the tmpfs")
	writeOverlayTestFile(t, upperDir, "root/.triton/cache/K/cuda_utils.so", "mapped")
	writeOverlayTestDump(t, checkpointDir,
		newOverlayTestRegFile(1, "/cache/model.bin", overlayTestCacheMount),
		newOverlayTestRegFile(2, "/root/.triton/cache/K/cuda_utils.so", overlayTestRootMount),
	)

	err := captureOverlay(upperDir, types.OverlayManifest{
		Exclusions: types.OverlaySettings{Exclusions: []string{"/cache", "*/.triton/cache"}},
	}, checkpointDir, logr.Discard())
	require.NoError(t, err)

	members := overlayTestArchiveMembers(t, filepath.Join(checkpointDir, "rootfs-diff.tar"))
	assert.Contains(t, members, "./root/.triton/cache/K/cuda_utils.so")
	assert.NotContains(t, members, "./cache/model.bin")
}

// A rootfs diff that may lack a referenced upperdir file fails the capture,
// because restore would fail reopening that file.
func TestCaptureOverlayFailsWhenAReferencedFileMayBeMissing(t *testing.T) {
	upperDir := t.TempDir()
	checkpointDir := t.TempDir()
	writeOverlayTestFile(t, upperDir, "root/.triton/cache/K/cuda_utils.so", "mapped")
	writeOverlayTestDump(t, checkpointDir,
		newOverlayTestRegFile(1, "/root/.triton/cache/K/cuda_utils.so", overlayTestRootMount))
	// A non-empty directory at the archive's final path fails the publish.
	writeOverlayTestFile(t, checkpointDir, "rootfs-diff.tar/occupied", "")

	err := captureOverlay(upperDir, types.OverlayManifest{}, checkpointDir, logr.Discard())
	require.ErrorIs(t, err, snapshotruntime.ErrIncompleteOverlay)
}

// Other rootfs diff failures stay best-effort when the image provides every
// referenced file.
func TestCaptureOverlayLogsFailuresThatLoseNoReferencedFile(t *testing.T) {
	upperDir := t.TempDir()
	checkpointDir := t.TempDir()
	writeOverlayTestFile(t, upperDir, "root/other.txt", "not referenced")
	writeOverlayTestDump(t, checkpointDir,
		newOverlayTestRegFile(1, "/usr/lib/x86_64-linux-gnu/libc.so.6", overlayTestRootMount))
	writeOverlayTestFile(t, checkpointDir, "rootfs-diff.tar/occupied", "")

	require.NoError(t, captureOverlay(upperDir, types.OverlayManifest{}, checkpointDir, logr.Discard()))
}

// A full volume during the rootfs diff write fails the capture and names the
// volume, with or without a referenced upperdir file, so the checkpoint is not
// published without its file changes.
func TestCaptureOverlayFailsWhenTheVolumeIsFull(t *testing.T) {
	for name, referenced := range map[string]string{
		"no referenced upperdir file": "/usr/lib/x86_64-linux-gnu/libc.so.6",
		"referenced upperdir file":    "/root/other.txt",
	} {
		t.Run(name, func(t *testing.T) {
			upperDir := t.TempDir()
			checkpointDir := t.TempDir()
			writeOverlayTestFile(t, upperDir, "root/other.txt", "changed")
			writeOverlayTestDump(t, checkpointDir, newOverlayTestRegFile(1, referenced, overlayTestRootMount))
			// A tar that reports a full volume, as GNU tar does on ENOSPC.
			bin := t.TempDir()
			script := "#!/bin/sh\necho 'tar: write error: No space left on device' >&2\nexit 2\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "tar"), []byte(script), 0o755))
			t.Setenv("PATH", bin)

			err := captureOverlay(upperDir, types.OverlayManifest{}, checkpointDir, logr.Discard())
			var full *DumpSpaceError
			require.ErrorAs(t, err, &full)
			assert.Equal(t, checkpointDir, full.Dir)
			assert.NoFileExists(t, filepath.Join(checkpointDir, "rootfs-diff.tar"))
		})
	}
}

// writeOverlayTestDump writes the images criu.ReadReferencedPaths reads: the
// root task, PID 1, is in mount namespace 13, whose root mount has a tmpfs at
// /cache.
func writeOverlayTestDump(t *testing.T, dir string, files ...*fdinfo.FileEntry) {
	t.Helper()
	zero := proto.Uint32(0)
	writeOverlayTestImage(t, dir, "pstree.img", "PSTREE",
		&pstree.PstreeEntry{Pid: proto.Uint32(1), Ppid: zero, Pgid: proto.Uint32(1), Sid: proto.Uint32(1)})
	writeOverlayTestImage(t, dir, "ids-1.img", "IDS",
		&criu_core.TaskKobjIdsEntry{VmId: zero, FilesId: zero, FsId: zero, SighandId: zero, MntNsId: proto.Uint32(13)})
	mount := func(id, parent uint32, mountpoint string) proto.Message {
		return &mnt.MntEntry{
			Fstype: zero, MntId: proto.Uint32(id), RootDev: zero, ParentMntId: proto.Uint32(parent), Flags: zero,
			Root: proto.String("/"), Mountpoint: proto.String(mountpoint), Source: proto.String("none"), Options: proto.String(""),
		}
	}
	writeOverlayTestImage(t, dir, "mountpoints-13.img", "MNTS",
		mount(overlayTestRootMount, 50, "/"), mount(overlayTestCacheMount, overlayTestRootMount, "/cache"))
	entries := make([]proto.Message, len(files))
	for i, file := range files {
		entries[i] = file
	}
	writeOverlayTestImage(t, dir, "files.img", "FILES", entries...)
}

func writeOverlayTestImage(t *testing.T, dir, name, magic string, entries ...proto.Message) {
	t.Helper()
	file, err := os.Create(filepath.Join(dir, name))
	require.NoError(t, err)
	image := &crit.CriuImage{Magic: magic}
	for _, entry := range entries {
		image.Entries = append(image.Entries, &crit.CriuEntry{Message: entry})
	}
	require.NoError(t, crit.New(nil, file, "", false, false).Encode(image))
	require.NoError(t, file.Close())
}

func newOverlayTestRegFile(id uint32, name string, mountID int32) *fdinfo.FileEntry {
	zero := proto.Uint32(0)
	return &fdinfo.FileEntry{
		Type: fdinfo.FdTypes_REG.Enum(),
		Id:   proto.Uint32(id),
		Reg: &regfile.RegFileEntry{
			Id:    proto.Uint32(id),
			Flags: zero,
			Pos:   proto.Uint64(0),
			Fown:  &fown.FownEntry{Uid: zero, Euid: zero, Signum: zero, PidType: zero, Pid: zero},
			Name:  proto.String(name),
			MntId: proto.Int32(mountID),
		},
	}
}

func writeOverlayTestFile(t *testing.T, dir, rel, data string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
}

// writeOverlayTestWhiteout creates the 0:0 character device OverlayFS uses to
// mark a deletion. Linux 5.8 and newer let an unprivileged user create one.
func writeOverlayTestWhiteout(t *testing.T, dir, rel string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	err := unix.Mknod(path, unix.S_IFCHR, 0)
	if errors.Is(err, unix.EPERM) {
		t.Skip("cannot create an OverlayFS whiteout device")
	}
	require.NoError(t, err)
}

func overlayTestArchiveMembers(t *testing.T, path string) []string {
	t.Helper()
	archive, err := os.Open(path)
	require.NoError(t, err)
	defer archive.Close()
	reader := tar.NewReader(archive)
	var members []string
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return members
		}
		require.NoError(t, err)
		members = append(members, header.Name)
	}
}
