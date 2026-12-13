// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/go-logr/logr"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/agent/internal/nsmount"
	"github.com/ai-dynamo/snapshot/agent/internal/types"
)

const (
	rootfsDiffFilename   = "rootfs-diff.tar"
	deletedFilesFilename = "deleted-files.json"
	opaqueDirsFilename   = "opaque-dirs.json"
)

// GetRootFS returns the container's root filesystem path via /host/proc.
func GetRootFS(pid int) (string, error) {
	rootPath := fmt.Sprintf("%s/%d/root", HostProcPath, pid)
	if _, err := os.Stat(rootPath); err != nil {
		return "", fmt.Errorf("rootfs not accessible at %s: %w", rootPath, err)
	}
	return rootPath, nil
}

// GetOverlayUpperDir extracts the overlay upperdir from mountinfo.
func GetOverlayUpperDir(pid int) (string, error) {
	mountInfo, err := ReadMountInfo(pid)
	if err != nil {
		return "", fmt.Errorf("failed to parse mountinfo: %w", err)
	}

	for _, mount := range mountInfo {
		if mount.MountPoint != "/" || mount.FSType != "overlay" {
			continue
		}

		for _, opt := range strings.Split(mount.VFSOptions, ",") {
			if strings.HasPrefix(opt, "upperdir=") {
				return strings.TrimPrefix(opt, "upperdir="), nil
			}
		}
	}

	return "", fmt.Errorf("overlay upperdir not found for pid %d", pid)
}

// RootfsDiffOptions selects what CaptureRootfsDiff archives from the upperdir.
type RootfsDiffOptions struct {
	// Exclusions are tar patterns left out of the archive.
	Exclusions types.OverlaySettings
	// BindMountDests are the container's bind mount destinations, left out of
	// the archive.
	BindMountDests []string
	// Keep lists container paths, such as criu.ReadReferencedPaths returns,
	// that are archived even when an exclusion matches them.
	Keep []string
}

// RootfsDiff describes a captured rootfs diff.
type RootfsDiff struct {
	// Path is the published archive.
	Path string
	// Kept lists the Keep paths that the exclusions left out and that were
	// appended to the archive.
	Kept []string
	// KeptBytes is the total size of the regular files in Kept.
	KeptBytes int64
}

// ErrIncompleteOverlay marks failures that can lose a deletion or a file
// referenced by CRIU. The agent must not publish such a checkpoint.
var ErrIncompleteOverlay = errors.New("incomplete rootfs diff")

// CaptureRootfsDiff archives the upperdir and saves its whiteouts in
// deleted-files.json and its opaque directories in opaque-dirs.json.
// Whiteout markers are never part of the archive.
//
// Files and directories in opts.Keep that are in the upperdir are kept even
// when they match an exclusion. Keep paths missing from the upperdir, or that
// would be reached through a symlink there, are skipped. Once a Keep path is
// found in the upperdir or cannot be inspected, any failure wraps
// ErrIncompleteOverlay.
//
// The archive is written to a temporary file first and renamed atomically on
// success, so a partial or failed capture never leaves a corrupt archive at the
// final path.
func CaptureRootfsDiff(upperDir, checkpointDir string, opts RootfsDiffOptions) (RootfsDiff, error) {
	if upperDir == "" {
		return RootfsDiff{}, fmt.Errorf("upperdir is empty")
	}
	keep, err := upperDirEntries(upperDir, opts.Keep)
	if err != nil {
		return RootfsDiff{}, fmt.Errorf("%w: %w", ErrIncompleteOverlay, err)
	}
	deletions, err := findOverlayDeletions(upperDir)
	if err != nil {
		return RootfsDiff{}, fmt.Errorf("%w: find deletions: %w", ErrIncompleteOverlay, err)
	}
	for _, whiteout := range deletions.whiteouts {
		delete(keep, whiteout)
	}
	if err := writeOverlayList(checkpointDir, deletedFilesFilename, deletions.whiteouts); err != nil {
		return RootfsDiff{}, fmt.Errorf("%w: record deleted files: %w", ErrIncompleteOverlay, err)
	}
	if err := writeOverlayList(checkpointDir, opaqueDirsFilename, deletions.opaque); err != nil {
		return RootfsDiff{}, fmt.Errorf("%w: record opaque directories: %w", ErrIncompleteOverlay, err)
	}
	diff, err := writeRootfsDiff(upperDir, checkpointDir, opts, keep, deletions.whiteouts)
	if err != nil && (len(keep) > 0 || len(deletions.opaque) > 0) {
		return RootfsDiff{}, fmt.Errorf("%w: %w", ErrIncompleteOverlay, err)
	}
	return diff, err
}

