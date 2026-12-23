// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cuda

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/ai-dynamo/snapshot/api/podcontract"
)

func TestStageJobFile(t *testing.T) {
	sourceRoot := t.TempDir()
	checkpointDir := t.TempDir()
	jobFile := podcontract.CUDAJobFilePath
	if err := os.MkdirAll(filepath.Join(sourceRoot, filepath.Dir(jobFile)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceRoot, jobFile), []byte("job-state"), 0600); err != nil {
		t.Fatal(err)
	}

	helperJobFile, err := StageJobFile(sourceRoot, checkpointDir)
	if err != nil {
		t.Fatalf("StageJobFile() error = %v", err)
	}
	wantHelperJobFile := filepath.Join(sourceRoot, jobFile)
	if helperJobFile != wantHelperJobFile {
		t.Fatalf("StageJobFile() = %q, want %q", helperJobFile, wantHelperJobFile)
	}
	artifact := filepath.Join(checkpointDir, podcontract.CUDAJobFileName)
	content, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "job-state" {
		t.Fatalf("staged content = %q", content)
	}
}

func TestStageJobFileRejectsSymlink(t *testing.T) {
	sourceRoot := t.TempDir()
	checkpointDir := t.TempDir()
	jobFile := podcontract.CUDAJobFilePath
	if err := os.MkdirAll(filepath.Join(sourceRoot, filepath.Dir(jobFile)), 0700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(sourceRoot, "secret")
	if err := os.WriteFile(secret, []byte("must-not-copy"), 0600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(sourceRoot, jobFile)
	if err := os.Symlink(filepath.Join("..", "secret"), source); err != nil {
		t.Fatal(err)
	}

	_, err := StageJobFile(sourceRoot, checkpointDir)
	if err == nil {
		t.Fatal("expected symlink source to be rejected")
	}
	if _, statErr := os.Stat(filepath.Join(checkpointDir, podcontract.CUDAJobFileName)); !os.IsNotExist(statErr) {
		t.Fatalf("staged file exists after rejected symlink: %v", statErr)
	}
}

func TestRefreshJobFileArtifactCapturesPostCheckpointState(t *testing.T) {
	checkpointDir := t.TempDir()
	live := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	artifact := filepath.Join(checkpointDir, podcontract.CUDAJobFileName)
	if err := os.WriteFile(live, []byte("pre-checkpoint-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifact, []byte("validation-copy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("post-checkpoint-job-state"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := refreshJobFileArtifact(live, checkpointDir); err != nil {
		t.Fatalf("refreshJobFileArtifact() error = %v", err)
	}
	content, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "post-checkpoint-job-state" {
		t.Fatalf("artifact content = %q", content)
	}
}

func TestStageJobFileMissing(t *testing.T) {
	jobFile, err := StageJobFile(t.TempDir(), t.TempDir())
	if err != nil || jobFile != "" {
		t.Fatalf("StageJobFile() = %q, %v", jobFile, err)
	}
}

func TestCheckJobFile(t *testing.T) {
	for _, tc := range []struct {
		name            string
		jobFile         string
		gpuCount        int
		usesCoordinator bool
		wantError       bool
	}{
		{name: "single GPU", gpuCount: 1},
		{name: "multi-GPU native", gpuCount: 2, wantError: true},
		{name: "multi-GPU native with file", jobFile: "job", gpuCount: 2},
		{name: "multi-GPU coordinator", gpuCount: 2, usesCoordinator: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckJobFile(tc.jobFile, tc.gpuCount, tc.usesCoordinator)
			if tc.wantError != (err != nil) {
				t.Fatalf("CheckJobFile() = %v, want error %v", err, tc.wantError)
			}
		})
	}
}

func TestCheckpointProcessTreePersistsStateAfterEveryProcessCheckpoint(t *testing.T) {
	tempDir := t.TempDir()
	trace := filepath.Join(tempDir, "trace")
	helper := filepath.Join(tempDir, "cuda-checkpoint-helper")
	script := `#!/bin/sh
action=""
pid=""
job_file=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        --action) action="$2"; shift 2 ;;
        --pid) pid="$2"; shift 2 ;;
        --job-file) job_file="$2"; shift 2 ;;
        *) shift ;;
    esac
done
if [ "$job_file" != "$DYNAMO_TEST_JOB_FILE" ]; then
    printf 'job file = %s, want %s\n' "$job_file" "$DYNAMO_TEST_JOB_FILE" >&2
    exit 1
fi
printf '%s %s\n' "$action" "$pid" >> "$DYNAMO_TEST_TRACE"
if [ "$action" = checkpoint ]; then printf '|%s' "$pid" >> "$job_file"; fi
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	originalHelper := cudaCheckpointHelperBinary
	cudaCheckpointHelperBinary = helper
	t.Cleanup(func() { cudaCheckpointHelperBinary = originalHelper })

	liveJobFile := filepath.Join(tempDir, "live-job")
	checkpointDir := filepath.Join(tempDir, "checkpoint")
	if err := os.Mkdir(checkpointDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveJobFile, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, podcontract.CUDAJobFileName), []byte("validation-copy"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DYNAMO_TEST_TRACE", trace)
	t.Setenv("DYNAMO_TEST_JOB_FILE", liveJobFile)

	if _, err := (&Source{JobFile: liveJobFile, CheckpointConcurrency: 2, Devices: []string{"GPU-a", "GPU-b"}}).CheckpointProcessTree(context.Background(), []int{101, 202}, checkpointDir, logr.Discard()); err != nil {
		t.Fatalf("CheckpointProcessTree() error = %v", err)
	}
	traceContent, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(traceContent), "lock 101\nlock 202\ncheckpoint 101\ncheckpoint 202\n"; got != want {
		t.Fatalf("helper call order = %q, want %q", got, want)
	}
	artifact, err := os.ReadFile(filepath.Join(checkpointDir, podcontract.CUDAJobFileName))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(artifact), "initial|101|202"; got != want {
		t.Fatalf("persisted job state = %q, want %q", got, want)
	}
}

func TestSetLiveJobFileOwner(t *testing.T) {
	jobFile := filepath.Join(t.TempDir(), "job-file")
	if err := os.WriteFile(jobFile, []byte("job-state"), 0600); err != nil {
		t.Fatal(err)
	}

	wantUID, wantGID := os.Getuid(), os.Getgid()
	if os.Geteuid() == 0 {
		wantUID, wantGID = 1234, 2345
	}
	if err := SetLiveJobFileOwner(jobFile, wantUID, wantGID); err != nil {
		t.Fatalf("SetLiveJobFileOwner() error = %v", err)
	}

	var stat unix.Stat_t
	if err := unix.Stat(jobFile, &stat); err != nil {
		t.Fatal(err)
	}
	if gotUID, gotGID := int(stat.Uid), int(stat.Gid); gotUID != wantUID || gotGID != wantGID {
		t.Fatalf("job file ownership = %d:%d, want %d:%d", gotUID, gotGID, wantUID, wantGID)
	}
}

func TestSetLiveJobFileOwnerRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("job-state"), 0600); err != nil {
		t.Fatal(err)
	}
	jobFile := filepath.Join(dir, "job-file")
	if err := os.Symlink(target, jobFile); err != nil {
		t.Fatal(err)
	}

	if err := SetLiveJobFileOwner(jobFile, os.Getuid(), os.Getgid()); err == nil {
		t.Fatal("SetLiveJobFileOwner() accepted a symlink")
	}
}

func TestJobFileFromCheckpointRejectsSymlink(t *testing.T) {
	checkpointDir := t.TempDir()
	target := filepath.Join(checkpointDir, "target")
	if err := os.WriteFile(target, []byte("job-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(checkpointDir, podcontract.CUDAJobFileName)); err != nil {
		t.Fatal(err)
	}

	_, err := JobFileFromCheckpoint(checkpointDir)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected symlink artifact to be rejected, got %v", err)
	}
}

func TestPrepareLiveJobFileReplacesMutatedState(t *testing.T) {
	staged := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	live := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	if err := os.WriteFile(staged, []byte("capture-time-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live, []byte("longer-mutated-restore-state"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := prepareLiveJobFile(staged, live); err != nil {
		t.Fatalf("prepareLiveJobFile() error = %v", err)
	}
	content, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "capture-time-state" {
		t.Fatalf("live content = %q", content)
	}
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("live mode = %o, want 600", got)
	}
}

func TestPrepareLiveJobFileKeepsRestoreTargetsIsolated(t *testing.T) {
	staged := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	if err := os.WriteFile(staged, []byte("capture-time-state"), 0600); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	second := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	if err := prepareLiveJobFile(staged, first); err != nil {
		t.Fatal(err)
	}
	if err := prepareLiveJobFile(staged, second); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, []byte("first-restore-mutated-state"), 0600); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "capture-time-state" {
		t.Fatalf("second restore content changed to %q", content)
	}
}

func TestPrepareLiveJobFileRejectsSymlinkDestination(t *testing.T) {
	staged := filepath.Join(t.TempDir(), podcontract.CUDAJobFileName)
	if err := os.WriteFile(staged, []byte("capture-time-state"), 0600); err != nil {
		t.Fatal(err)
	}
	destinationDir := t.TempDir()
	target := filepath.Join(destinationDir, "target")
	if err := os.WriteFile(target, []byte("must-not-change"), 0600); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(destinationDir, podcontract.CUDAJobFileName)
	if err := os.Symlink(target, live); err != nil {
		t.Fatal(err)
	}

	if err := prepareLiveJobFile(staged, live); err == nil {
		t.Fatal("expected symlink destination to be rejected")
	}
	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "must-not-change" {
		t.Fatalf("symlink target changed to %q", content)
	}
}

func TestReviveSourceRestoresAllRanksBeforeUnlockUsingLiveJob(t *testing.T) {
	for _, fail := range []bool{false, true} {
		dir := t.TempDir()
		t.Setenv("RANK_STATE", dir)
		helper := filepath.Join(dir, "helper")
		job := filepath.Join(dir, "live-job")
		t.Setenv("EXPECTED_JOB", job)
		for _, pid := range []string{"41", "42"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, pid), []byte("checkpointed"), 0600))
		}
		t.Setenv("FAIL_SECOND", strconv.FormatBool(fail))
		require.NoError(t, os.WriteFile(helper, []byte(`#!/bin/sh
set -eu
case "$1" in
  --get-state) test "$4" = --job-file && test "$5" = "$EXPECTED_JOB"; cat "$RANK_STATE/$3";;
  --action)
    test "$5" = --job-file && test "$6" = "$EXPECTED_JOB"
    echo "$2 $4" >>"$RANK_STATE/trace"
    case "$2" in
      restore) if [ "$4" = 42 ] && [ "$FAIL_SECOND" = true ]; then exit 1; fi; echo locked >"$RANK_STATE/$4";;
      unlock) echo running >"$RANK_STATE/$4";;
    esac;;
esac
`), 0700))
		err := ReviveSource(t.Context(), []int{41, 42}, helper, job, time.Minute, logr.Discard())
		trace, readErr := os.ReadFile(filepath.Join(dir, "trace"))
		require.NoError(t, readErr)
		if fail {
			require.Error(t, err)
			require.Equal(t, "restore 41\nrestore 42\n", string(trace))
		} else {
			require.NoError(t, err)
			require.Equal(t, "restore 41\nrestore 42\nunlock 41\nunlock 42\n", string(trace))
		}
	}
}

// writeRankHelper fakes the helper for processes whose GPU state lives in dir, one
// file per PID. A restore sleeps for the seconds in dir/delay-<pid>, if any.
func writeRankHelper(t *testing.T, dir string, states map[int]string) string {
	t.Helper()
	t.Setenv("RANK_STATE", dir)
	for pid, state := range states {
		require.NoError(t, os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)), []byte(state), 0600))
	}
	helper := filepath.Join(dir, "helper")
	require.NoError(t, os.WriteFile(helper, []byte(`#!/bin/sh
set -eu
case "$1" in
  --get-state) cat "$RANK_STATE/$3";;
  --action)
    echo "$2 $4" >>"$RANK_STATE/trace"
    case "$2" in
      restore) if [ -f "$RANK_STATE/delay-$4" ]; then sleep "$(cat "$RANK_STATE/delay-$4")"; fi; echo locked >"$RANK_STATE/$4";;
      unlock) echo running >"$RANK_STATE/$4";;
    esac;;
