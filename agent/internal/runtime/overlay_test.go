// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/agent/internal/nsmount"

	"github.com/ai-dynamo/snapshot/agent/internal/types"
	"github.com/ai-dynamo/snapshot/api/podcontract"
)

// testBundle lays out a bundle with the real directory structure, a shim in
// place of the ELF loader, and the host tar as the bundled tar. The shim drops
// the loader's own flags and execs the rest, so tests exercise the argv
// restoreTarCmd actually builds against a real extraction, without needing to
// ship a glibc.
func testBundle(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	libcDir := filepath.Join(dir, nsmount.BundleLibcDir)
	if err := os.MkdirAll(libcDir, 0o755); err != nil {
		t.Fatalf("create bundle libc dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, nsmount.BundleLibDir), 0o755); err != nil {
		t.Fatalf("create bundle lib dir: %v", err)
	}

	shim := "#!/bin/sh\n[ \"$1\" = \"--library-path\" ] && shift 2\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(libcDir, nsmount.BundleLoader), []byte(shim), 0o755); err != nil {
		t.Fatalf("write loader shim: %v", err)
	}

	hostTar, err := exec.LookPath("tar")
	if err != nil {
		t.Skipf("tar not available: %v", err)
	}
	if err := os.Symlink(hostTar, filepath.Join(dir, nsmount.BundleTar)); err != nil {
		t.Fatalf("link bundle tar: %v", err)
	}
	return dir
}

func TestRestoreTarCmd(t *testing.T) {
	t.Run("invokes the bundled tar through the bundled loader", func(t *testing.T) {
		cmd, err := restoreTarCmd("/tmp/snapshot-binaries", "-xf", "/tmp/diff.tar")
		if err != nil {
			t.Fatalf("restoreTarCmd: %v", err)
		}

		wantLoader := "/tmp/snapshot-binaries/libc/" + nsmount.BundleLoader
		if cmd.Path != wantLoader {
			t.Fatalf("exec path = %q, want the bundled loader %q", cmd.Path, wantLoader)
		}
		want := []string{
			wantLoader,
			"--library-path", "/tmp/snapshot-binaries/libc:/tmp/snapshot-binaries/lib",
			"/tmp/snapshot-binaries/tar",
			"-xf", "/tmp/diff.tar",
		}
		if !slices.Equal(cmd.Args, want) {
			t.Fatalf("argv = %q, want %q", cmd.Args, want)
		}
	})

	t.Run("bundle libc precedes bundle lib on the library path", func(t *testing.T) {
		// lib/ holds the agent's non-glibc closure; libc/ must win so the
		// loader and libc stay the matched pair glibc requires.
		cmd, err := restoreTarCmd("/bundle")
		if err != nil {
			t.Fatalf("restoreTarCmd: %v", err)
		}
		i := slices.Index(cmd.Args, "--library-path")
		if i < 0 || i+1 >= len(cmd.Args) {
			t.Fatalf("no --library-path in argv %q", cmd.Args)
		}
		if got, want := cmd.Args[i+1], "/bundle/libc:/bundle/lib"; got != want {
			t.Fatalf("library path = %q, want %q", got, want)
		}
	})

	t.Run("a non-absolute bundle dir is rejected", func(t *testing.T) {
		// Falling back to a PATH lookup here would find the placeholder's own
		// tar, which is the failure the bundled loader exists to prevent.
		for _, bundleDir := range []string{"", "snapshot-binaries", "./rel"} {
			if _, err := restoreTarCmd(bundleDir, "--version"); err == nil {
				t.Fatalf("restoreTarCmd(%q) should fail", bundleDir)
			}
		}
	})
}

func TestCaptureTarArgs(t *testing.T) {
	args, _ := captureTarArgs("/upper", "/out.tar", RootfsDiffOptions{
		Exclusions:     types.OverlaySettings{Exclusions: []string{"/var/log"}},
		BindMountDests: []string{"/data"},
	}, nil)

	// Load-bearing, not cosmetic — see captureTarArgs.
	if !slices.Contains(args, "--xattrs-exclude=trusted.*") {
		t.Fatalf("args %q must exclude the trusted.* xattr namespace", args)
	}
	if !slices.Contains(args, "--xattrs") {
		t.Fatalf("args %q must archive xattrs", args)
	}
	for _, want := range []string{"--exclude=./var/log", "--exclude=./data"} {
		if !slices.Contains(args, want) {
			t.Fatalf("args %q missing %q", args, want)
		}
	}
	if got, want := args[len(args)-5:], []string{"-C", "/upper", "-cf", "/out.tar", "."}; !slices.Equal(got, want) {
		t.Fatalf("trailing args = %q, want %q", got, want)
	}
}

func TestBuildExclusions(t *testing.T) {
	tests := []struct {
		name     string
		settings types.OverlaySettings
		want     map[string]bool // expected entries (true = must be present)
	}{
		{
			name: "normalizes rooted paths",
			settings: types.OverlaySettings{
				Exclusions: []string{"/proc", "/sys", "/root/.cache", "/tmp"},
			},
			want: map[string]bool{
				"./proc":        true,
				"./sys":         true,
				"./root/.cache": true,
				"./tmp":         true,
			},
		},
		{
			name: "strips leading dot and slash before prepending ./",
			settings: types.OverlaySettings{
				Exclusions: []string{"./proc", "/sys", "tmp"},
			},
			want: map[string]bool{
				"./proc": true,
				"./sys":  true,
				"./tmp":  true,
			},
		},
		{
			name: "glob patterns starting with * are untouched",
			settings: types.OverlaySettings{
				Exclusions: []string{"*/.cache/huggingface", "*.pyc", "*/__pycache__"},
			},
			want: map[string]bool{
				"*/.cache/huggingface": true,
				"*.pyc":                true,
				"*/__pycache__":        true,
			},
		},
		{
			name:     "empty settings produces empty slice",
			settings: types.OverlaySettings{},
			want:     map[string]bool{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildExclusions(tc.settings)
			gotSet := make(map[string]bool, len(got))
			for _, v := range got {
				gotSet[v] = true
			}
			for expected := range tc.want {
				if !gotSet[expected] {
					t.Errorf("expected %q in exclusions, got %v", expected, got)
				}
			}
			if len(got) != len(tc.want) {
				t.Errorf("len(exclusions) = %d, want %d; got %v", len(got), len(tc.want), got)
			}
		})
	}
}