// writeRootfsDiff archives the upperdir with the exclusions in opts, appends
// the keep entries the exclusions left out, and publishes the archive in
// checkpointDir.
func writeRootfsDiff(upperDir, checkpointDir string, opts RootfsDiffOptions, keep map[string]int64, markers []string) (RootfsDiff, error) {
	rootfsDiffPath := filepath.Join(checkpointDir, rootfsDiffFilename)

	tmpFile, err := os.CreateTemp(checkpointDir, rootfsDiffFilename+".*.tmp")
	if err != nil {
		return RootfsDiff{}, fmt.Errorf("failed to create temporary rootfs diff: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return RootfsDiff{}, fmt.Errorf("failed to close temporary rootfs diff: %w", err)
	}
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	args, excludes := captureTarArgs(upperDir, tmpPath, opts, markers)
	cmd := exec.Command("tar", args...)
	cmd.Stdin = excludes
	output, err := cmd.CombinedOutput()
	if err != nil {
		return RootfsDiff{}, fmt.Errorf("tar failed: %w (output: %s)", err, string(output))
	}

	diff := RootfsDiff{Path: rootfsDiffPath}
	if len(keep) > 0 {
		archived, err := archiveMembers(tmpPath)
		if err != nil {
			return RootfsDiff{}, err
		}
		members, appended := unarchivedMembers(slices.Sorted(maps.Keys(keep)), archived)
		if len(members) > 0 {
			cmd := exec.Command("tar", appendTarArgs(upperDir, tmpPath)...)
			cmd.Stdin = strings.NewReader(strings.Join(members, "\x00") + "\x00")
			if output, err := cmd.CombinedOutput(); err != nil {
				return RootfsDiff{}, fmt.Errorf("tar append of kept files failed: %w (output: %s)", err, string(output))
			}
		}
		for _, rel := range appended {
			diff.Kept = append(diff.Kept, "/"+rel)
			diff.KeptBytes += keep[rel]
		}
	}

	info, err := os.Stat(tmpPath)
	if err != nil {
		return RootfsDiff{}, fmt.Errorf("failed to stat temporary rootfs diff: %w", err)
	}
	if info.Size() == 0 {
		return RootfsDiff{}, fmt.Errorf("tar produced empty rootfs diff")
	}

	if err := os.Rename(tmpPath, rootfsDiffPath); err != nil {
		return RootfsDiff{}, fmt.Errorf("failed to publish rootfs diff: %w", err)
	}
	tmpPath = ""

	return diff, nil
}

// captureTarArgs builds the archive-creation arguments for a rootfs diff.
//
// trusted.* is excluded because the archive is cut from the overlay upperdir:
// it carries trusted.overlay.opaque markers, and re-applying one to the
// restored container hides the base-image content under it.
func captureTarArgs(upperDir, outPath string, opts RootfsDiffOptions, markers []string) ([]string, io.Reader) {
	args := []string{"--xattrs", "--xattrs-exclude=trusted.*"}
	for _, excl := range buildExclusions(opts.Exclusions) {
		args = append(args, "--exclude="+excl)
	}
	for _, dest := range opts.BindMountDests {
		args = append(args, "--exclude=."+dest)
	}
	// A native whiteout occupies the deleted name.
	excludeArgs, excludes := literalExcludes(markers)
	args = append(args, excludeArgs...)
	return append(args, "-C", upperDir, "-cf", outPath, "."), excludes
}

// literalExcludes returns tar arguments, and the stdin they read, that leave
// out each of names, relative to the archive root, and everything under it.
// The names match literally, so they must follow every other --exclude. Most
// are read from stdin, which keeps long lists off the command line. A name
// that tar's line splitting or trailing whitespace removal would change is
// passed as an argument instead.
func literalExcludes(names []string) ([]string, io.Reader) {
	if len(names) == 0 {
		return nil, nil
	}
	args := []string{"--anchored", "--no-wildcards"}
	var lines strings.Builder
	for _, name := range names {
		if strings.Contains(name, "\n") || strings.TrimSpace(name) != name {
			args = append(args, "--exclude=./"+name)
		} else {
			lines.WriteString("./" + name + "\n")
		}
	}
	if lines.Len() == 0 {
		return args, nil
	}
	return append(args, "--exclude-from=-"), strings.NewReader(lines.String())
}

// appendTarArgs builds the arguments that append the NUL-separated members
// read from stdin to an archive captureTarArgs created, with the same xattr
// handling and without descending into directories.
func appendTarArgs(upperDir, outPath string) []string {
	return []string{
		"--xattrs", "--xattrs-exclude=trusted.*", "--no-recursion",
		"-C", upperDir, "-rf", outPath, "--null", "--verbatim-files-from", "-T", "-",
	}
}

// upperDirEntries returns the paths that are regular files or directories in
// the upperdir, relative to it, with the size of each regular file. A path is
// skipped when an upperdir ancestor is not a directory, so archiving it by name
// never resolves through a symlink. Any error other than a missing path is
// returned rather than read as absence.
func upperDirEntries(upperDir string, paths []string) (map[string]int64, error) {
	entries := make(map[string]int64)
	for _, p := range paths {
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) || p == "/" {
			continue
		}
		rel := strings.TrimPrefix(p, "/")
		info, err := lstatUnderDirectories(upperDir, rel)
		if err != nil {
			return nil, err
		}
		if info == nil {
			continue
		}
		switch {
		case info.Mode().IsRegular():
			entries[rel] = info.Size()
		case info.IsDir():
			entries[rel] = 0
		}
	}
	return entries, nil
}

