# 02: Target preparation and precopy

**Status: partly implemented.** With `spec.migrateStorage: true`, the controller
requires successful `Planning`, then refreshes namespace storage plans in
`Running`. When they have no blockers, it records `status.startTime`,
initializes the destination and configures both vCenters. It checks the CSI
Operator status, rendered driver configuration, and controller rollout. The
standard build then stops at `StorageExecutionUnsupported` before creating
target workers. For migrations that provision replacement nodes, this plan
covers target worker preparation through
`StorageWorkloadMigration.status.phase: AwaitingQuiesce` in each planned
namespace. At that handoff, every volume has a verified target and either a
completed seed copy or a recorded reason to skip it. **The original PVC is
still bound and the source is authoritative.** In a build that stops at
Phase 02, this handoff does not ask the customer to quiesce workloads.

Design: [vSphere Storage Transfer with VMO](../plans/csi-volume-migration-plan.md).
Prerequisite: [Phase 01](01-planning-phase.md) owns storage eligibility and
discovery. Phase 02 owns live target preparation, precopy, and
the stop at `AwaitingQuiesce`. The [checklist](#implementation-checklist)
distinguishes existing pieces from proposed work.

## 1. Start the storage workflow

Use the live [Phase 01 inventory](01-planning-phase.md#plan-freshness) and keep
discovering source volumes during `Running`. Before making infrastructure
changes, persist `status.startTime`. Admission then prevents changes to
`spec.migrateStorage`.
Verify that the migration UID, spec, and `Running` state are still current
and that deletion has not started.

Keep the `StorageExecutionUnsupported` guard before target worker preparation
until target preparation, precopy, and the stop at `AwaitingQuiesce` are ready.
When `spec.migrateStorage` is false, the operator follows the compute-only
path. Admission rejects enabling storage migration together with cross-vCenter
vMotion.

The [worker fencing lab](#worker-fencing-lab) uses a separate build to check
the full OpenShift migration with fenced target workers and no CSI volumes.

### Source vCenter topology before adding the target

In the [two-vCenter lab attempt](../../PHASE-02-CSI-MIGRATION-FOLLOW-UP.md),
CSI failed to initialize after the second vCenter was added. The destination
tags were correct, but the source nodes could not resolve `openshift-region`
and `openshift-zone`. Check source topology even when Planning finds no PVCs:
CSI initializes topology before servicing volume requests.

During `Planning`, use the CSI vCenter identity to verify that the source
compute clusters' hosts resolve to the expected region and zone. With multiple
failure domains in Infrastructure, the CSI Operator uses `openshift-region`
and `openshift-zone` even if the single-vCenter CSI configuration has no
topology categories.

- **Non-zonal source:** The required tags may be absent. If the effective CSI
  configuration uses `openshift-region` and `openshift-zone`, have the
  administrator attach the expected region to the source datacenter and the
  expected zone to the source compute cluster before proceeding. The lab
  used `default/default` because that was its declared source failure
  domain; use the values for the actual source.
- **Zonal source:** Reuse existing tags when they match the source failure
  domains and CSI can read them. A healthy single-vCenter driver alone
  does not prove that the categories used after the transition resolve
  correctly. Report missing, mismatched, or unreadable tags as blockers.
- **Legacy Infrastructure without a source failure domain:** Preflight
  blocks before resolving the source-to-target mapping. Configure the source
  failure domain in `Infrastructure/cluster` for the actual source vCenter,
  datacenter, compute cluster, region, and zone before retrying. Adding tags
  alone does not supply that mapping.

Keep Planning read-only and report the affected vCenter, inventory object,
and expected category and value. Recheck immediately before applying the
two-vCenter configuration in `Running`, and stop if the tags no longer match.

## 2. Create target capacity without retiring source workers

In the [migration reconciler](../../internal/controller/vmwarecloudfoundationmigration_controller.go),
`ensureWorkloadMigrated` already creates mapped target worker MachineSets and
waits for Machines and Nodes. It then calls `ensureCPMSUpdated` or resumes
`ensureWorkloadMigratedRolloutAndScaleDown`. Extract the shared worker
preparation and readiness steps so storage execution can use them without
entering either continuation.

After restart, the operator selects the storage path using the frozen
`spec.migrateStorage` value. Admission rejects clearing it or switching to
vMotion after `status.startTime` is set. An existing `WorkloadMigrated=True`
or an already-updated CPMS cannot send a running storage migration down the
compute path.

1. After recording the start, run `DestinationInitialized` and
   `MultiSiteConfigured`; both vCenters must remain available to CSI.
2. Reuse target MachineSet creation and readiness checks. Label source and
   target Nodes and MachineSet templates with `migration.openshift.io/site`
   set to `<migration-uid>-source` or `<migration-uid>-target`. Classify a
   Node by its Machine's vCenter, not by its name or a preexisting label.
   Refuse conflicting ownership. Recheck replacement Nodes before use.
   A site label does not constrain ordinary workloads. Before opening target
   workers to scheduling, verify that workloads can only land where their
   source volumes can attach, or fence target workers from those workloads.
   For example, apply a dedicated taint in the target MachineSet template
   and verify affected workloads do not tolerate it. Do not rely on source
   PV node affinity where it is absent or change namespace selectors.
   The worker preparation code uses a kubelet configuration drop-in on
   OpenShift 4.21 or later so the taint is present at Node registration.
   Machine API applies template taints after registration. The reconcile
   checks admitted Pods for tolerations, including broad `Exists` tolerations.
   `NoSchedule` also affects Pods that do not mount volumes. Before enabling
   worker preparation, verify that required OpenShift components can roll
   out and become ready on newly registered target workers with the fence
   still present, including the node networking and vSphere CSI components.
   Also verify that scheduling policy covers new tolerations and direct
   bindings between reconciles.
3. Publish a proposed `TargetCapacityReady` condition: for every planned
   target failure domain there is a Ready, schedulable target worker with
   matching site, region/zone, CSI registration and advertised topology
   keys, with the provisioner ready. MachineSet or driver Pod counts alone
   do not establish readiness. Recheck on cordon, replacement, or CSI
   topology loss and allow the condition to become false again after
   start. Separately check whether the receiver can schedule in its own
   namespace; report selector or taint conflicts without bypassing policy.
4. Drive storage while `WorkloadMigrated` remains incomplete. The storage
   path **always returns without entering compute continuation**: no CPMS
   update, source scale-down, `SourceCleaned`, or `Ready=True`. Report how
   many namespaces have reached the handoff. When all current SWMs are
   `AwaitingQuiesce`, report `StorageExecutionUnsupported` for the next
   step on a Phase 02-only build. An empty inventory creates no SWMs
   or copies and reaches the same stop. Neither a timeout nor approval
   releases it.

During `Running`, the parent continues to discover source PVCs, including in
new namespaces and when the initial inventory was empty. It creates or
updates their SWMs and excludes verified migration targets from discovery.
Before precopy, revalidate the namespace's live PVCs, bindings, and eligibility.
A blocker pauses that namespace; other namespaces can continue. A blocked
SWM prevents source worker drain and deletion until the blocker clears.
New discoveries must preserve existing copy and cutover checkpoints.

### Worker fencing lab

Use a disposable OpenShift 4.21 or later vSphere cluster with the vSphere
`ClusterCSIDriver` in `Managed` state, no CSI PVs or PVCs, and at least one
mapped source worker MachineSet with nonzero replicas. Keep the inventory
empty of CSI volumes throughout the test.

Build a separate image from the repository root:

```sh
podman build --build-arg GO_BUILD_TAGS=lab_worker_fencing \
  -t localhost/vcf-migration-operator:lab-worker-fencing-full-rollout .
```

Use that image for the lab operator and start from a
[replacement-node migration spec](../user/spec-examples.md) with
`spec.migrateStorage: true` and `spec.state: Planning`. Set the state to
`Running` once `Ready` reports `WaitingOnRunningAfterPlanning`. After
`StorageCSIReady=True`, the lab build checks live inventory and creates
fenced target workers using the mapped source replicas. With the fence still
present, it runs the normal control-plane rollout, drains and removes source
workers, and cleans up the source vCenter. It waits for CSI to roll out the
target-only configuration and for the normal cluster stability checks before
setting `Ready=True`. The lab does not remove the taint, including after
completion.

Start watching Nodes before setting `Running` so you can confirm the taint is
present on the first `ADDED` event for each target Node:

```sh
oc get nodes --watch-only --output-watch-events -o json |
  jq --unbuffered -c '{event: .type, node: .object.metadata.name, taints: .object.spec.taints}'
```

- Verify that each target Node retains
  `migration.openshift.io/storage-target=<migration-uid>:NoSchedule`.
- On each target Node, use `oc get pods -A --field-selector spec.nodeName=<node>`
  to check the node networking and vSphere CSI Pods. Confirm the CSI driver
  is registered with `oc get csinode <node> -o yaml`. Check `oc get co,mcp`
  for stalled or degraded ClusterOperators and MachineConfigPools.
- Watch the migration's `WorkloadMigrated`, `SourceCleaned`, and `Ready`
  conditions. Check that required workloads reschedule during source-worker
  drain; the normal final cluster checks do not assert readiness of every
  workload. A successful run records `Ready=True` and `status.completionTime`
  while the worker taint is still present.
- If a required Pod is missing, check its DaemonSet events and tolerations.
  For a Pending Pod, use `oc describe pod` to capture scheduling events and
  distinguish an untolerated taint from another rollout blocker. Leave the
  fence in place while collecting the result. Check these signals even if a
  target Node never becomes Ready.
- Repeat the registration and component checks on a replacement target worker
  created by the same MachineSet.

## 3. API and controller ownership

The existing [VCFM API](../../api/v1alpha1/vmwarecloudfoundationmigration_types.go)
already has `migrateStorage`, `failureDomainMappings`,
`storage.storageClassMapping`, and `storage.dataMigrationStrategy` (`Auto`
or `Rsync`). Reuse these inputs. The
[transfer policy](../plans/csi-volume-migration-plan.md#transfer-admission-and-verification)
adds a per-transfer `storage.bandwidthLimitMiBPerSecond`. Resolve and
validate the cap in Planning. Changes in `Running` must not alter the policy
or redirect an in-flight copy.

- **SWM (namespace progress).** The [SWM API](../../api/v1alpha1/storageworkloadmigration_types.go)
  accepts `Planning`, `PreparingTargets`, `PreCopying`, `AwaitingQuiesce`,
  and `Failed` in `status.phase` and has no `spec.actions`.
  Keep the existing `status.conditions` for reasons and retries; do not
  introduce a second phase field pending the enhancement's
  API review. Use the target class and concrete method from the validated
  namespace plan for each copy. Keep `spec.migrationRef`
  immutable. Defer the customer approval API until final copy is available.
  That phase must require fresh approval tied to the current handoff;
  Phase 02 never acts on an early approval.
- **VolumeCopy (one PVC's execution record).** Add a namespaced
  `migration.openshift.io/v1alpha1` CRD with a status subresource. The SWM
  controller creates one per inventoried PVC, with a deterministic name
  derived from the source UID. The immutable spec includes the SWM name
  and UID, the planned `sourcePVC` and `sourcePV` references
  (including the handle), `targetFailureDomain`, `targetStorageClassName`
  and `method`. The method is concrete (`Rsync`), never `Auto`. On name
  collision verify the SWM UID **and** immutable spec; do not adopt by name.
- **Copy status.** Record target PVC/PV names and UIDs, verified target
  handle, placement, and conditions for target readiness and seed result.
  Keep pass ID, transfer resource identities, and last successful pass
  under `status.rsync`. Persist enough to distinguish a completed pass, an
  intentional skip, and a failed or still-running attempt after restart.
  The VolumeCopy controller owns these writes; the SWM controller aggregates
  them. Events supplement status.

The SWM cannot be owned across namespaces by the VCFM. Before mutating,
child controllers verify the live parent's name and UID, the owning SWM
where applicable, and the parent's current permission and readiness for
that step.
Watch SWMs, copies, and their associated resources; periodically reconcile
external state such as CNS. Register the types and generate CRDs, DeepCopy
methods, and least-privilege RBAC. Customers need read access to progress,
not write access to copy specs or status.

### Retention and release

Separate disposable transfer resources from recoverable data and records.
The VolumeCopy can own same-namespace transport resources, but SWM deletion
must not garbage-collect the VolumeCopy or its verified target PVC. Track
those resources by recorded identities rather than cascading owner
references. Never own the original PVC or a cluster-scoped PV.

Direct deletion requests for active SWMs, VolumeCopies, and target PVCs
must stop the affected operation rather than act as consent to discard
state. Protect active records and claims with a retention policy that
requires explicit release; ordinary SWM access should not grant deletion
of active plans. Phase 01 requires `Retain` on the target StorageClass;
Phase 02 verifies it on the bound PV. Do not count a target as recoverable
if retention cannot be established. An administrator's permission to
delete the parent record is not permission to discard the targets.

A namespace can be removed, so namespaced status and PVCs are not a
recovery guarantee. Before allowing a write to a verified target, persist
its source and target identities and backend handle in a protected record
outside the workload namespace. Update that record with the pass
disposition as it changes, and keep it through parent deletion until
explicit release. Phase 02 does not automatically recreate a removed
namespace or rebind its claims.

## 4. VolumeMover contract

Use the [enhancement's mover interface](../plans/csi-volume-migration-plan.md#using-volumemover-to-support-pluggable-data-moving-strategy).
Phase 01 validates mover capabilities and resolves the concrete method.
Dispatch execution by the **persisted** `VolumeCopy.spec.method`; never
choose a new method on retry. The proposed phase-02 subset is:

```go
type PreCopyMover interface {
    Method() migrationv1alpha1.VolumeCopyMethod
    Capabilities() MoverCapabilities
    Prepare(ctx context.Context, vc *migrationv1alpha1.VolumeCopy) (StepResult, error)
    PreCopy(ctx context.Context, vc *migrationv1alpha1.VolumeCopy) (StepResult, error)
}
```

`VolumeMover` can embed this subset and add the designed `FinalCopy`,
`Release`, and `TargetVolume` operations when implementing cutover. Phase 02
requires only the subset; an unimplemented operation must never report
success. Capabilities declare supported access and volume modes, whether
online precopy is supported, and whether the method
consumes the source (rsync does not). `StepResult` distinguishes done,
waiting/requeue, and an explicit precopy skip with a reason. Errors are not
skips. Each call reconciles a bounded step against live objects and recorded
identities rather than blocking a reconcile until rsync exits.

Evaluate the rsync adapter using
[`migtools/pvc-transfer`](https://github.com/migtools/pvc-transfer) as a Go
library. Pin a compatible revision only after verifying its primitives
against the placement, ownership, read-only mount, authenticated transport,
and pass completion requirements below. The [reviewed revision of
`pvc-transfer`][pvc-transfer-reviewed] can start an ungated daemon, rewrite
owner references on matching resources, select a completion by label, and
does not set read-only at both source mount layers. Do not use those
behaviors as-is: use corrected primitives or keep those operations in
VMO. VMO owns identity checks, site verification, and checkpoints. Do not
register a `CnsRelocateVolume` mover in this phase.

[pvc-transfer-reviewed]: https://github.com/migtools/pvc-transfer/tree/bc88d2ccd671ac9acd61f3d59a8c15b175165c6d

### Transfer access

Before enabling rsync, complete the
[security review](../plans/csi-volume-migration-plan.md#risks-and-mitigations)
and define a dedicated transfer ServiceAccount with the minimum OpenShift
SCC permissions it needs. Ordinary tenant users must not be able to create
Pods that use those elevated permissions or take over transfer resources.
Establish which UID/GID, SELinux, `fsGroup`, root-squash, and filesystem
metadata behaviors the mover supports. Never change source ownership or
relabel the source to make a read work. Require authenticated, encrypted
transport with credentials scoped to the pass and its endpoints; account
for namespace NetworkPolicy rather than bypassing it. Verify the contract
under real OpenShift admission with private files and a default-deny
NetworkPolicy. If the mover cannot
perform the eventual authoritative copy, its capabilities must not allow
that configuration in Phase 01. A seed skip only covers cases where the
online pass is unsafe or unsupported.

## 5. Prepare and verify each target

When the parent permits execution, advance an SWM to `PreparingTargets`.
Recheck the namespace's source set against its plan; verify the live
bidirectional PVC/PV binding, UIDs and handle. Exclude migration-created
target claims from source enumeration only after verifying their identities
and association with the admitted copy. While an expected target is still
being verified, wait before declaring the inventory clean; do not exclude
claims by name or label alone.

For each VolumeCopy, `Prepare` performs these idempotent steps:

1. Verify the live target class, policy, and datastore against the
   admitted inputs; do not select substitutes. Check the CSI operator's
   default policy now that multi-site is configured; Planning deliberately
   deferred this lookup. Wait for CSI configuration and topology tags to
   converge rather than provisioning on an unverified site.
2. Create or recover the owned temporary filesystem PVC using the admitted
   target class, size, and compatible access modes. For
   `WaitForFirstConsumer`, use an inert binder Pod or a gated receiver that
   cannot accept transfer data or write application data. Set both required
   target site and resolved domain constraints and let the scheduler place
   it; do not set `nodeName`. For an admitted RWX volume, verify the
   provisioned target is a file volume.
3. Verify actual placement (Node → Machine → vCenter and domain), PVC/PV
   binding and UIDs, capacity, CSI driver, handle, PV topology, and reclaim
   policy. Verify through target CNS that the handle belongs to the
   expected vCenter and datastore and is distinct from the source. A bound
   PVC alone is not proof. If the binder and eventual receiver differ,
   check the receiver's actual placement and binding again before opening
   it for transfer; do the same for any replacement receiver.
4. Persist the verified target identity on the VolumeCopy. A missing
   dependency is a wait; a conflicting owner, binding or backend identity
   blocks writes and names the offending object in status. Never repair a
   conflict by deleting an unknown disk or adopting a same-name replacement.

## 6. Seed copies and hand off the namespace

Once **all** targets in an SWM are verified, enter `PreCopying` if any
volume is eligible. Recheck free capacity per target datastore across the
migration before starting a pass, accounting for already provisioned targets
without counting their allocation twice. Insufficient capacity remains a
reported wait. Require a reservation from the migration reconciler before
enabling any sender or receiver for transfer I/O. The budget is one
active transfer across the migration, with a slot covering both ends of the
pass. Associate the reservation with the copy UID and pass ID, and apply
the planned rsync bandwidth cap. If no slot is available, leave the copy
pending and report why in status. Recover reservations on restart; release
them only after the associated processes are confirmed stopped or fenced.

Set read-only at both the sender's PVC volume source and container mount
before creating the Pod. Write only to the verified temporary target via
the receiver. For online RWO, check live Pods and relevant VolumeAttachments
and co-locate the reader with the current mounting Node. Recheck on workload
replacement or movement. If the reader would pin the disk to the old Node,
stop the pass and release the reader; never detach a live workload's disk
to seed it. Skip online RWOP if the reader could exclude a running or
returning application. Also skip when a supported mover cannot seed online
or no safe online mount is possible. Record the reason per copy. For RWX,
verify source placement and access independently of target placement. This
pass does not scale, reschedule, or ask workloads to stop.

Persist pass intent with its ID and source and target identities before
launching transfer resources. Before reusing any child, match its owner UID
and expected spec against the recorded pass; do not adopt by name or label.
Record the actual sender and receiver Pod UIDs and verify the pass and
endpoints before opening the receiver for writes. Accept success only from
a successful exit for those recorded identities, not from an older Pod
with matching labels. A timeout, `NoSpace`, Pod loss, or transfer error is
not a completed seed. Keep the target and retry only once the old writer
is confirmed stopped or fenced from the target. An unreachable Node or a
missing Pod object alone is not that confirmation. Even a successful seed
is **not** a consistent final copy while applications are writing.

Set an SWM to `AwaitingQuiesce` when every expected VolumeCopy has a verified
target and a successful or explicitly skipped seed, and its seed process
has stopped. If all skip, transition directly from `PreparingTargets`.
Other namespaces progress independently. The condition reports which copies
were seeded or skipped and tells customers: **keep workloads running; final
copy is unavailable in this build, and no quiescence or approval is
requested.** The next phase owns quiescence verification and authoritative
copy.

On pause or deletion, stop scheduling new work and request that active
passes stop. Allow only the work needed to stop or fence them and record
their disposition. Preserve source bindings, verified targets, and
checkpoints under the retention rules in section 3. Before each mutating
step, re-read parent permission and object identities. On resume or
restart, reconcile recorded intent with live resources before starting
another writer. If an identity changes after execution begins, stop the
affected operation and preserve its records for explicit recovery.
Retriable failures stay in the current phase with a reason; use `Failed`
for an unrecoverable conflict.

## Implementation checklist

### Storage workflow and compute gate ([§1](#1-start-the-storage-workflow), [§2](#2-create-target-capacity-without-retiring-source-workers))

- [x] On the existing compute path, create mapped target MachineSets and
  wait for worker Machines and Nodes in `ensureWorkloadMigrated`.
- [x] Persist `status.startTime` before infrastructure changes and use
  `spec.migrateStorage` to select the storage path. Test that a concurrent spec
  change prevents recording the start. Test that restarting with
  `WorkloadMigrated=True`, an already-updated CPMS, or all SWMs waiting does not
  enter the compute path. Test that an empty inventory can still start.
- [x] Extract shared target worker MachineSet creation and Machine/Node
  readiness from `ensureWorkloadMigrated`. Keep CPMS updates and source
  worker scale-down in the compute caller. Test that compute behavior is
  unchanged and the storage guard still stops before infrastructure changes.
- [x] Run `DestinationInitialized` and `MultiSiteConfigured` on the storage
  path after `status.startTime` is persisted. Report `StorageCSIReady` once
  the CSI Operator is healthy and the CSI controller has rolled out a
  configuration containing both vCenters. Recheck whenever the storage
  workflow reaches this condition, even after it was `True`. Real-cluster
  attach and remount tests remain in the precopy and handoff checklist.
- [x] During `Planning`, check [source vCenter topology](#source-vcenter-topology-before-adding-the-target)
  using the CSI identity and the categories the two-vCenter configuration
  will use. Cover a legacy Infrastructure with no source failure domain,
  an untagged source with no PVs or PVCs, and correct, mismatched, or
  unreadable tags. Recheck before applying the configuration in `Running`.
- [x] Implement site labeling and verification by vCenter in shared worker
  preparation. Add a registration taint and verify the fence on replacement.
  Test conflicting site ownership and workloads with broad tolerations.
  The storage execution guard still stops before invoking worker preparation.
- [ ] Publish and recheck `TargetCapacityReady` for every planned target
  failure domain. Test cordoned Nodes, stale labels, missing CSI topology,
  and an unavailable provisioner. Check receiver scheduling separately;
  test a namespace selector that excludes every target.
- [x] Refresh source inventory during `Running` while SWMs are still in
  `Planning`. Test discovery of new namespaces and PVCs and continued
  namespace discovery after `status.startTime` is persisted.
- [ ] Extend live refresh to SWMs that have left `Planning` without losing
  copy checkpoints. Exclude only verified migration targets from source
  discovery and revalidate each namespace before precopy. Test that a new
  blocker pauses the affected namespace while others progress and that
  source workers are not drained.

### APIs and reconcilers ([§3](#3-api-and-controller-ownership))

- [x] Expose the storage opt-in, strategy and class mappings on VCFM, and
  namespace inventory plus an immutable migration reference on SWM.
- [x] Extend SWM status; add and register the VolumeCopy API,
  scheme, generated manifests, status subresource and least-privilege roles.
- [ ] Wire watches, verify parent and SWM identities, and aggregate
  copy status. Use envtest for immutable specs, status updates, namespace
  boundaries, and collision rejection.
- [ ] Implement and test retention and explicit release. Exercise real
  garbage collection and PV reclaim for direct child deletion, authorized
  parent deletion, and namespace termination; verify the external recovery
  record and retained disk remain available.

### Mover and verified target provisioning ([§4](#4-volumemover-contract), [§5](#5-prepare-and-verify-each-target))

- [ ] Define the execution mover contract and step results; dispatch by
  the concrete method validated for the namespace.
- [ ] Verify and pin compatible `pvc-transfer` primitives or implement the
  missing safeguards in VMO. Implement inert WFFC binding, verified
  receiver placement, deferred policy checks, and target CNS verification.
- [ ] Test retries after each resource creation and after binding but before
  status persistence, including receiver replacement. Reject wrong vCenter,
  domain, policy, capacity, handle, or owner without enabling writes.
- [ ] Complete the CRD and transfer Pod security review. Test approval and
  transfer resource access, the transfer SA/SCC, metadata behavior, and
  authenticated, encrypted transport under real OpenShift admission with
  private files and a default-deny NetworkPolicy.

### Precopy and customer handoff ([§6](#6-seed-copies-and-hand-off-the-namespace))

- [ ] Implement safe reader placement, capacity rechecks, rsync `PreCopy`,
  pass recovery, and explicit skip results.
- [ ] Implement the shared transfer budget and rsync bandwidth cap. Queue
  passes in multiple namespaces and restart with an active pass; verify the
  cap is applied and no extra pass starts while the reservation is held.
- [ ] Drive each SWM to `AwaitingQuiesce` only on the per-volume evidence
  above; expose progress and failures on SWM and VolumeCopy status.
- [ ] Test RWO co-location and app Pod replacement mid-pass, RWOP skip,
  and all-skipped and mixed namespaces. Test pause, deletion, or restart
  mid-pass, low space, transfer failure, crash before Pod UID persistence,
  an unreachable Node, a colliding child, and stale success. Verify no
  overlapping writer, false completion, rebind, or source deletion.
- [ ] Test the customer-facing handoff for seeded and all-skipped namespaces:
  no downtime requested, and early approval cannot advance execution.
- [ ] Exercise single-zone and zonal two-vCenter setups with supported
  volumes and suitable target class mappings. Verify applications can
  still use and remount their original PVCs after multi-site configuration
  and at the handoff.