func TestFindOverlayDeletions(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, dir string)
		wantDelete []string
		wantOpaque []string
	}{
		{
			name:       "top-level whiteout",
			setup:      func(t *testing.T, dir string) { writeWhiteout(t, dir, "somefile") },
			wantDelete: []string{"somefile"},
		},
		{
			name:       "nested whiteout returns relative path",
			setup:      func(t *testing.T, dir string) { writeWhiteout(t, dir, "subdir/nested") },
			wantDelete: []string{"subdir/nested"},
		},
		{
			name: "opaque directory",
			setup: func(t *testing.T, dir string) {
				writeUpperFile(t, dir, "cache/new", "")
				setUserXattr(t, filepath.Join(dir, "cache"), "user.overlay.opaque", "y")
				// "x" marks a directory holding xattr whiteouts, not an opaque one.
				writeUpperFile(t, dir, "merged/new", "")
				setUserXattr(t, filepath.Join(dir, "merged"), "user.overlay.opaque", "x")
			},
			wantOpaque: []string{"cache"},
		},
		{
			name: ".wh. files are workload data",
			setup: func(t *testing.T, dir string) {
				writeUpperFile(t, dir, ".wh.somefile", "")
			},
		},
		{
			name:  "empty dir returns empty",
			setup: func(*testing.T, string) {},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			got, err := findOverlayDeletions(dir)
			require.NoError(t, err)
			require.Equal(t, tc.wantDelete, got.whiteouts)
			require.Equal(t, tc.wantOpaque, got.opaque)
		})
	}
}