// lstatUnderDirectories returns the Lstat result for rel in dir, or nil when rel
// is missing or one of its ancestors is not a directory.
func lstatUnderDirectories(dir, rel string) (os.FileInfo, error) {
	current := dir
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("inspect /%s in the upperdir: %w", rel, err)
		}
		if i == len(parts)-1 {
			return info, nil
		}
		if !info.IsDir() {
			return nil, nil
		}
	}
	return nil, nil
}

// archiveMembers returns the member names of the tar archive at path, without
// their "./" prefix or a trailing slash. Names come from the headers, so any
// byte a name holds survives.
func archiveMembers(path string) (map[string]struct{}, error) {
	archive, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open rootfs diff: %w", err)
	}
	defer archive.Close()
	// tar.Reader seeks over member data in an *os.File instead of reading it.
	reader := tar.NewReader(archive)
	members := make(map[string]struct{})
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return members, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read rootfs diff members: %w", err)
		}
		members[strings.TrimSuffix(strings.TrimPrefix(header.Name, "./"), "/")] = struct{}{}
	}
}

// unarchivedMembers returns the members to append so every kept path is in the
// archive: each kept path the archive lacks, preceded by its ancestors the
// archive lacks. Ancestors are archived too so newly created directories can
// retain their modes and owners. appended holds the kept paths among them.
func unarchivedMembers(kept []string, archived map[string]struct{}) (members, appended []string) {
	queued := maps.Clone(archived)
	for _, rel := range kept {
		parts := strings.Split(rel, "/")
		for i := range parts {
			name := strings.Join(parts[:i+1], "/")
			if _, ok := queued[name]; ok {
				continue
			}
			queued[name] = struct{}{}
			members = append(members, "./"+name)
			if name == rel {
				appended = append(appended, rel)
			}
		}
	}
	return members, appended
}

// buildExclusions merges exclusion lists and normalizes paths for tar --exclude patterns.
func buildExclusions(s types.OverlaySettings) []string {
	exclusions := append([]string(nil), s.Exclusions...)
	for i, p := range exclusions {
		if strings.HasPrefix(p, "*") {
			continue
		}
		p = strings.TrimPrefix(p, ".")
		p = strings.TrimPrefix(p, "/")
		exclusions[i] = "./" + p
	}
	return exclusions
}

