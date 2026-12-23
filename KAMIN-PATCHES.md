# Patches carried by this fork

`kamin/main` is upstream [ai-dynamo/snapshot](https://github.com/ai-dynamo/snapshot)
`v0.4.0` (`5514f412`) plus the commits below. Nothing else differs from
upstream. The numbers are those the patches had on the `v0.3.0` line, so that
both lines can be compared; the order here is the order of the commits. Every
patch is meant to go upstream, the CRIU patch to CRIU; the fork exists until
they are merged there.

Status as of 2026-12-24.

| # | Commit | Change | Upstream at `v0.4.0` |
|---|--------|--------|----------|
| CI | `dbd4aee8` | the fork's release and check workflows | fork only |
| 14 | `5f3b6868` | chart values `daemonset.priorityClassName`, `operator.priorityClassName` | not covered |
| 4 | `8dc91a98` | chart value `daemonset.restoreProxy.enabled` | not covered |
| 10 | `a29ea70d` | build CRIU with a patch that picks another link remap name when the name is taken | not covered, in CRIU either |
| 3 | `2b8b64fc` | CRIU LZ4 memory page compression and parallel decoding | not covered |
| 5 | `b7d5511c` | capture a Pod's containers one after the other | not covered |
| 11 | `4e270e32` | give a source Pod to one capture at a time | partly: one capture per container |
| 2 | `6104bf20` | take the restore Pod's IP from its sandbox before kubelet publishes it | not covered |
| 1 | `5e9e5ccd` | restore one Pod's containers from several PodSnapshots (`nvidia.com/restore-from-map`) | not covered |
| 6, 7, 8 | `dbcc21f9`, `15b65078`, `dc8d5a3f` | end a restore that will not run, tell the outcomes apart, and claim a container before touching it | other mechanisms for other Pods, see below |
| 9 | `cec8458b` | restore only into a container started with the snapshot's inputs (`nvidia.com/restore-match-inputs`) | not covered |
| 1, 2 | `fix(api,agent): reject restore-from-map in group restore and tighten guards` | corrections to patches 1 and 2, and to the race tests of 8. Listed by title: a commit cannot name itself | as above |
| 12, 13 | none | PageBroker CustomStorage per Pod, and no MIG devices in PageBroker | **left out**, see [Patches left out](#patches-left-out) |

## What must not be mixed

Three rules hold the restore patches (1, 6 to 9) together:

- **One switch.** Everything they change in the agent's restore path depends on
  `usesRestoreClaim(pod)`: the Pod has `nvidia.com/restore-from-map`. All other
  restore Pods run upstream's code: the restore proxy, results in
  `/tmp/snapshot-status`, retries, cold start in place, restoring again. Patch 9
  is the exception: it applies to every restore Pod that asks for it, except
  those of a group.
- **Upstream's tests hold.** No assertion of an upstream Go or chart test was
  changed. One e2e assertion was: it lists every field of
  `status.source.pod`, and patch 9 adds one.
- **One restore per Pod.** A restore-from-map Pod gets one attempt at one
  restore. Upstream's features that start a second one are refused or ignored
  for it (patch 1), because its containers may already run the workload.

## Patches left out

Patches 12 (`nvidia.com/snapshot-custom-storage`, a per-Pod opt-in for
PageBroker's GPU CustomStorage, and a check of the mapped `libcuda.so`) and 13
(PageBroker keeps off MIG devices) of the `v0.3.0` line are not here. Both
matter only where CustomStorage can work at all, which takes a user-mode driver
615 or newer in PageBroker. Without one PageBroker reports CustomStorage as
unavailable, and every capture takes the driver-managed path.

So, until they are back:

- Do not give PageBroker a 615 or newer user-mode driver, a
  forward-compatibility one included. It would switch every Pod on that node to
  CustomStorage, and a workload that maps an older `libcuda.so` hangs in
  `cuCheckpointProcessLock`.
- Before any node moves to driver 615 or newer, port both patches. They are
  `f5a071be`, `b8fdc6ec`, `2caacfaa`, `14ccd0a5` (12) and `6bc195b5`, `3c2d0dad`
  (13) on the `v0.3.0` line.

The annotation `nvidia.com/snapshot-custom-storage` has no effect here.

## Operating notes

- **Replacing an agent.** An agent that stops during a restore leaves that
  restore unfinished. The next one does not repeat it in a restore-from-map Pod:
  it ends the container, which then starts without a restore, and reports
  `RestoreFailed`. Whoever counts failed restores against a snapshot counts this
  one. Before you replace a node's agent, check that no restore-from-map Pod on
  the node is restoring. Any change to `config.*` restarts every agent.
- **Order of an upgrade.** Apply the CRDs, then the operator and the agents, and
  only then create Pods with annotations the old agent does not know. Pods
  restored by a `v0.3.0-kamin.6` agent are recognised by their control volume:
  a container that starts again starts without a restore, and the Pod's
  condition stays.
- **Going back to `v0.3.0-kamin.6`.** Keep the newer CRDs: every field added is
  optional. A snapshot taken by this version has a manifest the old agent has
  not been tested with, so take snapshots again after going back.
- **Chart values.** `v0.4.0` rejects `pageBroker.transferBufferCount` and
  `pageBroker.transferChunkBytes`; remove them before the upgrade.

## Releases

A release is a tag `v<upstream>-kamin.<n>` on a `kamin/main` commit:
`<upstream>` is the upstream release the branch is built on, `<n>` counts the
fork's releases on it from 1. The tag publishes, to this repository's GHCR
namespace:

- the images `ghcr.io/fishaudio/snapshot/{agent,operator,pagebroker}:v<upstream>-kamin.<n>`,
  linux/amd64. They are the images the branch push built for that commit, tagged
  again, so the version tag and the commit tag have the same digest;
- the chart `oci://ghcr.io/fishaudio/snapshot/charts/snapshot`, version
  `<upstream>-kamin.<n>`, appVersion `v<upstream>-kamin.<n>`. Its image
  repositories default to `ghcr.io/fishaudio/snapshot/*` and its image tags to
  appVersion, so a chart installs the images of its own version. The chart in
  git stays as upstream ships it; `.github/kamin/package-chart.sh` makes these
  changes in a staged copy.

Every push to `kamin/main` also publishes the images under the 12-character
commit, for trying a commit before it is released.

### Release candidates

A tag `v<upstream>-kamin.<n>-rc.<m>` publishes a release candidate the same way.
Try it on a node first; when it needs no fix, tag the same commit
`v<upstream>-kamin.<n>`, which gives the release the candidate's digests.

Always give Helm and every other tool the exact version. In SemVer order
`0.4.0-kamin.1-rc.1` is **newer** than `0.4.0-kamin.1`: a prerelease is compared
field by field, and `1-rc` is not a number, so it sorts after `1`. A version
range, or a tool that looks for the latest version, picks the candidate over
the release.

```sh
helm upgrade --install snapshot oci://ghcr.io/fishaudio/snapshot/charts/snapshot \
  --version 0.4.0-kamin.1 --namespace <namespace>
```

### Cutting a release

1. Push the commit to `kamin/main` and wait for its `kamin release` run to
   succeed: the release reuses that run's images.
2. Tag the same commit and push the tag:

   ```sh
   git tag -a v0.4.0-kamin.1-rc.1 -m "v0.4.0-kamin.1-rc.1" <commit>
   git push fishaudio v0.4.0-kamin.1-rc.1
   ```

3. The tag's `kamin release` run checks that the commit is on `kamin/main`, tags
   the commit's images with the version (it builds them only if they are
   missing), pushes the chart, reads it back and checks the images it names.
4. From outside, without credentials, check that the chart and the images can be
   pulled and that each version tag has the digest of its commit tag:

   ```sh
   helm show chart oci://ghcr.io/fishaudio/snapshot/charts/snapshot --version 0.4.0-kamin.1-rc.1
   helm template snapshot oci://ghcr.io/fishaudio/snapshot/charts/snapshot \
     --version 0.4.0-kamin.1-rc.1 | grep -o 'ghcr.io/fishaudio/snapshot/[a-z]*:[^" ]*' | sort -u
   docker buildx imagetools inspect ghcr.io/fishaudio/snapshot/agent:v0.4.0-kamin.1-rc.1
   ```

Do not publish a GitHub Release for the tag: upstream's `release.yaml` runs on
`release: published` and would try to publish to upstream's registry.

### Moving to a newer upstream

Rebuild the branch on the new upstream tag: apply the patches still needed, drop
those upstream has merged, keep the CI commit and this file, and start the count
again. Update this file in the same change. A change is described in
`changelog.d/unreleased/`; upstream's `CHANGELOG.md` is left alone.

## 14. Chart: `priorityClassName`

Commit `5f3b6868`. New on this line.

- **What**: `daemonset.priorityClassName` and `operator.priorityClassName` set
  the PriorityClass of the agent and operator Pods. Empty by default, which
  leaves the field out.
- **Why**: without one, a node under pressure can evict or preempt the agent,
  and restores on it stop.
- **Tests**: chart `tests/priority_class_test.yaml`.

## 4. Chart: `daemonset.restoreProxy.enabled`

Commit `8dc91a98`.

- **What**: `false` leaves the NRI socket out of the agent DaemonSet, so the
  agent is not called for every container created on the node, and restores
  without the restore proxy as on a node without NRI. Default `true`. The schema
  takes only a boolean: the string `"false"` would leave the proxy on.
- **Restore-from-map Pods** never get the proxy, whatever this value is
  (patch 1). The value still matters for all other restore Pods.
- **Tests**: chart `tests/restore_proxy_test.yaml`.
- **Upstream**: `daemonset.nriHostNamespace` limits which Pods get the proxy but
  cannot turn it off.

## 10. Pick another link remap name when the name is taken

Commit `a29ea70d`.

- **What**: the agent image's CRIU stage applies the patches in
  `agent/criu-patches/` to `CRIU_REF`, in file name order, and fails the build
  if one does not apply. `CRIU_REF` defaults, in `agent/Dockerfile` only, to the
  `criu-dev` commit `b64199c8`, not to the moving branch. The one patch makes
  CRIU try `link_remap.<id>.1`, `.2` and so on, up to 64 more names, when
  `link_remap.<id>` is taken, where it failed the dump before.
- **Why**: `<id>` is counted per dump, so two dumps of near-identical process
  trees pick the same names. The containers of one Pod share `/dev/shm`, and a
  POSIX named semaphore, such as a lock of Python's multiprocessing, is saved as
  a link remap there. The dump of the second such container then failed with
  `Can't link remap to /dev/shm/sem.XXXXXX: File exists`. The dumps need not
  overlap, since a dump that ends its tasks keeps its link remaps.
- **Old and new snapshots**: a restore reads the name from the image and never
  derives it, and the patch does not touch restore. Snapshots taken before the
  patch restore with it, and the other way round.
- **Tests**: `.github/kamin/criu-link-remap-test.sh`, run as root by the
  `kamin checks` workflow: builds CRIU without the patch and takes the patched
  one from the agent Dockerfile's own CRIU stage, dumps and restores processes
  holding such a semaphore with both, in both directions, one after the other
  and three pairs at once. The test needs CRIU to run for real, so it runs only
  in that workflow.
- **Upstream**: goes to
  [checkpoint-restore/criu](https://github.com/checkpoint-restore/criu) with a
  zdtm test. Once a CRIU release has it, drop the patch, and the Dockerfile's
  patch step if no other patch is left.

## 3. LZ4 memory page compression and parallel decoding

Commit `2b8b64fc`.

- **What**: `config.criu.compress` (default `false`) and
  `config.criu.compressBlockBytes` (default `0`, CRIU's size) apply on dump;
  `config.criu.decompressThreads` (default `1`; `0` lets CRIU choose) applies on
  restore and comes from the restoring agent. The image builds CRIU with
  `liblz4-dev`, ships `liblz4-1`, and the build fails when the bundled CRIU does
  not find `liblz4` in the bundle. At startup the agent asks CRIU for
  `mem_compression`, and fails a checkpoint that asks for compression where CRIU
  cannot do it, before the source is touched. The defaults leave dump and
  restore requests as they were.
- **Changed for `v0.4.0`**: `decompressThreads` also goes into the group restore
  request; the check of the bundle is new.
- **Tests**: `criu/compression_test.go`, `executor/compression_test.go`,
  `controller/{restore_request,group_restore_store}_test.go`,
  `types/config_test.go`, chart `tests/config_test.yaml`.
- **Upstream**: [#573](https://github.com/ai-dynamo/snapshot/issues/573) is
  about compressing the GPU payload in PageBroker and leaves CRIU images as they
  are, so the two complement each other.

## 5. Capture a Pod's containers one after the other

Commit `b7d5511c`.

- **What**: the crash sweep of a checkpoint skips containers that another Ready
  work order (PodSnapshotContent) of the same Pod incarnation captured. A
  container whose capture failed is not skipped.
- **Why**: the container the first dump ended has exited 137. The next capture's
  sweep read that as a crash, and killed every container left running, the one
  about to be captured included.
- **Changed for `v0.4.0`**: the same check of a Pod group member uses it too.
- **Tests**: `podsnapshotcontent_test.go`
  (`TestFailCheckpointOnContainerExit_IgnoresContainerAnotherWorkOrderCaptured`,
  `..._StillFailsOnContainerWhoseCaptureFailed`).

## 11. Give a source Pod to one capture at a time

Commit `4e270e32`.

- **What**: a checkpoint claims the whole Pod, in memory, right before its first
  step that changes the workload. A second one is refused there, with its source
  as it was found, and waits. Once a checkpoint started, its work order stays
  the Pod's owner until the informer cache shows it done, so the next capture's
  crash sweep (patch 5) always sees the previous outcome. A deleted work order
  wakes the Pod's other ones.
- **Why**: each work order runs on its own queue key, and the owner of the Pod
  was recomputed from the cache on every pass (oldest first, then by name;
  timestamps have one-second resolution). A sibling created in the same second
  whose name sorts first could choose itself while the first one dumped. The two
  dumps then collide on what the containers share, and one reads as a crash to
  the other.
- **Changed for `v0.4.0`**: upstream now claims the container being captured
  (`capturingContainers`). This patch adds a claim of the Pod, keyed by its UID,
  to the same map, instead of the separate table it had before. It leaves
  upstream's claim as it is, since one of its tests holds that a capture claims
  only its source container.
- **Tests**: `capture_claim_test.go`.

## 2. Take the restore Pod's IP from its sandbox

Commit `6104bf20`, as proposed in
[#1169](https://github.com/ai-dynamo/snapshot/pull/1169).

- **What**: with `config.criu.tcpEstablished` (the default), when the API has no
  Pod IP yet, the restore preflight reads the one kubelet will publish from the
  Pod's newest sandbox through CRI. The API's IP stays the first choice. A pass
  that finds none asks again every 100 ms, for at most 5 s from the Pod's first
  wait, without writing conditions or events. Before a restore with a sandbox's
  IP the agent checks that the destination container belongs to that sandbox.
  Host-network Pods and vCluster tenants wait for the API as before. A pass that
  finds its Pod deleted or replaced forgets the wait.
- **Why**: the preflight waited for `status.podIP`, which kubelet sets at its
  next relist, up to a second later, and on a node without NRI nothing requeued
  the Pod until the next status update. Both add directly to restore time.
- **Changed for `v0.4.0`**: this is the version proposed upstream, which adds the
  order of sandboxes and the check of the container's sandbox.
- **Tests**: `controller/pod_ip_test.go`, `runtime/pod_ips_test.go`.

## 1. Restore one Pod's containers from several PodSnapshots

Commit `5e9e5ccd`.

- **What**: the annotation `nvidia.com/restore-from-map`, comma-separated
  `destination=snapshot` pairs, at most 8. The agent runs the preflight once per
  PodSnapshot (a terminal error fails the Pod, a pending one keeps it pending),
  then restores every destination in parallel from its own artifact.
  `podcontract.Request.SnapshotMappings`, the operator's source Job check,
  `snapshotctl restore` and the e2e helpers know it. The contract is in
  [Restore from Several PodSnapshots](docs/reference/restore-pod-contract.md#restore-from-several-podsnapshots).
- **Why**: a PodSnapshot checkpoints one container, and a restore Pod could name
  one PodSnapshot. A Pod whose GPU containers are checkpointed separately, such
  as the prefill and decode containers of a disaggregated unit, could not be
  restored as one Pod.
- **Changed for `v0.4.0`**: what upstream added around a restore is off for
  these Pods, whose containers run an entrypoint that waits for the restore and
  can start the workload itself:

  | Upstream feature | In a restore-from-map Pod |
  |---|---|
  | restore proxy | never injected and never looked for, on any node |
  | `config.restore.defaultRetryLimit` | does not apply |
  | `nvidia.com/restore-retry-limit` above 0, or malformed | the restore is refused, and `podcontract.Validate` refuses the Pod |
  | `nvidia.com/restore-failure-policy` other than `fail` | the same; a cold start record on the Pod is ignored |
  | the annotations of a Pod group restore | the restore is refused, whether or not the agent restores groups; `podcontract`'s group functions refuse the Pod, so the operator never takes it into a group |
  | restoring again after a container restart | off |
  | `refresh-environment` in the control directory | not written: nothing reads it, and it can hold Secret values |

- **Tests**: `restore_from_map_test.go`, `nri/plugin_test.go`,
  `podcontract/{protocol,restore_pod}_test.go`, `snapshotctl/restore_test.go`,
  `protocol/source_job_test.go`.
- **Upstream**: the Pod group API restores one member snapshot per Pod and does
  not cover this. A new annotation is a public API and needs an approved issue,
  likely a SNEP.

## 6, 7, 8. End, tell apart, and claim

Commits `dbcc21f9` (the contract in `api/podcontract`), `15b65078` (the agent,
the chart, the docs) and `dc8d5a3f` (the race tests). They were three patches on
the `v0.3.0` line; on `v0.4.0` they touch the same lines, so they are one
change.

- **What**, for restore-from-map Pods only:
  - **End (6)**: a restore that is refused, fails its preflight, or whose
    PodSnapshots are not ready within `config.restore.snapshotWaitSeconds`
    (default `60`, `0` waits without a limit, counted from the first destination
    container's start) ends its destination containers at once:
    `restore-failed`, then a kill, then the condition. Containers that start
    later are ended when they do.
  - **Tell apart (7)**: `RestoreSnapshotNotReady`, `RestoreEndedByWorkload` and
    `RestoreClaimedByWorkload` say that no restore ran and nothing is wrong with
    the snapshot. Whoever counts failures against a snapshot can leave them out.
  - **Claim (8)**: the agent claims each container before it touches it or its
    GPUs, and before it kills it. See
    [the protocol](#the-restore-claim-protocol).
- **Why**: a container that waits for a restore in its own entrypoint gives up
  after a while and starts the workload. Without a claim, a restore that began
  just then ran into a container that already ran the workload: two copies on
  one GPU. And without an end, a restore that would never run kept the container
  waiting until that limit.
- **Reasons and classification**: these three, and patch 9's
  `RestoreInputsChanged`, are terminal (`Failed`) in
  `podcontract.ClassifyRestoreOutcome`. An agent without them does not know the
  reasons of a Pod that ended this way, and takes its restore up again.
- **Changed for `v0.4.0`**:
  - Upstream moved the results to `/tmp/snapshot-status` in each container. For
    these Pods they stay on the control volume, where the entrypoint looks, and
    the startup gate that `podcontract.Build` adds reads them there.
  - The agent restores only into a container whose claim the same pass created.
    Before, an agent that restarted during a restore ran it again in the same
    container; now it ends the container, which may hold half a restore.
  - It never kills a container without a claim of its own. Before, a claim that
    failed, on a full or read-only volume, still led to a kill.
  - `nsrestore` is unchanged, and nobody removes a result.
  - Pods with `nvidia.com/restore-from` are no longer ended on a refusal, and
    `snapshotWaitSeconds` does not apply to them. Upstream has a cold start in
    place for those, and adding `nvidia.com/snapshot-skip-compat-check` reopens
    their refused restore again.
- **Files**: `api/podcontract/{protocol,restore_pod,restore_status}.go`,
  `agent/internal/controller/{restore_claim,restore_end}.go` (new) and one
  branch each in `{controller,compat,restore_again,legacy_restored_pod,restore_from_map}.go`,
  `agent/internal/runtime/control.go` (`ContainerControlDirs`),
  `agent/internal/executor/restore.go`, `agent/internal/types/config.go`, chart
  values, schema and ConfigMap.
- **Tests**: `restore_{claim,end,protocol}_test.go`: every row of the tables
  below, agent and container restarts at every step, results that lag behind the
  condition, a Pod restored by an older agent, volumes that cannot be written. The
  test volume checks on every kill that the claim was the agent's, for that
  container, and fails the test if anything is written to
  `/tmp/snapshot-status`. `runtime/control_test.go` races 4 agents and 4
  workloads for one claim. The [joint race test](#joint-race-test-with-the-entrypoint)
  runs the real entrypoint.
- **Upstream**: a limit on the wait for a snapshot is proposed in
  [#941](https://github.com/ai-dynamo/snapshot/issues/941), opt-in and without a
  limit by default. The claim is not proposed: upstream's restore proxy is PID 1
  and decides alone, so nothing there competes with the agent.

### The restore claim protocol

Both sides must follow this exactly. It has not changed since
`v0.3.0-kamin.2`, so entrypoints built since then work with this agent.

- **File**: `restore-claim` in the destination container's control directory,
  `$SNAPSHOT_CONTROL_DIR/restore-claim`: the container's `subPath` of the Pod's
  `snapshot-control` emptyDir.
- **Claiming**: write the content into a temporary file in the same directory
  (the agent: `.restore-claim.<random>`, mode `0644`, so a workload with another
  user can read it), hard-link it to `restore-claim`, and remove the temporary
  file. The one whose link succeeds owns the container until the Pod is deleted.
  `EEXIST` means someone else claimed it. The claim is never seen empty.
- **Content**: `key=value` lines ending in `\n`; spaces around keys and values
  are trimmed, unknown keys are ignored. The agent writes
  `owner=agent\ncontainer=<runtime container ID, without the CRI scheme>\n`, the
  workload `owner=workload\n`. Any other `owner`, or none, makes the claim
  unreadable. The agent reads such a claim up to 5 times, 20 ms apart, before it
  gives up on it.
- **Nobody removes, renames or rewrites it**, or a result. All three outlive the
  container's restarts.
- **`restore-failed`** says who wrote it: `owner=agent` is the agent's, any other
  content is the workload's. The agent never writes it over a result.

What the agent does before it restores, first match wins
(`claimForRestore`):

| It finds | It does | Outcome |
|---|---|---|
| `restore-failed` with `owner=agent`, or under a claim that is the agent's or unreadable | nothing | `RestoreFailed` |
| any other `restore-failed` | nothing | `RestoreEndedByWorkload` |
| `restore-complete`, and the claim is its own for this container | only the post-restore action, if one is left | as that restore |
| any other `restore-complete` | nothing | `RestoreFailed` |
| no claim: creates one | restores | as the restore |
| its own claim for this container | does not restore; `restore-failed`, kill | `RestoreFailed` |
| the workload's claim | nothing | `RestoreClaimedByWorkload` |
| the agent's claim for an earlier container, or an unreadable one | `restore-failed`, no kill | `RestoreFailed` |
| the claim cannot be created or read | `restore-failed` if it can, no kill | `RestoreFailed` |

The outcome is the Pod's reason when every destination ended the same way.
Otherwise the message lists each destination with its cause.

To end a container (`endDestination`) the agent leaves one that holds a result
alone, and otherwise claims it: created or its own, `restore-failed` and a kill;
the workload's, nothing; anything else, `restore-failed` without a kill. A
container without a process gets `restore-failed` through the node's path of the
volume, for its next start.

What the agent expects of the workload (the Kamin entrypoint implements it): in a
restore container it claims before every start without a restore. Created, or
`owner=workload` from an earlier container of the Pod: write `restore-failed`,
start. Anything else is the agent's: wait for a result up to a limit, then write
`restore-failed` and exit. A container that finds a result when it starts may
start without claiming. If the claim cannot be created, it may start only on
`EROFS`, where nobody can create one; the agent runs as root and may still write
where the workload cannot.

**Timing**: the workload's first wait covers the agent's snapshot wait and the
preflight; everything after runs under the agent's claim, and the workload waits
once more for it. So keep the workload's wait above `snapshotWaitSeconds` plus
the time a restore takes, and `config.restore.timeoutSeconds` below the end of
the second wait, so that the agent reports a slow restore itself.

### Joint race test with the entrypoint

`agent/internal/controller/restore_claim_race_test.go` runs this agent's restore
path against the real Kamin entrypoint (`kamin-entrypoint run`, restore mode). It
is opt in: build tag `kamin_claim_race`, Linux only, `KAMIN_ENTRYPOINT_BIN`
naming the binary.

- **Real**: the entrypoint, waiting in a container's control directory; the
  agent's `runRestore` and `endDestination` with their claims, reads, results and
  kills, reaching the directory through `<proc>/<pid>/root`; container restarts,
  which start the entrypoint again on the same directory. Run as root, the
  entrypoint and the workload run as user 65532.
- **Stand-ins**: the restore itself, the container runtime, the API server, and
  the PID namespace (when a container's entrypoint exits, the test kills the
  processes in it).
- **Cases**: each side first; both at once, 81 moments 250 us apart around the
  end of the entrypoint's wait, where each side must win at least once; the
  entrypoint restarted before any claim, during the restore and after it, with
  an agent restart; an agent restart during its own restore, after which the
  container is ended and not restored again; a restore that never finishes, and
  one that finishes during the second wait; the agent ending a restore whose
  snapshot never became ready. After each, no container was both restored into
  and started by its entrypoint, and the agent killed only containers whose claim
  was its own.
- **Run**: from `agent/`,

  ```sh
  KAMIN_ENTRYPOINT_BIN=<path>/kamin-entrypoint \
    go test -count=1 -tags kamin_claim_race -run ClaimRace ./internal/controller/
  KAMIN_ENTRYPOINT_BIN=<path>/kamin-entrypoint \
    go test -count=1 -run ClaimRacesAWorkload ./internal/runtime/
  ```

  The first takes about 10 seconds. The second takes about 30: it runs the
  entrypoint 300 times against the agent's claim alone, and each side must win at
  least once. `KAMIN_CLAIM_RACE_DIR` puts the first one's directories on a given
  filesystem.
- **On a GPU node**: build a static test binary,
  `CGO_ENABLED=0 go test -c -tags kamin_claim_race -o claim-race.test ./internal/controller/`,
  and take `/kamin-entrypoint` out of the image the restore Pods use. Run both in
  a Pod on that node, as `runAsUser: 0`, with an emptyDir at `/race` on the same
  medium as the restore Pods' control volume:
  `KAMIN_ENTRYPOINT_BIN=/race/kamin-entrypoint KAMIN_CLAIM_RACE_DIR=/race /race/claim-race.test -test.run ClaimRace -test.count 3 -test.v`.

## 9. Restore only into a container started with the snapshot's inputs

Commit `cec8458b`.

- **What**: a checkpoint records a salted SHA-256 digest of every environment
  variable of the container's runtime spec and of its arguments, and lists what
  it recorded in `PodSnapshotContent.status.source.pod.recordedInputs`. The
  annotation `nvidia.com/restore-match-inputs`, a JSON object keyed by
  destination container, names the variables (`env`) and whether the arguments
  (`args`) must equal the snapshot's. The agent compares them in
  `inspectRestore`, before anything touches the container, whether or not the
  compatibility checks are skipped. A difference, a snapshot without a record, or
  a request it cannot read in full refuses the restore: `RestoreInputsChanged`.
  Messages, events and logs name inputs, never values or digests.
- **Why**: Kubernetes resolves environment variables from Secrets and ConfigMaps
  when a container starts, and a restored process keeps those it was
  checkpointed with. After a Secret changed, the container has the new value and
  the restored process the old one. Only the agent sees both. Kamin's webhook
  writes the annotation, for the variables that come from Secrets and
  ConfigMaps.
- **The record** (`agent/internal/types/inputs.go`), in the snapshot's manifest:

  ```yaml
  inputs:
    version: 1              # the digest construction; another version is refused
    recorded: [env, args]   # kinds recorded; a later kind (files) is added here
    salt: <64 hex>          # 32 random bytes per checkpoint
    env: {<NAME>: <64 hex>} # every variable the container had
    args: <64 hex>
  ```

  Digest, version 1: SHA-256 of `snapshot-restore-inputs/v1\n`, the salt, then
  the kind, the name and each value, each prefixed with its length as a
  big-endian u64, the values preceded by their count. An environment variable's
  values are its whole `NAME=VALUE` entries in the runtime spec, in order; the
  arguments' name is empty. The format is the one `v0.3.0-kamin.3` and later
  write, so snapshots of either line can be compared by the other. The values
  are in the snapshot already, in the memory of the process.
- **Changed for `v0.4.0`**:
  - The refusal ends a restore-from-map container through its claim (patch 8).
    Other Pods keep theirs, as for a refused compatibility check, and cold start
    if they ask for it. The cold start record has a new optional field,
    `inputsChanged`, so that an agent that restarts reports the right reason.
  - A group restore does not compare inputs, so a group restore Pod with the
    annotation is refused, by the operator and by the agent.
  - A write that returns the Pod with another request stops the pass: the next
    one plans the restore again.
- **Tests**: `podcontract/restore_{inputs,group,status}_test.go`,
  `types/inputs_test.go`, `executor/inputs_test.go`,
  `controller/{restore_inputs,checkpointsource}_test.go`. The CPU e2e test of the
  recorded environment expects `recordedInputs`.
- **Upgrade**: an agent without this patch ignores the annotation. Upgrade the
  agents before whatever writes it.

## Contributing upstream

Rules that decide the order of work, from upstream's `CONTRIBUTING.md`,
`GOVERNANCE.md` and `AGENTS.md`:

- Every pull request links an open issue labelled `approved`. New API or restore
  semantics need agreement before code, a substantial one a SNEP
  (`docs/proposals/README.md`).
- Every commit carries `Signed-off-by` (DCO), and pull requests are
  squash-merged under a Conventional Commits title.
- `make check test build` pass, new files have SPDX headers, and a user-visible
  change has a file in `changelog.d/unreleased/` and is documented on the page
  that owns the fact (`docs/development/writing-docs.md`).

Order, smallest first: patches 5 and 11, bug fixes without an API change; patch
2 ([#1169](https://github.com/ai-dynamo/snapshot/pull/1169)); patches 14 and 4,
chart values; patch 3, new configuration; the snapshot wait of patch 6
([#941](https://github.com/ai-dynamo/snapshot/issues/941)); patch 1, a new
annotation; patch 9. Patch 8 follows patch 1: only Pods whose containers wait in
their own command need a claim.