func TestCaptureRootfsDiff(t *testing.T) {
	t.Run("writes valid archive atomically", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(upperDir, "generated.txt"), []byte("runtime data"), 0644); err != nil {
			t.Fatalf("write upperdir file: %v", err)
		}

		got, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{})
		if err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		want := filepath.Join(checkpointDir, rootfsDiffFilename)
		if got.Path != want {
			t.Fatalf("got path %q, want %q", got.Path, want)
		}
		info, err := os.Stat(want)
		if err != nil {
			t.Fatalf("stat rootfs diff: %v", err)
		}
		if info.Size() == 0 {
			t.Fatal("rootfs diff should not be empty")
		}
		matches, err := filepath.Glob(filepath.Join(checkpointDir, rootfsDiffFilename+".*.tmp"))
		if err != nil {
			t.Fatalf("glob temp files: %v", err)
		}
		if len(matches) != 0 {
			t.Fatalf("temporary rootfs diff files were not cleaned up: %v", matches)
		}

		targetRoot := t.TempDir()
		if err := ApplyRootfsDiff(checkpointDir, targetRoot, nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(targetRoot, "generated.txt"))
		if err != nil {
			t.Fatalf("read extracted file: %v", err)
		}
		if string(data) != "runtime data" {
			t.Fatalf("extracted data = %q, want %q", string(data), "runtime data")
		}
	})

	t.Run("failed capture does not publish partial archive", func(t *testing.T) {
		checkpointDir := t.TempDir()
		missingUpperDir := filepath.Join(t.TempDir(), "missing")

		if _, err := CaptureRootfsDiff(missingUpperDir, checkpointDir, RootfsDiffOptions{}); err == nil {
			t.Fatal("CaptureRootfsDiff should fail for missing upperdir")
		}
		assertNoRootfsDiff(t, checkpointDir)
	})

	t.Run("a restored source leaves out its restore sentinels and postRestore file", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "tmp/snapshot-status/restore-complete", "pid=7\n")
		writeUpperFile(t, upperDir, "tmp/snapshot-status/restore-failed", "failed\n")
		writeUpperFile(t, upperDir, "run/app/resume", "")
		writeUpperFile(t, upperDir, "tmp/model.json", "kept")

		if _, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{
			Exclusions: types.OverlaySettings{Exclusions: []string{podcontract.StatusDirPath, "/run/app/resume"}},
		}); err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		targetRoot := t.TempDir()
		if err := ApplyRootfsDiff(checkpointDir, targetRoot, nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
		for _, rel := range []string{"tmp/snapshot-status", "run/app/resume"} {
			if _, err := os.Lstat(filepath.Join(targetRoot, rel)); !os.IsNotExist(err) {
				t.Errorf("%s was archived: %v", rel, err)
			}
		}
		if _, err := os.Stat(filepath.Join(targetRoot, "tmp/model.json")); err != nil {
			t.Errorf("the rest of the diff was lost: %v", err)
		}
	})

	t.Run("exclusions keep listed files", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "root/.triton/cache/K/cuda_utils.so", "mapped launcher")
		writeUpperFile(t, upperDir, "root/.triton/cache/K/kernel.cubin", "cached kernel")
		writeUpperFile(t, upperDir, "root/.cache/vllm/torch_compile_cache/model", "compiled graph")
		writeUpperFile(t, upperDir, "root/.cache/flashinfer/jit.log", "open log")
		writeUpperFile(t, upperDir, "root/kept.txt", "not excluded")
		// Ancestor modes must survive even though the exclusion dropped the directories.
		if err := os.Chmod(filepath.Join(upperDir, "root/.triton/cache/K"), 0o700); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		// An upperdir symlink must never be followed to reach a kept name.
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("host file"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(upperDir, "root/.cache/link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		diff, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{
			Exclusions: types.OverlaySettings{Exclusions: []string{"*/.triton", "*/.cache/vllm", "*/.cache/flashinfer", "*/.cache/link"}},
			Keep: []string{
				"/root/.triton/cache/K/cuda_utils.so",
				"/root/.cache/flashinfer/jit.log",
				"/root/kept.txt",
				"/root/.cache/link/secret",
				"/usr/lib/x86_64-linux-gnu/libc.so.6", // in the image, not the upperdir
				"/",
			},
		})
		if err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		wantKept := []string{"/root/.cache/flashinfer/jit.log", "/root/.triton/cache/K/cuda_utils.so"}
		if !slices.Equal(diff.Kept, wantKept) {
			t.Errorf("Kept = %q, want %q", diff.Kept, wantKept)
		}
		if want := int64(len("open log") + len("mapped launcher")); diff.KeptBytes != want {
			t.Errorf("KeptBytes = %d, want %d", diff.KeptBytes, want)
		}

		listing, err := exec.Command("tar", "-tf", diff.Path).Output()
		if err != nil {
			t.Fatalf("list rootfs diff: %v", err)
		}
		counts := make(map[string]int)
		for _, name := range strings.Split(strings.TrimSpace(string(listing)), "\n") {
			counts[name]++
		}
		for name, count := range counts {
			if count != 1 {
				t.Errorf("member %q archived %d times", name, count)
			}
		}

		targetRoot := t.TempDir()
		if err := ApplyRootfsDiff(checkpointDir, targetRoot, nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
		for rel, want := range map[string]string{
			"root/.triton/cache/K/cuda_utils.so": "mapped launcher",
			"root/.cache/flashinfer/jit.log":     "open log",
			"root/kept.txt":                      "not excluded",
		} {
			data, err := os.ReadFile(filepath.Join(targetRoot, rel))
			if err != nil || string(data) != want {
				t.Errorf("%s = %q, %v; want %q", rel, data, err, want)
			}
		}
		for _, rel := range []string{
			"root/.triton/cache/K/kernel.cubin",
			"root/.cache/vllm",
			"root/.cache/link",
		} {
			if _, err := os.Lstat(filepath.Join(targetRoot, rel)); !os.IsNotExist(err) {
				t.Errorf("%s should not be restored, stat error: %v", rel, err)
			}
		}
		info, err := os.Stat(filepath.Join(targetRoot, "root/.triton/cache/K"))
		if err != nil {
			t.Fatalf("stat restored ancestor: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("restored ancestor mode = %o, want 700", got)
		}
	})

	t.Run("a newline in another name does not hide a kept file", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "needed.txt", "kept")
		writeUpperFile(t, upperDir, "other\nneeded.txt", "archived")

		diff, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{
			Exclusions: types.OverlaySettings{Exclusions: []string{"/needed.txt"}},
			Keep:       []string{"/needed.txt"},
		})
		if err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		if want := []string{"/needed.txt"}; !slices.Equal(diff.Kept, want) {
			t.Errorf("Kept = %q, want %q", diff.Kept, want)
		}
		targetRoot := t.TempDir()
		if err := ApplyRootfsDiff(checkpointDir, targetRoot, nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
		for rel, want := range map[string]string{"needed.txt": "kept", "other\nneeded.txt": "archived"} {
			data, err := os.ReadFile(filepath.Join(targetRoot, rel))
			if err != nil || string(data) != want {
				t.Errorf("%q = %q, %v; want %q", rel, data, err, want)
			}
		}
	})

	t.Run("an unexpected inspection error fails the capture", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "root/kept.txt", "kept")
		// A component longer than NAME_MAX fails Lstat with ENAMETOOLONG, which
		// is neither "missing" nor a reason to drop the path silently.
		tooLong := "/root/" + strings.Repeat("x", 300)

		_, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{Keep: []string{"/root/kept.txt", tooLong}})
		if !errors.Is(err, unix.ENAMETOOLONG) || !errors.Is(err, ErrIncompleteOverlay) {
			t.Fatalf("CaptureRootfsDiff() error = %v, want ENAMETOOLONG and ErrIncompleteOverlay", err)
		}
		assertNoRootfsDiff(t, checkpointDir)
	})

	// A non-empty directory at the archive's final path fails the publish,
	// after the kept paths were inspected and the archive was written.
	blockPublish := func(t *testing.T, checkpointDir string) {
		t.Helper()
		writeUpperFile(t, checkpointDir, filepath.Join(rootfsDiffFilename, "occupied"), "")
	}

	t.Run("a later failure with a kept file in the upperdir is marked", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "root/kept.txt", "kept")
		blockPublish(t, checkpointDir)

		_, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{Keep: []string{"/root/kept.txt"}})
		if !errors.Is(err, ErrIncompleteOverlay) || !strings.Contains(err.Error(), "failed to publish rootfs diff") {
			t.Fatalf("CaptureRootfsDiff() error = %v, want a publish failure marked ErrIncompleteOverlay", err)
		}
	})

	t.Run("a failure without kept files in the upperdir is not marked", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeUpperFile(t, upperDir, "root/other.txt", "not kept")
		blockPublish(t, checkpointDir)

		// The image provides the file; the upperdir has no copy to lose.
		_, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{Keep: []string{"/usr/lib/x86_64-linux-gnu/libc.so.6"}})
		if err == nil || errors.Is(err, ErrIncompleteOverlay) {
			t.Fatalf("CaptureRootfsDiff() error = %v, want an unmarked publish failure", err)
		}
	})
}

func TestUnarchivedMembers(t *testing.T) {
	archived := map[string]struct{}{"": {}, "root": {}, "root/kept.txt": {}, "usr": {}}
	members, appended := unarchivedMembers([]string{"root/.triton/cache/K/a.so", "root/.triton/cache/K/b.so", "root/kept.txt"}, archived)

	wantMembers := []string{"./root/.triton", "./root/.triton/cache", "./root/.triton/cache/K", "./root/.triton/cache/K/a.so", "./root/.triton/cache/K/b.so"}
	if !slices.Equal(members, wantMembers) {
		t.Errorf("members = %q, want %q", members, wantMembers)
	}
	wantAppended := []string{"root/.triton/cache/K/a.so", "root/.triton/cache/K/b.so"}
	if !slices.Equal(appended, wantAppended) {
		t.Errorf("appended = %q, want %q", appended, wantAppended)
	}
	if _, ok := archived["root/.triton"]; ok {
		t.Error("unarchivedMembers modified the archived set")
	}
}