// Always write opaque-dirs.json, even when empty. Its presence distinguishes
// native deletion lists from older checkpoints that guessed from .wh. names.
func writeOverlayList(checkpointDir, filename string, names []string) error {
	path := filepath.Join(checkpointDir, filename)
	if filename == deletedFilesFilename && len(names) == 0 {
		// A repeat of the dump can reuse the staging directory.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if names == nil {
		names = []string{}
	}
	data, err := json.Marshal(names)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// readOverlayList reads a list writeOverlayList saved. A missing list is empty.
func readOverlayList(checkpointPath, filename string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(checkpointPath, filename))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filename, err)
	}
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filename, err)
	}
	if names == nil {
		return nil, fmt.Errorf("expected a list in %s", filename)
	}
	return names, nil
}

// restoreTarCmd builds the extraction command for a rootfs diff.
//
// The bundled tar runs under the bundled loader, named explicitly so the
// kernel never consults its PT_INTERP and resolves libc from the placeholder.
// See the bundle layout comment in internal/nsmount for why that is necessary
// and why the loader's glibc is kept out of lib/.
//
// bundleDir must be absolute. There is deliberately no PATH fallback: resolving
// "tar" inside the placeholder would find the placeholder's own tar, which is
// the failure this function exists to prevent.
func restoreTarCmd(bundleDir string, args ...string) (*exec.Cmd, error) {
	if !filepath.IsAbs(bundleDir) {
		return nil, fmt.Errorf("bundle dir must be an absolute path, got %q", bundleDir)
	}
	libcDir := filepath.Join(bundleDir, nsmount.BundleLibcDir)
	argv := append([]string{
		"--library-path", libcDir + ":" + filepath.Join(bundleDir, nsmount.BundleLibDir),
		filepath.Join(bundleDir, nsmount.BundleTar),
	}, args...)
	return exec.Command(filepath.Join(libcDir, nsmount.BundleLoader), argv...), nil
}

