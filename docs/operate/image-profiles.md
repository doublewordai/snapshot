<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Compare a Snapshot with an Updated Image

Use this guide to find which image changes affect a saved worker. The worker
can close a Python module before capture and keep its code in memory. After
restore, it can import a different module for the first request. Changes to
either file can cause a problem, even when CRIU can reopen every descriptor.

`snapshot-image-diff` compares local OCI images and prints a JSON report.
`snapshot-image-profile` collects optional observations for a specific
snapshot. Neither command authorizes a restore, changes the agent's
compatibility checks, or edits the snapshot.

## Choose the Evidence

The report distinguishes four sources of evidence. A path can occur in
several of them.

| Evidence | When the observer includes a path |
| --- | --- |
| `preCheckpoint` | From arming the source observer before worker startup through CRIU's `post-dump` notification. The source is still stopped at this boundary. |
| `criu` | CRIU references a path on the root mount in the saved images. This includes executables, open files, file mappings, working directories, and linked remaps. |
| `postRestore` | From CRIU's `post-restore` notification, before tasks resume, until your test harness confirms a correct response. |
| `startup` | A legacy `worker_prefetch.py profile` run observed the path. Its timing relative to capture is unknown. |

For an existing snapshot, go directly to [Compare the Images](#compare-the-images).
A new restore can supply post-restore evidence for that snapshot. You cannot
recover its pre-checkpoint history from the CRIU images alone.

## Prepare the Tools

From the repository root on Linux, build both commands with Go.

```bash
make -C agent image-profile-tools
```

Use a trusted, isolated worker. Keep the observer outside the process tree
that CRIU captures. The observer needs access to the following inputs.

| Input | Required value |
| --- | --- |
| `oci_store` | Local directory with `blobs/sha256` containing the original manifest, config, and every layer. |
| `source_manifest_digest` | Full `sha256:` digest of the original Linux platform manifest. Use the original image for both observations. |
| `source_root` and `restore_root` | Dedicated merged root of each container, with its own Snapshot control volume mounted. A stable `/proc/<host-pid>/root` handle works with sufficient permissions. |
| `profile_dir` | Private directory outside both roots. Use a new output file for each run. |

The observer pins the root and control volume before it reads the image.
It opens directory handles with `openat2` and uses one inotify
watch per image directory on the root mount. It also watches the control
volume and the phase directory. Allow access to `/proc/self/fd` and enough
inotify watches. Verify that your filesystem delivers local open and read
events. The observer decompresses and verifies all source layers before it
signals readiness. Allow time for that step.

### Enable the Boundaries

Use a matching agent and `nsrestore` from this checkout. For an isolated
test installation, set `daemonset.profileImageAccesses` to `true` in the
[Helm values](../reference/helm-values.md#agent-daemonset-and-access).
This sets `SNAPSHOT_PROFILE_IMAGE_ACCESSES=1` on the node agent. The agent
passes its environment to `nsrestore`. If you run the agent without Helm,
set the same environment variable directly.

The default is off. The setting applies to every agent in the installation.
An agent sends signals only to an armed observer. Start the observer
separately for each test.

Use a test harness that controls when the worker and restore start. The
harness must make each root available before releasing that container.
For example, start the observer between container creation and start in an
isolated runtime harness. If the restore proxy already started, the agent
can race the observer. Repeat with a new container if you missed the start.
The agent never waits for the observer.

## Collect the Source Profile

Start this command before the application opens its image files. Run the
workload from a separate process after the command prints
`armed pre-checkpoint` on standard error.

```bash
agent/bin/snapshot-image-profile \
  --phase pre-checkpoint --root "$source_root" \
  --store "$oci_store" --source "$source_manifest_digest" \
  --output "$profile_dir/pre.json"
```

Initialize the worker and take the snapshot as usual. The observer stops
counting at `post-dump`, even if the source resumes serving. It writes the
profile only after PageBroker confirms publication. If the agent retries
the dump, the first boundary can describe a different state. The observer
discards that run even if the next dump succeeds.

## Collect the Restore Profile

Arm a second observer before restoring the same snapshot on its original
image. Use a fresh destination for each run.

```bash
agent/bin/snapshot-image-profile \
  --phase post-restore --root "$restore_root" \
  --store "$oci_store" --source "$source_manifest_digest" \
  --output "$profile_dir/post.json"
```

Wait for `armed post-restore` on standard error. Restore the worker, then
exercise representative requests. Include lazy imports, different input
shapes, and features that load plugins or kernels. Verify the responses
came from the restored worker. After verification, have the harness run
the following command from another process.

```bash
agent/bin/snapshot-image-profile --root "$restore_root" --verified
```

`--verified` signals the observer. It does not run a request or check its
answer. Wait for the observer itself to exit successfully. It requires
the CRIU boundary, CRIU success, and the agent's `restore-complete` signal
before it accepts verification. If you call `--verified` too soon, it exits
with an error and leaves the window open. Wait for a verified response
before retrying. A restore failure or a cold start ends the observation
without a profile.

Both observers accept `--timeout` as a Go duration. The default is 30
minutes, including source image verification. Interrupt the observer on
failed requests. A timeout or cancellation leaves the observation incomplete.

## Compare the Images

Set `snapshot_dir` to a completed local copy of the container artifact with
`manifest.yaml` and the CRIU images. Supply the updated platform manifest
digest in `target_manifest_digest`. Both images can share the local store.
For separate stores, add `--target-store "$target_store"`.

```bash
agent/bin/snapshot-image-diff \
  --snapshot "$snapshot_dir" --store "$oci_store" \
  --source "$source_manifest_digest" --target "$target_manifest_digest" \
  --profile "$profile_dir/pre.json" --profile "$profile_dir/post.json"
```

Omit any unavailable profile. Repeat `--profile` for additional runs.
The tool takes the union within each phase. You can also supply raw
`worker_prefetch.py profile` JSON files from the same source, workload,
launch, and tool. A budgeted prefetch plan omits paths and is invalid here.

The source must match the snapshot image ID through its manifest, config,
or a unique Linux architecture entry in a local index. The last case needs
the index blob and the snapshot's CPU architecture. The tool checks blob
sizes and digests and verifies the uncompressed layer digests.

The tool applies whiteouts and opaque directories in layer order. It
compares content, file type, mode, owner, group, modification time, extended
attributes, device numbers, symbolic links, and hard-link groups. Lookup
dependencies include parent directories and symlink targets. Recompression
alone does not change a file. A changed eStargz index or landmark still
appears in the report.

## Interpret the Report

Exit status zero means the comparison finished. Check `recommendation`
before drawing a conclusion. The first matching row applies.

| Recommendation | Decision rule |
| --- | --- |
| `recapture` | The platform or runtime configuration changed, or at least one changed path matches a dependency from any source. |
| `review` | Changes affect only unobserved paths, a phase has no paths, a path cannot be resolved, or some observed accesses cannot be matched to the image. |
| `reuse-candidate` | All three timed sets have evidence, all lookups resolved, and the merged trees, platform, and runtime configuration match. |

An unphased profile can trigger `recapture`. It cannot fill a missing
phase. This is stricter than the original offline comparison.

The report contains the following fields.

| Fields | Meaning |
| --- | --- |
| `contentUID`, `container`, `source`, `target` | Snapshot identity and the two platform digests. |
| `platformChanged`, `configChanged` | Changes to the OCI platform and the image's `config` object. The report omits configuration values. |
| `profiles`, `preCheckpointPaths`, `criuPaths`, `postRestorePaths`, `startupPaths` | Profile count and distinct input paths per source. |
| `changed`, `changedPreCheckpoint`, `changedCRIU`, `changedPostRestore`, `changedStartup` | Number of changed paths and matches by evidence source. The matches can overlap. |
| `unobserved` | Changed paths that have no matching observation. |
| `missingPhases` | Phases with no input paths, including an empty observed window. |
| `unmatched` | Observed events without an image entry. The observer omits the filenames. Kernel event coalescing can affect this count. |
| `unresolved` | Source paths that cannot be resolved, including paths hidden by mounts. |
| `changes` | Sorted paths, change kind (`added`, `modified`, or `removed`), and the four evidence flags. |

For example, a changed module first imported during a request can produce
the following entry in `changes`.

```json
{
  "path": "/app/attention.py",
  "kind": "modified",
  "preCheckpoint": false,
  "criu": false,
  "postRestore": true,
  "startup": false
}
```

This change alone triggers `recapture`. Conversely, a previously absent
plugin may change future lookup behavior. Its addition requires review
even when none of the observed files changed.

## Profile Format and Failure Handling

The tools use local JSON files with these fields.

| Field | Meaning |
| --- | --- |
| `format` | `snapshot-image-access/v1`. |
| `phase` | `pre-checkpoint` or `post-restore`. |
| `snapshotID` | SHA-256 digest of the content UID, container name, UTC creation time in RFC3339Nano, and normalized source image ID, separated by NUL bytes. |
| `source`, `run` | Original platform manifest digest and a fresh run identifier. |
| `paths` | Map from image-relative paths to zero-based source layer indexes. |
| `complete`, `unmatched` | Successful end of the requested window and the optional count of unmatched events. |

Treat profiles as sensitive. They contain filenames. The observer creates
a private temporary file and links it to the output without overwriting an
existing file. The output directory must support hard links. The snapshot
ID prevents accidental mixing of captures. It does not authenticate an
untrusted profile.

The observer creates `image-profile-pre-checkpoint` or
`image-profile-post-restore` in the control volume after installing its
watches. The agent opens only an armed directory. CRIU callbacks create a
`boundary-<snapshotID>` file there. On capture, `success` requires the
first dump and its publication to succeed. On restore, `success` means
that CRIU returned successfully. The observer also waits for the agent
to publish `restore-complete`. The observer orders these events and file
accesses on one inotify queue. The harness adds `verified` after checking
responses. A `failed` marker invalidates the run.

The following conditions require action.

| Symptom | Action |
| --- | --- |
| No boundary before timeout | Check both binaries, the agent environment, the root and control mount, and when the harness released the worker. |
| Observer cannot arm | Check permissions, inotify limits, and stale phase directories. Use a fresh control volume for a retry. |
| Lost watch, queue overflow, failed attempt, or dump retry | Repeat the entire phase. The observer does not publish a partial result. |
| Wrong snapshot, source, phase, layer, or duplicate run | Supply original files from distinct runs of the same snapshot. The comparison exits with an error. |
| Missing or corrupt image data | Supply the pinned platform blobs and complete snapshot. Keep the existing restore policy in place. |

The observer removes its protocol files on normal exit. After a crash,
discard the isolated control volume. Never remove an active worker's
control files. Set `daemonset.profileImageAccesses` to `false` or remove
the environment setting to disable the hooks.
Profiles outside the worker remain under your retention policy.

## Coverage Limits

Linux inotify reports successful opens and reads on watched directories.
It cannot prove which process issued an event. Other processes that use
the same filesystem can add observations. It can miss failed lookups,
metadata probes, accesses through existing memory mappings, and paths a
different request would take. A symlink can resolve before notification.

The observer skips nested mounts. It cannot validate external weights,
Secrets, driver mounts, or live volume contents. A writable overlay can
hide an image file at the same path. The comparison describes the two
images and cannot reconstruct every version read during startup. Keep the
worker root and mount layout stable during qualification.

## Run the CPU Integration Test

The test requires Linux, CRIU with unprivileged support, user namespaces,
`unshare`, `ip`, and Python 3. It runs in a disposable PID, mount, network,
IPC, UTS, and user namespace. Only the isolated loopback interface changes.
Run these commands from the repository root.

```bash
(
  set -eu
  tmp=$(mktemp -d)
  test -d "$tmp" || exit 1
  trap 'rm -f "$tmp/profile.test" && rmdir "$tmp"' EXIT
  go test -tags=profileintegration -c -o "$tmp/profile.test" ./agent/internal/imagediff
  unshare --user --map-root-user --mount --net --ipc --uts --pid \
    --fork --mount-proc -- sh -ec '
      ip link set lo up
      exec "$1" -test.timeout=30s -test.run="^TestCRIUImageProfile$" -test.v
    ' sh "$tmp/profile.test"
)
```

The test dumps and restores a Python process with CRIU. It checks a file
closed before capture, a descriptor kept open, and a file first read after
restore. It verifies the result before closing the observation window.
Separate tests cover the comparison with binary CRIU fixtures. The CPU
test does not exercise Kubernetes, GPU restoration, or inference.

## Next Steps

- [Architecture](../overview/architecture-overview.md#compatibility-gates) - Check the restore gates.
- [Workload Contract](../reference/workload-contract.md) - Review the worker's readiness and restore signals.