func writeUpperFile(t *testing.T, upperDir, rel, data string) {
	t.Helper()
	path := filepath.Join(upperDir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %q: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write %q: %v", rel, err)
	}
}

func assertNoRootfsDiff(t *testing.T, checkpointDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(checkpointDir, rootfsDiffFilename)); !os.IsNotExist(err) {
		t.Fatalf("rootfs diff should not be published after failure, stat error: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(checkpointDir, rootfsDiffFilename+".*.tmp"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary rootfs diff files were not cleaned up: %v", matches)
	}
}

func TestApplyRootfsDiff(t *testing.T) {
	t.Run("corrupt archive names tar's error", func(t *testing.T) {
		checkpointDir := t.TempDir()
		writeUpperFile(t, checkpointDir, opaqueDirsFilename, "[]")
		if err := os.WriteFile(filepath.Join(checkpointDir, rootfsDiffFilename), []byte("this is not a tar archive"), 0644); err != nil {
			t.Fatalf("write corrupt rootfs diff: %v", err)
		}
		bundle := testBundle(t)
		target := t.TempDir()
		err := ApplyRootfsDiff(checkpointDir, target, nil, bundle, testr.New(t))
		entries, readErr := os.ReadDir(target)
		require.NoError(t, readErr)
		require.Empty(t, entries)
		if err == nil || !strings.Contains(err.Error(), "tar extract failed: exit status") {
			t.Fatalf("ApplyRootfsDiff(corrupt) = %v, want the exit status", err)
		}
		if !strings.Contains(err.Error(), filepath.Join(bundle, nsmount.BundleTar)+": ") || strings.Contains(err.Error(), "Exiting with failure status") {
			t.Fatalf("ApplyRootfsDiff(corrupt) = %v, want tar's first message, not its exit notice", err)
		}
	})

	t.Run("missing archive is no-op", func(t *testing.T) {
		if err := ApplyRootfsDiff(t.TempDir(), t.TempDir(), nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
	})

	t.Run("empty archive is no-op", func(t *testing.T) {
		checkpointDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(checkpointDir, rootfsDiffFilename), nil, 0644); err != nil {
			t.Fatalf("write empty rootfs diff: %v", err)
		}
		if err := ApplyRootfsDiff(checkpointDir, t.TempDir(), nil, testBundle(t), testr.New(t)); err != nil {
			t.Fatalf("ApplyRootfsDiff: %v", err)
		}
	})

	t.Run("non-empty invalid archive fails", func(t *testing.T) {
		checkpointDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(checkpointDir, rootfsDiffFilename), []byte("not a tar archive"), 0644); err != nil {
			t.Fatalf("write invalid rootfs diff: %v", err)
		}
		if err := ApplyRootfsDiff(checkpointDir, t.TempDir(), nil, testBundle(t), testr.New(t)); err == nil {
			t.Fatal("ApplyRootfsDiff should fail for invalid non-empty archive")
		}
	})

	t.Run("non-ENOENT open error is propagated", func(t *testing.T) {
		// Pass a regular file as checkpointPath so stat of
		// checkpointPath/rootfs-diff.tar returns ENOTDIR, not ENOENT.
		f, err := os.CreateTemp(t.TempDir(), "not-a-dir")
		if err != nil {
			t.Fatalf("create temp file: %v", err)
		}
		f.Close()
		if err := ApplyRootfsDiff(f.Name(), t.TempDir(), nil, testBundle(t), testr.New(t)); err == nil {
			t.Fatal("ApplyRootfsDiff should propagate non-ENOENT stat error")
		}
	})
}

func TestCaptureDeletedFiles(t *testing.T) {
	t.Run("dir with whiteouts writes JSON", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		writeWhiteout(t, upperDir, "removed")

		_, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{})
		if err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(checkpointDir, deletedFilesFilename))
		if err != nil {
			t.Fatalf("read deleted-files.json: %v", err)
		}
		var files []string
		if err := json.Unmarshal(data, &files); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(files) != 1 || files[0] != "removed" {
			t.Errorf("got %v, want [removed]", files)
		}
	})

	t.Run("repeated capture drops stale lists", func(t *testing.T) {
		upper, images := t.TempDir(), t.TempDir()
		writeUpperFile(t, images, deletedFilesFilename, `["restored"]`)
		writeUpperFile(t, images, opaqueDirsFilename, `["restored"]`)
		writeUpperFile(t, upper, "restored", "present")
		_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
		require.NoError(t, err)
		require.NoFileExists(t, filepath.Join(images, deletedFilesFilename))
		data, err := os.ReadFile(filepath.Join(images, opaqueDirsFilename))
		require.NoError(t, err)
		require.JSONEq(t, "[]", string(data))
	})

	t.Run("opaque directory is archived and recorded", func(t *testing.T) {
		upper, images := t.TempDir(), t.TempDir()
		writeUpperFile(t, upper, "cache/new", "new")
		setUserXattr(t, filepath.Join(upper, "cache"), "user.overlay.opaque", "y")
		diff, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
		require.NoError(t, err)
		members, err := archiveMembers(diff.Path)
		require.NoError(t, err)
		require.Contains(t, members, "cache/new")
		data, err := os.ReadFile(filepath.Join(images, opaqueDirsFilename))
		require.NoError(t, err)
		require.JSONEq(t, `["cache"]`, string(data))
		require.NoFileExists(t, filepath.Join(images, deletedFilesFilename))
	})

	t.Run("workload .wh. file is archived, not a deletion", func(t *testing.T) {
		upper, images := t.TempDir(), t.TempDir()
		writeUpperFile(t, upper, ".wh.lock", "")
		diff, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
		require.NoError(t, err)
		members, err := archiveMembers(diff.Path)
		require.NoError(t, err)
		require.Contains(t, members, ".wh.lock")
		require.NoFileExists(t, filepath.Join(images, deletedFilesFilename))
	})

	t.Run("deletions alone keep the archive best-effort", func(t *testing.T) {
		upper, images := t.TempDir(), t.TempDir()
		writeWhiteout(t, upper, "removed")
		writeUpperFile(t, images, rootfsDiffFilename+"/occupied", "")
		_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrIncompleteOverlay)
		require.FileExists(t, filepath.Join(images, deletedFilesFilename))
	})

	t.Run("dir with no whiteouts writes no file", func(t *testing.T) {
		upperDir := t.TempDir()
		checkpointDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(upperDir, "normalfile"), nil, 0644); err != nil {
			t.Fatalf("write regular file: %v", err)
		}

		_, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{})
		if err != nil {
			t.Fatalf("CaptureRootfsDiff: %v", err)
		}
		if _, err := os.Stat(filepath.Join(checkpointDir, deletedFilesFilename)); !os.IsNotExist(err) {
			t.Error("deleted-files.json should not exist")
		}
	})
}