// ApplyOverlay restores only the container root mount. A non-recursive
// clone exposes the underlying image without any of the placeholder's
// mounted volumes, checkpoint files or injected binaries. Writes still
// reach the same writable layer. Closing the fd releases the detached mount.
//
// The clone shares its dentries with the root mount, so the kernel still
// refuses to replace or remove a file that is mounted on in this namespace.
// Mount points are left alone instead: anything at or under one is hidden
// from the restored processes. A runtime hook can mount over a file it
// created in the upperdir without the OCI spec recording the mount.
func ApplyOverlay(checkpointPath, targetRoot, bundleDir string, log logr.Logger) error {
	mountPoints, err := mountPointsUnder(targetRoot)
	if err != nil {
		return err
	}
	fd, err := unix.OpenTree(unix.AT_FDCWD, targetRoot, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("clone restore root mount: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	root := fmt.Sprintf("/proc/self/fd/%d", fd)
	return ApplyRootfsDiff(checkpointPath, root, mountPoints, bundleDir, log)
}

// mountPointsUnder returns the mount points of this mount namespace below
// root, relative to it.
func mountPointsUnder(root string) ([]string, error) {
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return nil, fmt.Errorf("read restore mount points: %w", err)
	}
	var mountPoints []string
	for _, m := range mounts {
		rel, err := filepath.Rel(root, m.Mountpoint)
		if err == nil && rel != "." && filepath.IsLocal(rel) {
			mountPoints = append(mountPoints, rel)
		}
	}
	slices.Sort(mountPoints)
	return slices.Compact(mountPoints), nil
}

// Older agents archived native whiteouts as devices and derived their
// deletion list from ordinary .wh. files. Only trust the archive in that
// case. The old tar command omitted trusted.* xattrs, so an opaque marker
// that was not saved cannot be recovered.
func legacyDeletions(archive *os.File, size int64) (overlayDeletions, error) {
	var result overlayDeletions
	reader := tar.NewReader(io.NewSectionReader(archive, 0, size))
	for {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return result, nil
		}
		if err != nil {
			return result, fmt.Errorf("read legacy rootfs diff: %w", err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if name == "" || name == "." {
			continue
		}
		switch h.Typeflag {
		case tar.TypeChar:
			if h.Devmajor == 0 && h.Devminor == 0 {
				result.whiteouts = append(result.whiteouts, name)
			}
		case tar.TypeReg:
			if _, ok := archivedOverlayXattr(h, "whiteout"); ok && h.Size == 0 {
				result.whiteouts = append(result.whiteouts, name)
			}
		case tar.TypeDir:
			if value, _ := archivedOverlayXattr(h, "opaque"); value == "y" {
				result.opaque = append(result.opaque, name)
			}
		}
	}
}

func archivedOverlayXattr(h *tar.Header, key string) (string, bool) {
	value, ok := h.PAXRecords["SCHILY.xattr.trusted.overlay."+key]
	if !ok {
		value, ok = h.PAXRecords["SCHILY.xattr.user.overlay."+key]
	}
	return value, ok
}

// ApplyRootfsDiff extracts the archive on the destination filesystem. Tar
// must see even the members hidden by mounts: one can carry the only copy
// of the data for a visible hard link. Rename the visible entries into
// place without copying their contents a second time.
func ApplyRootfsDiff(checkpointPath, targetRoot string, mountPoints []string, bundleDir string, log logr.Logger) (retErr error) {
	var deletions overlayDeletions
	opaque, err := readOverlayList(checkpointPath, opaqueDirsFilename)
	if err != nil {
		return err
	}
	if opaque != nil {
		deletions.opaque = opaque
		deletions.whiteouts, err = readOverlayList(checkpointPath, deletedFilesFilename)
		if err != nil {
			return err
		}
	}

	archive, err := os.Open(filepath.Join(checkpointPath, rootfsDiffFilename))
	var size int64
	if err == nil {
		defer archive.Close()
		info, err := archive.Stat()
		if err != nil {
			return fmt.Errorf("failed to stat rootfs diff: %w", err)
		}
		size = info.Size()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to open rootfs diff: %w", err)
	}
	if size == 0 {
		if len(opaque) > 0 {
			return errors.New("missing rootfs diff for opaque directories")
		}
		return deletions.apply(targetRoot, mountPoints, log)
	}

	prefetchRootfsDiff(archive, size)
	var markers []string
	if opaque == nil {
		log.Info("Reading deletions from an older archive. Recapture if the workload removed and recreated image directories")
		deletions, err = legacyDeletions(archive, size)
		if err != nil {
			return err
		}
		markers = deletions.whiteouts
	}
	log.Info("Applying rootfs diff", "target", targetRoot, "bytes", size, "mountPoints", len(mountPoints))
	stage, err := os.MkdirTemp(targetRoot, ".snapshot-rootfs-")
	if err != nil {
		return fmt.Errorf("stage rootfs diff: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(stage); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("clean up rootfs diff: %w", err))
		}
	}()
	if err := extractRootfsDiff(archive, stage, markers, bundleDir); err != nil {
		return err
	}
	if err := deletions.apply(targetRoot, mountPoints, log); err != nil {
		return err
	}
	root, err := os.OpenRoot(targetRoot)
	if err != nil {
		return fmt.Errorf("open restore root: %w", err)
	}
	defer root.Close()
	return mergeRootfs(root, filepath.Base(stage), ".", mountPoints, deletions.opaque)
}

func extractRootfsDiff(archive *os.File, stage string, markers []string, bundleDir string) error {
	dir, err := os.Open(stage)
	if err != nil {
		return err
	}
	defer dir.Close()

	// Keep the staging root private. Restore numeric ownership and file
	// capabilities without importing SELinux labels or overlay markers.
	excludeArgs, excludes := literalExcludes(markers)
	args := append([]string{
		"--xattrs", "--xattrs-include=user.*", "--xattrs-include=security.capability",
		"--xattrs-exclude=user.overlay.*", "--numeric-owner", "--no-overwrite-dir", "--blocking-factor=2048",
	}, excludeArgs...)
	// Pass the same archive we inspected. ReadAt and the section reader
	// leave the file offset at zero. ExtraFiles starts at descriptor 3.
	cmd, err := restoreTarCmd(bundleDir, append(args, "-C", "/proc/self/fd/3", "-xf", "/proc/self/fd/4")...)
	if err != nil {
		return err
	}
	cmd.Stdin = excludes
	cmd.ExtraFiles = []*os.File{dir, archive}
	output := NewProcessOutput(os.Stderr, filepath.Join(bundleDir, nsmount.BundleTar)+":")
	output.Attach(cmd)
	if err := cmd.Run(); err != nil {
		return WithDetail(fmt.Errorf("tar extract failed: %w", err), output.Detail())
	}
	return nil
}

// Move complete subtrees whenever possible. Descend only where both
// directories exist so unrelated image files and mount points survive.
func mergeRootfs(root *os.Root, stage, parent string, mountPoints, opaque []string) error {
	dir, err := root.Open(filepath.Join(stage, parent))
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := filepath.Join(parent, entry.Name())
		if name == stage {
			return fmt.Errorf("archive conflicts with staging directory %q", stage)
		}
		if underMountPoint(name, mountPoints) {
			continue
		}
		dst, err := root.Lstat(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if dst != nil && dst.IsDir() && entry.IsDir() {
			if err := mergeRootfs(root, stage, name, mountPoints, opaque); err != nil {
				return err
			}
			// Only an opaque directory with a mount below it survives
			// deletion. Keep its inode but restore its owner and mode.
			if slices.Contains(opaque, name) {
				if err := restoreDirectoryMode(root, filepath.Join(stage, name), name); err != nil {
					return err
				}
			}
			continue
		}
		if dst != nil && dst.IsDir() != entry.IsDir() {
			if holdsMountPoint(name, mountPoints) {
				return fmt.Errorf("cannot replace %q containing a mount point", name)
			}
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		}
		if err := root.Rename(filepath.Join(stage, name), name); err != nil {
			return err
		}
	}
	return nil
}

func restoreDirectoryMode(root *os.Root, source, target string) error {
	info, err := root.Stat(source)
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if err := root.Chown(target, int(stat.Uid), int(stat.Gid)); err != nil {
		return err
	}
	return root.Chmod(target, info.Mode())
}

// On NFS, four 4 MiB readers bring a cold 3.4 GB archive in as fast as tar
// extracts it from the page cache.
const (
	prefetchReaders    = 4
	prefetchChunkBytes = 4 << 20
)

// prefetchRootfsDiff reads f in the background and discards the data, so that
// it is cached by the time tar reads it. The readers stop at the end of the
// file or once f is closed.
func prefetchRootfsDiff(f *os.File, size int64) {
	var next atomic.Int64
	for range prefetchReaders {
		go func() {
			buf := make([]byte, prefetchChunkBytes)
			for {
				off := next.Add(prefetchChunkBytes) - prefetchChunkBytes
				if off >= size {
					return
				}
				if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
					return
				}
			}
		}()
	}
}

func (d overlayDeletions) apply(targetRoot string, mountPoints []string, log logr.Logger) error {
	if len(d.whiteouts) == 0 && len(d.opaque) == 0 {
		return nil
	}
	root, err := os.OpenRoot(targetRoot)
	if err != nil {
		return fmt.Errorf("open restore root: %w", err)
	}
	defer root.Close()
	skipped := 0
	remove := func(names []string) (int, error) {
		count := 0
		for _, name := range names {
			if !fs.ValidPath(name) || name == "." {
				log.V(1).Info("Skipping invalid deleted file entry", "entry", name)
				continue
			}
			if underMountPoint(name, mountPoints) {
				skipped++
				continue
			}
			if err := removeOutsideMounts(root, name, mountPoints); err != nil {
				return count, fmt.Errorf("remove deleted file %q: %w", name, err)
			}
			count++
		}
		return count, nil
	}
	emptied, err := remove(d.opaque)
	if err != nil {
		return err
	}
	removed, err := remove(d.whiteouts)
	if err != nil {
		return err
	}
	log.Info("Deleted files applied", "count", removed, "opaqueDirs", emptied, "underMountPoints", skipped)
	return nil
}

// underMountPoint reports whether name is one of mountPoints or below one.
func underMountPoint(name string, mountPoints []string) bool {
	return slices.ContainsFunc(mountPoints, func(mountPoint string) bool {
		return name == mountPoint || strings.HasPrefix(name, mountPoint+"/")
	})
}

func holdsMountPoint(name string, mountPoints []string) bool {
	return slices.ContainsFunc(mountPoints, func(mountPoint string) bool {
		return strings.HasPrefix(mountPoint, name+"/")
	})
}

// Remove the opaque directory itself so the archive supplies its ownership
// and mode. A directory that holds a mount point keeps the path to it.
func removeOutsideMounts(root *os.Root, name string, mountPoints []string) error {
	if !holdsMountPoint(name, mountPoints) {
		return root.RemoveAll(name)
	}
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a directory above a mount point at %q", name)
	}
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	children, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return err
	}
	for _, child := range children {
		child = filepath.Join(name, child)
		if underMountPoint(child, mountPoints) {
			continue
		}
		if err := removeOutsideMounts(root, child, mountPoints); err != nil {
			return err
		}
	}
	return nil
}