esac
`), 0700))
	return helper
}

// A large source takes longer than any one call: the bound applies to each call,
// not to the whole revival.
func TestReviveSourceBoundsEachCallNotTheRevival(t *testing.T) {
	dir := t.TempDir()
	states := map[int]string{}
	var pids []int
	for pid := 51; pid <= 58; pid++ {
		pids = append(pids, pid)
		states[pid] = StateCheckpointed
		require.NoError(t, os.WriteFile(filepath.Join(dir, "delay-"+strconv.Itoa(pid)), []byte("0.2"), 0600))
	}
	helper := writeRankHelper(t, dir, states)

	start := time.Now()
	require.NoError(t, ReviveSource(t.Context(), pids, helper, "", time.Second, logr.Discard()))
	require.Greater(t, time.Since(start), time.Second)
}

// NVIDIA does not define the state an interrupted restore leaves, so an expired
// call ends the revival without unlocking anything or retrying.
func TestReviveSourceFailsWhenACallExpires(t *testing.T) {
	dir := t.TempDir()
	helper := writeRankHelper(t, dir, map[int]string{61: StateCheckpointed, 62: StateCheckpointed})
	require.NoError(t, os.WriteFile(filepath.Join(dir, "delay-62"), []byte("30"), 0600))

	err := ReviveSource(t.Context(), []int{61, 62}, helper, "", 200*time.Millisecond, logr.Discard())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	trace, readErr := os.ReadFile(filepath.Join(dir, "trace"))
	require.NoError(t, readErr)
	require.Equal(t, "restore 61\nrestore 62\n", string(trace))
}