// The old agent archived the raw upperdir and mistook ordinary .wh. files
// for deletions. The tar headers still carry native whiteouts and user xattrs.
func TestLegacyOverlay(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	upper, target, images := t.TempDir(), t.TempDir(), t.TempDir()
	writeWhiteout(t, upper, "removed")
	writeUpperFile(t, upper, "deleted", "")
	setUserXattr(t, filepath.Join(upper, "deleted"), "user.overlay.whiteout", "")
	writeUpperFile(t, upper, ".wh.lock", "")
	writeUpperFile(t, upper, "cache/new", "new")
	setUserXattr(t, filepath.Join(upper, "cache"), "user.overlay.opaque", "y")
	writeUpperFile(t, images, deletedFilesFilename, `["lock"]`)
	writeUpperFile(t, target, "lock", "keep")
	writeUpperFile(t, target, "removed", "base")
	writeUpperFile(t, target, "deleted", "base")
	writeUpperFile(t, target, "cache/old", "stale")
	cmd := exec.Command("tar", "--xattrs", "--xattrs-exclude=trusted.*", "-C", upper, "-cf", filepath.Join(images, rootfsDiffFilename), ".")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoError(t, ApplyOverlay(images, target, testBundle(t), testr.New(t)))
	require.NoFileExists(t, filepath.Join(target, "removed"))
	require.NoFileExists(t, filepath.Join(target, "cache/old"))
	require.NoFileExists(t, filepath.Join(target, "deleted"))
	require.FileExists(t, filepath.Join(target, "cache/new"))
	require.FileExists(t, filepath.Join(target, ".wh.lock"))
	require.FileExists(t, filepath.Join(target, "lock"))
}

func TestOverlayHardLinkToMountedFile(t *testing.T) {
	upper, images := t.TempDir(), t.TempDir()
	writeUpperFile(t, upper, "a", "edit")
	require.NoError(t, os.Link(filepath.Join(upper, "a"), filepath.Join(upper, "b")))
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.NoError(t, err)
	// Either name may carry the data, depending on directory order.
	for mounted, visible := range map[string]string{"a": "b", "b": "a"} {
		target := t.TempDir()
		writeUpperFile(t, target, mounted, "base")
		require.NoError(t, ApplyRootfsDiff(images, target, []string{mounted}, testBundle(t), testr.New(t)))
		for name, want := range map[string]string{mounted: "base", visible: "edit"} {
			got, err := os.ReadFile(filepath.Join(target, name))
			require.NoError(t, err)
			require.Equal(t, want, string(got), name)
		}
	}
}

func TestOverlayFileReplacesDirectory(t *testing.T) {
	upper, images, target := t.TempDir(), t.TempDir(), t.TempDir()
	writeUpperFile(t, upper, "cache", "file")
	writeUpperFile(t, target, "cache/old", "old")
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.NoError(t, err)
	require.NoError(t, ApplyRootfsDiff(images, target, nil, testBundle(t), testr.New(t)))
	got, err := os.ReadFile(filepath.Join(target, "cache"))
	require.NoError(t, err)
	require.Equal(t, "file", string(got))
}

func TestOverlayFileCannotReplaceMountAncestor(t *testing.T) {
	upper, images, target := t.TempDir(), t.TempDir(), t.TempDir()
	writeUpperFile(t, upper, "tree", "file")
	writeUpperFile(t, target, "tree/mounted", "keep")
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.NoError(t, err)
	err = ApplyRootfsDiff(images, target, []string{"tree/mounted"}, testBundle(t), testr.New(t))
	require.ErrorContains(t, err, "containing a mount point")
	require.FileExists(t, filepath.Join(target, "tree/mounted"))
	entries, err := os.ReadDir(target)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestOverlayCopyUp(t *testing.T) {
	upper, target, images := t.TempDir(), t.TempDir(), t.TempDir()
	for name, content := range map[string]string{"same": "edit", "larger": "modified"} {
		writeUpperFile(t, upper, name, content)
		writeUpperFile(t, target, name, "base")
	}
	// Replacement must not truncate another name for the same inode.
	require.NoError(t, os.Link(filepath.Join(target, "same"), filepath.Join(target, "other")))
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{
		Exclusions: types.OverlaySettings{Exclusions: []string{"/same"}},
		Keep:       []string{"/same"},
	})
	require.NoError(t, err)
	require.NoError(t, ApplyRootfsDiff(images, target, nil, testBundle(t), testr.New(t)))
	for name, want := range map[string]string{"same": "edit", "larger": "modified", "other": "base"} {
		got, err := os.ReadFile(filepath.Join(target, name))
		require.NoError(t, err)
		require.Equal(t, want, string(got), name)
	}
}

func TestOverlayWhiteoutXattr(t *testing.T) {
	upper, images := t.TempDir(), t.TempDir()
	for _, name := range []string{"dir/a*", "dir/a\nb", "dir/abc ", "dir/abc"} {
		writeUpperFile(t, upper, name, "")
	}
	for _, name := range []string{"dir/a*", "dir/a\nb", "dir/abc "} {
		err := unix.Setxattr(filepath.Join(upper, name), "user.overlay.whiteout", nil, 0)
		if errors.Is(err, unix.ENOTSUP) {
			t.Skip("filesystem does not support user xattrs")
		}
		require.NoError(t, err)
	}
	diff, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{Keep: []string{"/dir/a*"}})
	require.NoError(t, err)
	members, err := archiveMembers(diff.Path)
	require.NoError(t, err)
	require.Contains(t, members, "dir/abc")
	require.NotContains(t, members, "dir/a*")
	require.NotContains(t, members, "dir/a\nb")
	require.NotContains(t, members, "dir/abc ")
	data, err := os.ReadFile(filepath.Join(images, deletedFilesFilename))
	require.NoError(t, err)
	require.JSONEq(t, `["dir/a\nb","dir/a*","dir/abc "]`, string(data))
}