// overlayDeletions describes what the upperdir hides from the image.
type overlayDeletions struct {
	// whiteouts name the image paths to remove on restore. Each whiteout
	// occupies the name it deletes and is left out of the archive.
	whiteouts []string
	opaque    []string // directories whose image contents to remove on restore
}

// findOverlayDeletions finds the whiteouts and opaque directories of a kernel
// OverlayFS upperdir. OverlayFS never marks a deletion with a .wh. file, so
// such a file is ordinary workload data.
func findOverlayDeletions(upperDir string) (overlayDeletions, error) {
	var result overlayDeletions
	err := filepath.Walk(upperDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || path == upperDir {
			return err
		}
		var deleted bool
		if info.IsDir() {
			deleted, err = isOverlayOpaque(path)
		} else {
			deleted, err = isOverlayWhiteout(path, info)
		}
		if err != nil || !deleted {
			return err
		}
		rel, err := filepath.Rel(upperDir, path)
		if err != nil {
			return err
		}
		// JSON replaces invalid UTF-8. Never delete a different path.
		if !fs.ValidPath(rel) {
			return fmt.Errorf("deleted path %q is not valid UTF-8, which the deletion list cannot record", rel)
		}
		if info.IsDir() {
			result.opaque = append(result.opaque, rel)
		} else {
			result.whiteouts = append(result.whiteouts, rel)
		}
		return nil
	})
	return result, err
}