func applyDeletionLists(t *testing.T, images, target string, mounts []string) error {
	t.Helper()
	if _, err := os.Stat(filepath.Join(images, opaqueDirsFilename)); errors.Is(err, os.ErrNotExist) {
		writeUpperFile(t, images, opaqueDirsFilename, "[]")
	}
	return ApplyRootfsDiff(images, target, mounts, "", testr.New(t))
}

func TestApplyDeletedFilesAtRoot(t *testing.T) {
	// os.Root refuses a path that resolves through an absolute symlink.
	images, dir := t.TempDir(), t.TempDir()
	dir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	file := filepath.Join(dir, "removed")
	require.NoError(t, os.Symlink("missing", file))
	rel, err := filepath.Rel("/", file)
	require.NoError(t, err)
	require.True(t, filepath.IsLocal(rel))
	data, err := json.Marshal([]string{rel})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(images, deletedFilesFilename), data, 0600))
	require.NoError(t, applyDeletionLists(t, images, "/", nil))
	_, err = os.Lstat(file)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestOverlayRoundTrip captures a real OverlayFS upperdir and restores it
// into a root with a directory volume and a file mounted over an archived
// file. Only the volume is recorded at capture, as a runtime hook's mount
// would not be.
func TestOverlayRoundTrip(t *testing.T) {
	if !inMountNamespace(t) {
		return
	}
	lower, upper, work, merged := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	target, images, volume, hosts := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{lower, target} {
		for _, name := range []string{"changed", "removed", "opaque/old", "hosts", "volume/changed", "volume/removed"} {
			writeUpperFile(t, dir, name, "base")
		}
	}
	writeUpperFile(t, volume, "changed", "base")
	writeUpperFile(t, volume, "removed", "base")
	opts := "lowerdir=" + lower + ",upperdir=" + upper + ",workdir=" + work + ",userxattr"
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); errors.Is(err, unix.EPERM) {
		t.Skip("cannot mount OverlayFS in a user namespace")
	} else {
		require.NoError(t, err)
	}
	t.Cleanup(func() { require.NoError(t, unix.Unmount(merged, 0)) })
	writeUpperFile(t, merged, "changed", "copy")
	require.NoError(t, os.Remove(filepath.Join(merged, "removed")))
	require.NoError(t, os.RemoveAll(filepath.Join(merged, "opaque")))
	writeUpperFile(t, merged, "opaque/new", "new")
	require.NoError(t, os.Chmod(filepath.Join(merged, "opaque"), 0o700))
	writeUpperFile(t, merged, "hosts", "source")
	writeUpperFile(t, merged, "volume/changed", "hidden")
	require.NoError(t, os.Remove(filepath.Join(merged, "volume/removed")))

	writeUpperFile(t, hosts, "hosts", "mounted")
	for source, mount := range map[string]string{
		volume:                        filepath.Join(target, "volume"),
		filepath.Join(hosts, "hosts"): filepath.Join(target, "hosts"),
	} {
		require.NoError(t, unix.Mount(source, mount, "", unix.MS_BIND, ""))
		t.Cleanup(func() { require.NoError(t, unix.Unmount(mount, 0)) })
	}
	diff, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{BindMountDests: []string{"/volume"}})
	require.NoError(t, err)
	members, err := archiveMembers(diff.Path)
	require.NoError(t, err)
	require.NotContains(t, members, "removed")
	require.Contains(t, members, "hosts")
	require.NoError(t, ApplyOverlay(images, target, testBundle(t), testr.New(t)))
	require.NoFileExists(t, filepath.Join(target, "removed"))
	require.NoFileExists(t, filepath.Join(target, "opaque/old"))
	info, err := os.Stat(filepath.Join(target, "opaque"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	for name, want := range map[string]string{
		"changed": "copy", "opaque/new": "new", "hosts": "mounted",
		"volume/changed": "base", "volume/removed": "base",
	} {
		got, err := os.ReadFile(filepath.Join(target, name))
		require.NoError(t, err)
		require.Equal(t, want, string(got), name)
	}
}

func TestApplyRootfsDiffSkipsMountPoints(t *testing.T) {
	upper, target, images := t.TempDir(), t.TempDir(), t.TempDir()
	for _, name := range []string{"hosts", "volume/data", "volumes"} {
		writeUpperFile(t, upper, name, "archived")
	}
	writeUpperFile(t, target, "hosts", "mounted")
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.NoError(t, err)
	require.NoError(t, ApplyRootfsDiff(images, target, []string{"hosts", "volume"}, testBundle(t), testr.New(t)))
	got, err := os.ReadFile(filepath.Join(target, "hosts"))
	require.NoError(t, err)
	require.Equal(t, "mounted", string(got))
	require.NoDirExists(t, filepath.Join(target, "volume"))
	require.FileExists(t, filepath.Join(target, "volumes"))
}

func TestApplyDeletedFilesKeepsMountPoints(t *testing.T) {
	images, target := t.TempDir(), t.TempDir()
	for _, name := range []string{"hosts", "volume/data", "tree/mount/data", "tree/other", "opaque/mount/data", "opaque/old"} {
		writeUpperFile(t, target, name, "base")
	}
	writeUpperFile(t, images, deletedFilesFilename, `["hosts", "volume/data", "tree"]`)
	writeUpperFile(t, images, opaqueDirsFilename, `["opaque"]`)
	mountPoints := []string{"hosts", "volume", "tree/mount", "opaque/mount"}
	upper := t.TempDir()
	writeUpperFile(t, upper, "opaque/new", "data")
	require.NoError(t, os.Chmod(filepath.Join(upper, "opaque"), 0o700))
	output, err := exec.Command("tar", "-C", upper, "-cf", filepath.Join(images, rootfsDiffFilename), ".").CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoError(t, ApplyRootfsDiff(images, target, mountPoints, testBundle(t), testr.New(t)))
	info, err := os.Stat(filepath.Join(target, "opaque"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	require.FileExists(t, filepath.Join(target, "opaque/new"))
	for _, name := range []string{"hosts", "volume/data", "tree/mount/data", "opaque/mount/data"} {
		require.FileExists(t, filepath.Join(target, name))
	}
	require.NoFileExists(t, filepath.Join(target, "tree/other"))
	require.NoFileExists(t, filepath.Join(target, "opaque/old"))
}

func TestApplyDeletedFilesEmptiesOpaqueDirectories(t *testing.T) {
	upper, images, target := t.TempDir(), t.TempDir(), t.TempDir()
	writeUpperFile(t, target, "opaque/old/data", "base")
	writeUpperFile(t, target, "replaced", "base")
	for _, name := range []string{"opaque", "replaced", "missing"} {
		path := filepath.Join(upper, name)
		require.NoError(t, os.Mkdir(path, 0o700))
		setUserXattr(t, path, "user.overlay.opaque", "y")
	}
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.NoError(t, err)
	require.NoError(t, ApplyRootfsDiff(images, target, nil, testBundle(t), testr.New(t)))
	for _, name := range []string{"opaque", "replaced", "missing"} {
		entries, err := os.ReadDir(filepath.Join(target, name))
		require.NoError(t, err)
		require.Empty(t, entries)
	}
}

func TestOpaqueDirectoryRequiresArchive(t *testing.T) {
	upper, images, target := t.TempDir(), t.TempDir(), t.TempDir()
	writeUpperFile(t, upper, "opaque/new", "new")
	setUserXattr(t, filepath.Join(upper, "opaque"), "user.overlay.opaque", "y")
	writeUpperFile(t, images, rootfsDiffFilename+"/occupied", "")
	_, err := CaptureRootfsDiff(upper, images, RootfsDiffOptions{})
	require.ErrorIs(t, err, ErrIncompleteOverlay)
	require.NoError(t, os.RemoveAll(filepath.Join(images, rootfsDiffFilename)))
	writeUpperFile(t, target, "opaque/old", "base")
	require.ErrorContains(t, ApplyRootfsDiff(images, target, nil, testBundle(t), testr.New(t)), "missing rootfs diff")
	require.FileExists(t, filepath.Join(target, "opaque/old"))
}

// inMountNamespace reruns the calling test as root of new user and mount
// namespaces, where it can mount without privileges, and reports whether
// this is the rerun. Mounts in a mount namespace owned by a new user
// namespace never propagate back to the host.
func inMountNamespace(t *testing.T) bool {
	t.Helper()
	const env = "SNAPSHOT_TEST_MOUNT_NAMESPACE"
	if os.Getenv(env) == t.Name() {
		return true
	}
	child := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	child.Env = append(os.Environ(), env+"="+t.Name())
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	output, err := child.CombinedOutput()
	if errors.Is(err, syscall.EPERM) {
		t.Skip("user and mount namespace creation is unavailable")
	}
	if err != nil {
		t.Fatalf("%s in user and mount namespaces: %v\n%s", t.Name(), err, output)
	}
	if bytes.Contains(output, []byte("--- SKIP")) {
		t.Skipf("skipped in user and mount namespaces:\n%s", output)
	}
	return false
}

// writeWhiteout creates the 0:0 character device OverlayFS uses to mark a
// deletion. Linux 5.8 and newer let an unprivileged user create one.
func writeWhiteout(t *testing.T, dir, rel string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	err := unix.Mknod(path, unix.S_IFCHR, 0)
	if errors.Is(err, unix.EPERM) {
		t.Skip("cannot create an OverlayFS whiteout device")
	}
	require.NoError(t, err)
}

func setUserXattr(t *testing.T, path, name, value string) {
	t.Helper()
	err := unix.Setxattr(path, name, []byte(value), 0)
	if errors.Is(err, unix.ENOTSUP) {
		t.Skip("filesystem does not support user xattrs")
	}
	require.NoError(t, err)
}

func TestApplyDeletedFiles(t *testing.T) {
	t.Run("deletes listed files from target", func(t *testing.T) {
		checkpointDir := t.TempDir()
		targetRoot := t.TempDir()

		// Create target file that should be deleted
		if err := os.WriteFile(filepath.Join(targetRoot, "old-cache"), []byte("data"), 0644); err != nil {
			t.Fatalf("write target file: %v", err)
		}

		// Write deleted-files.json
		data, err := json.Marshal([]string{"old-cache"})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, targetRoot, nil); err != nil {
			t.Fatalf("apply deletion list: %v", err)
		}

		if _, err := os.Stat(filepath.Join(targetRoot, "old-cache")); !os.IsNotExist(err) {
			t.Error("old-cache should have been deleted")
		}
	})

	t.Run("deletes listed files when the target root is /", func(t *testing.T) {
		checkpointDir := t.TempDir()
		dir := t.TempDir()

		file := filepath.Join(dir, "stale.lock")
		if err := os.WriteFile(file, []byte("data"), 0644); err != nil {
			t.Fatalf("write target file: %v", err)
		}

		// Entries are relative to the target root, as nsrestore passes "/".
		data, err := json.Marshal([]string{strings.TrimPrefix(file, "/")})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, "/", nil); err != nil {
			t.Fatalf("ApplyDeletedFiles: %v", err)
		}

		if _, err := os.Lstat(file); !os.IsNotExist(err) {
			t.Error("stale.lock should have been deleted")
		}
	})

	t.Run("deletes a listed symlink whose target is missing", func(t *testing.T) {
		checkpointDir := t.TempDir()
		targetRoot := t.TempDir()

		link := filepath.Join(targetRoot, "current")
		if err := os.Symlink(filepath.Join(targetRoot, "gone"), link); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		data, err := json.Marshal([]string{"current"})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, targetRoot, nil); err != nil {
			t.Fatalf("ApplyDeletedFiles: %v", err)
		}

		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Error("dangling symlink should have been deleted")
		}
	})

	t.Run("missing deleted-files.json is a no-op", func(t *testing.T) {
		if err := applyDeletionLists(t, t.TempDir(), t.TempDir(), nil); err != nil {
			t.Fatalf("apply deletion list: %v", err)
		}
	})

	t.Run("reject root and non-local paths", func(t *testing.T) {
		images, target := t.TempDir(), t.TempDir()
		writeUpperFile(t, target, "keep", "base")
		writeUpperFile(t, images, deletedFilesFilename, `[".", "/keep", "sub/../keep"]`)
		require.NoError(t, applyDeletionLists(t, images, target, nil))
		require.FileExists(t, filepath.Join(target, "keep"))
	})

	t.Run("symlink cannot redirect a deletion outside the root", func(t *testing.T) {
		images, target, outside := t.TempDir(), t.TempDir(), t.TempDir()
		writeUpperFile(t, outside, "keep", "base")
		require.NoError(t, os.Symlink(outside, filepath.Join(target, "link")))
		writeUpperFile(t, images, deletedFilesFilename, `["link/keep"]`)
		require.Error(t, applyDeletionLists(t, images, target, nil))
		require.FileExists(t, filepath.Join(outside, "keep"))
	})

	t.Run("path traversal entry is skipped", func(t *testing.T) {
		checkpointDir := t.TempDir()
		targetRoot := t.TempDir()

		// Create a file outside targetRoot that the traversal would try to delete
		outsideDir := t.TempDir()
		secretFile := filepath.Join(outsideDir, "passwd")
		if err := os.WriteFile(secretFile, []byte("secret"), 0644); err != nil {
			t.Fatalf("write secret file: %v", err)
		}

		// Construct a relative path that escapes targetRoot
		rel, err := filepath.Rel(targetRoot, secretFile)
		if err != nil {
			t.Fatalf("build relative path: %v", err)
		}
		data, err := json.Marshal([]string{rel})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, targetRoot, nil); err != nil {
			t.Fatalf("apply deletion list: %v", err)
		}

		// The file outside targetRoot must still exist
		if _, err := os.Stat(secretFile); err != nil {
			t.Error("path traversal should have been blocked, but file was deleted")
		}
	})

	t.Run("already-missing file causes no error", func(t *testing.T) {
		checkpointDir := t.TempDir()
		targetRoot := t.TempDir()

		data, err := json.Marshal([]string{"nonexistent"})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, targetRoot, nil); err != nil {
			t.Fatalf("apply deletion list: %v", err)
		}
	})

	t.Run("empty entry is skipped", func(t *testing.T) {
		checkpointDir := t.TempDir()
		targetRoot := t.TempDir()

		data, err := json.Marshal([]string{""})
		if err != nil {
			t.Fatalf("marshal deleted files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(checkpointDir, deletedFilesFilename), data, 0644); err != nil {
			t.Fatalf("write deleted-files.json: %v", err)
		}

		if err := applyDeletionLists(t, checkpointDir, targetRoot, nil); err != nil {
			t.Fatalf("apply deletion list: %v", err)
		}
	})
}

// capNetRawXattr is a VFS_CAP_REVISION_2 vfs_cap_data blob granting
// CAP_NET_RAW as permitted+effective: magic_etc, then two {permitted,
// inheritable} u32 pairs, little-endian. The kernel validates this on write,
// so it cannot be an arbitrary value.
var capNetRawXattr = []byte{
	0x01, 0x00, 0x00, 0x02, // VFS_CAP_REVISION_2 | VFS_CAP_FLAGS_EFFECTIVE
	0x00, 0x20, 0x00, 0x00, // data[0].permitted   = 1 << CAP_NET_RAW(13)
	0x00, 0x00, 0x00, 0x00, // data[0].inheritable
	0x00, 0x00, 0x00, 0x00, // data[1].permitted
	0x00, 0x00, 0x00, 0x00, // data[1].inheritable
}

// TestRootfsDiffPreservesCapabilities covers the extract-side xattr mask:
// tar archives security.capability but restores only user.* unless the mask is
// widened, so a workload binary would come back stripped of its capabilities.
func TestRootfsDiffPreservesCapabilities(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("setting security.capability requires root")
	}

	upperDir := t.TempDir()
	checkpointDir := t.TempDir()
	targetRoot := t.TempDir()

	binary := filepath.Join(upperDir, "prog")
	if err := os.WriteFile(binary, []byte("payload"), 0o755); err != nil {
		t.Fatalf("write upperdir file: %v", err)
	}
	if err := unix.Lsetxattr(binary, "security.capability", capNetRawXattr, 0); err != nil {
		t.Skipf("filesystem refused security.capability: %v", err)
	}
	if err := unix.Lsetxattr(binary, "user.snapshot.cached", []byte("yes"), 0); err != nil {
		t.Fatalf("set user xattr: %v", err)
	}

	if _, err := CaptureRootfsDiff(upperDir, checkpointDir, RootfsDiffOptions{}); err != nil {
		t.Fatalf("CaptureRootfsDiff: %v", err)
	}
	if err := ApplyRootfsDiff(checkpointDir, targetRoot, nil, testBundle(t), testr.New(t)); err != nil {
		t.Fatalf("ApplyRootfsDiff: %v", err)
	}

	restored := filepath.Join(targetRoot, "prog")
	for _, tc := range []struct {
		name string
		want []byte
	}{
		{"security.capability", capNetRawXattr},
		{"user.snapshot.cached", []byte("yes")},
	} {
		got := make([]byte, 64)
		n, err := unix.Lgetxattr(restored, tc.name, got)
		if err != nil {
			t.Fatalf("restored file lost %s: %v", tc.name, err)
		}
		if !slices.Equal(got[:n], tc.want) {
			t.Fatalf("%s = %v, want %v", tc.name, got[:n], tc.want)
		}
	}
}