// OverlayFS uses a 0:0 character device or an empty regular file with a
// whiteout xattr.
func isOverlayWhiteout(path string, info os.FileInfo) (bool, error) {
	if info.Mode()&os.ModeCharDevice != 0 {
		return info.Sys().(*syscall.Stat_t).Rdev == 0, nil
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return false, nil
	}
	_, found, err := overlayXattr(path, "whiteout")
	return found, err
}

// isOverlayOpaque reports whether an upperdir directory hides the image
// directory below it. The value "x" instead marks a directory that only
// holds xattr whiteouts.
func isOverlayOpaque(path string) (bool, error) {
	value, _, err := overlayXattr(path, "opaque")
	return value == "y", err
}

// overlayXattr reads an OverlayFS xattr such as "opaque". The userxattr mount
// option moves these from the trusted to the user namespace.
func overlayXattr(path, name string) (string, bool, error) {
	var buf [8]byte
	for _, namespace := range []string{"trusted.overlay.", "user.overlay."} {
		n, err := unix.Lgetxattr(path, namespace+name, buf[:])
		switch {
		case err == nil:
			return string(buf[:n]), true, nil
		case errors.Is(err, unix.ERANGE):
			return "", true, nil // longer than any value checked here
		case !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP):
			return "", false, fmt.Errorf("read %s%s of %q: %w", namespace, name, path, err)
		}
	}
	return "", false, nil
}
