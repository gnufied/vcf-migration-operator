# 02: Target preparation and precopy

**Status: proposed.** With `spec.migrateStorage: true`, the controller today
requires a successful explicit planning pass and still stops at
`StorageExecutionUnsupported` after revalidation. This plan covers the node replacement
workflow from the customer's `spec.state: Running` change through
`StorageWorkloadMigration.status.phase: AwaitingQuiesce` in each planned
namespace. At that handoff, every volume has a verified target and either a
completed seed copy or a recorded reason to skip it. **The original PVC is
still bound and the source is authoritative.**

Design: [vSphere Storage Transfer with VMO](../plans/csi-volume-migration-plan.md).
Prerequisite: [01: Planning Phase](01-planning-phase.md). The sections below
propose implementation details; the [checklist](#implementation-checklist)
distinguishes existing pieces from work to do.

## 1. Admit the reviewed plan

A successful `StoragePlanned` condition with reason `Completed` now gates
entry to revalidation in `Running`. It does not identify the inventory that
passed. Before enabling execution, phase 01 must also persist the inventory and inputs
that passed the check. On `Running`, compare against that record *before*
the current refresh can overwrite it and before `startTime` or infrastructure
changes.

The record must identify the migration UID, expected SWMs and source PVC/PV
UIDs and handles, resolved target domains/classes and mover methods. The
`Planning` → `Running` state change itself must not invalidate it. Rerun the
planning checks, including phase 01's outstanding mapped-class, ephemeral
volume, and aggregate capacity checks. Report `PlanningRequired` for a
direct start. A missing SWM, a new or replaced source volume, or a changed
storage input requires another review. A changed Pod owner alone does not.

Keep the existing guard for deployments without the phase-02 execution path.
Enable that path only with both the entry check and the downstream stop in
section 2 in place. `migrateStorage: false` keeps the existing compute path.

## 2. Create target capacity without retiring source workers

In the [migration reconciler](../../internal/controller/vmwarecloudfoundationmigration_controller.go),
`ensureWorkloadMigrated` already creates mapped target worker MachineSets and
waits for Machines and Nodes. It then calls `ensureCPMSUpdated` or resumes
`ensureWorkloadMigratedRolloutAndScaleDown`. Split at **worker readiness**,
before either branch, including on restart:

1. After admission, persist `startTime` using the existing execution check.
   Run `DestinationInitialized` and `MultiSiteConfigured`; both vCenters
   must remain available to CSI.
2. Reuse target MachineSet creation and readiness checks. Label source and
   target Nodes and MachineSet templates with `migration.openshift.io/site`
   set to `<migration-uid>-source` or `<migration-uid>-target`. Classify a
   Node by its Machine's vCenter, not by its name or a preexisting label.
   Refuse conflicting ownership. Recheck replacement Nodes before use.
3. Publish a proposed `TargetCapacityReady` condition: for every planned
   target failure domain there is a Ready, schedulable target worker with
   matching site, region/zone and a registered vSphere CSI driver. MachineSet
   replica counts alone do not satisfy this check. Wait with the missing
   domain in the condition message. Do not change Namespace selectors.
4. Drive storage while `WorkloadMigrated` remains incomplete. **Even when
   every SWM is `AwaitingQuiesce`, do not fall through** to CPMS rollout,
   source scale-down, `SourceCleaned` or `Ready=True`. Report how many
   namespaces have reached the handoff. An empty, reviewed inventory creates
   no SWMs or copies and must not bypass the phase-02 stop. Tie the gate to
   the admitted execution record: clearing `migrateStorage` after admission
   must not release it.

## 3. API and controller ownership

The existing [VCFM API](../../api/v1alpha1/vmwarecloudfoundationmigration_types.go)
already has `migrateStorage`, `failureDomainMappings`,
`storage.storageClassMapping`, and `storage.dataMigrationStrategy` (`Auto`
or `Rsync`). Reuse these inputs. Changes in `Running` must not redirect an
in-flight copy.

- **SWM (namespace progress).** The [current SWM](../../api/v1alpha1/storageworkloadmigration_types.go)
  accepts only `Planning` and has no `spec.actions`. Extend `status.phase`
  with `PreparingTargets`, `PreCopying`, `AwaitingQuiesce`, and `Failed`.
  Keep the existing `status.conditions` for reasons, retries, and customer
  actions; do not introduce a second phase field pending the enhancement's
  API review. Persist the planned target StorageClass and concrete method
  alongside each existing volume identity. Keep `spec.migrationRef`
  immutable. Add the customer-owned `spec.actions.finalCopyApproved` flag
  (default false) for the handoff; `validationApproved` belongs to later
  validation. VMO never sets approvals. Even an early `true` cannot advance
  this implementation beyond `AwaitingQuiesce`.
- **VolumeCopy (one PVC's execution record).** Add a namespaced
  `migration.openshift.io/v1alpha1` CRD with a status subresource. The SWM
  controller creates one per inventoried PVC, with a deterministic name
  derived from the source UID and a controller owner reference to the SWM.
  Proposed immutable spec: planned `sourcePVC` and `sourcePV` references
  (including the handle), `targetFailureDomain`, `targetStorageClassName`
  and `method`. The method is concrete (`Rsync`), never `Auto`. On name
  collision verify owner UID **and** immutable spec; do not adopt by name.
- **Copy status.** Record target PVC/PV names and UIDs, verified target
  handle, placement, and conditions for target readiness and seed result.
  Keep pass ID, transfer resource identities, and last successful pass
  under `status.rsync`. Persist enough to distinguish a completed pass, an
  intentional skip, and a failed or still-running attempt after restart.
  The VolumeCopy controller owns these writes; the SWM controller aggregates
  them. Events supplement status.

The SWM cannot be owned across namespaces by the VCFM; verify
`migrationRef.name` and UID against the live parent. The VolumeCopy owns
its temporary PVC and transfer resources **in the same namespace**, not the
original PVC or cluster-scoped PVs. Watch SWM and copy status and owned
resources to requeue their controllers; periodically reconcile external
state such as CNS. Register the new types/controllers and generate CRDs,
DeepCopy methods and RBAC. Customers need to read copies and update SWM
actions, not edit copy specs or write status.

## 4. VolumeMover contract

Use the [enhancement's mover interface](../plans/csi-volume-migration-plan.md#using-volumemover-to-support-pluggable-data-moving-strategy).
Resolve `Auto` and explicit `Rsync` to the rsync mover during Planning.
Dispatch execution by the **persisted** `VolumeCopy.spec.method`; never
choose a new method on retry. The proposed phase-02 subset is:

```go
type PreCopyMover interface {
    Method() migrationv1alpha1.VolumeCopyMethod
    Capabilities() MoverCapabilities
    Validate(ctx context.Context, plan VolumePlan) []Blocker
    Prepare(ctx context.Context, vc *migrationv1alpha1.VolumeCopy) (StepResult, error)
    PreCopy(ctx context.Context, vc *migrationv1alpha1.VolumeCopy) (StepResult, error)
}
```

`VolumeMover` can embed this subset and add the designed `FinalCopy`,
`Release`, and `TargetVolume` operations when implementing cutover. Phase 02
requires only the subset; an unimplemented operation must never report
success. `Validate` is read-only. Capabilities declare supported access and
volume modes, whether online precopy is supported, and whether the method
consumes the source (rsync does not). `StepResult` distinguishes done,
waiting/requeue, and an explicit precopy skip with a reason. Errors are not
skips. Each call reconciles a bounded step against live objects and recorded
identities rather than blocking a reconcile until rsync exits.

Implement the rsync adapter using
[`migtools/pvc-transfer`](https://github.com/migtools/pvc-transfer) as a Go
library. Pin a compatible revision and verify which primitives it supplies
for sender/receiver placement, read-only source mounts, authenticated
transport, and observing pass completion. Keep Kubernetes ownership, site
verification, and checkpoint decisions in VMO. Do not register a
`CnsRelocateVolume` mover in this phase.

## 5. Prepare and verify each target

When the parent permits execution, advance an SWM to `PreparingTargets`.
Recheck the namespace's source set against its plan; verify the live
bidirectional PVC/PV binding, UIDs and handle. Exclude migration-created
target claims from source enumeration only after verifying their identities
and ownership chain. Otherwise the second reconcile could mistake a new
target for an unreviewed source.

For each VolumeCopy, `Prepare` performs these idempotent steps:

1. Verify the resolved target class, its policy and the target datastore.
   In particular, check the CSI operator's default policy now that multi-site
   is configured; Planning deliberately deferred this lookup. Wait for CSI
   configuration and topology tags to converge rather than provisioning on
   an unverified site.
2. Create or recover the owned temporary filesystem PVC using the resolved
   target class and compatible access modes, sized for at least the source
   PV capacity and PVC request. For `WaitForFirstConsumer`, schedule the
   receiver with required target site **and** resolved failure-domain
   constraints so it drives provisioning. Do not set `nodeName` to bypass
   the scheduler. For RWX, verify the target can provision a file volume.
3. Before enabling any data transfer, verify the receiver's actual Node →
   Machine → vCenter identity and domain, the PVC/PV binding and UIDs,
   capacity, CSI driver, handle and PV topology. Verify through a target CNS
   lookup that the handle belongs to the expected vCenter and datastore
   and is distinct from the source. A bound PVC alone is not proof.
4. Persist the verified target identity on the VolumeCopy. A missing
   dependency is a wait; a conflicting owner, binding or backend identity
   blocks writes and names the offending object in status. Never repair a
   conflict by deleting an unknown disk or adopting a same-name replacement.

## 6. Seed copies and hand off the namespace

Once **all** targets in an SWM are verified, enter `PreCopying` if any
volume is eligible. Recheck free capacity per target datastore across the
migration before starting a pass, accounting for already provisioned targets
without counting their allocation twice. Insufficient capacity remains a
reported wait. Limit concurrent senders and receivers to bound load on live
applications.

Mount the original PVC read-only on a positively identified source Node;
write only to the verified temporary target via the receiver. For online
RWO, co-locate the reader with the current mounting Node; never detach a
live workload's disk to seed it. Skip online precopy for RWOP in use, for
a mover without precopy capability, or if a safe online mount is impossible.
Record the specific skip reason per copy. For RWX, check source placement
and access independently of target placement. No source workload is scaled,
rescheduled, or asked to stop for this pass.

Record a successful rsync exit for the pass against its source and target
identities. A timeout, `NoSpace`, Pod loss, or transfer error is not a
completed seed: retain the target and retry safely or surface a blocker.
Concurrent application writes mean that even a successful seed is **not**
a consistent final copy.

Set an SWM to `AwaitingQuiesce` when every expected VolumeCopy has a verified
target and a successful or explicitly skipped seed, and its seed process
has stopped. If all skip, transition directly from `PreparingTargets`. The
SWM condition tells the customer which namespace is ready for quiescence
and which copies were skipped. Other namespaces progress independently. The
next phase owns quiescence verification and authoritative copy; reaching this
handoff does not attest that applications have stopped.

On pause or deletion, stop scheduling new work; preserve source bindings,
verified targets, and checkpoints. Before each mutating step, re-read parent
permission and object identities. On resume or controller restart, inspect
the recorded pass and live Pods before starting another writer. If identity
changes after execution has begun, stop that operation and preserve its
records for explicit recovery. Retriable failures stay in the current phase
with a reason; use `Failed` for an unrecoverable conflict. No timeout or
approval releases the source-worker gate.

## Implementation checklist

### Reviewed plan and compute gate ([§1](#1-admit-the-reviewed-plan), [§2](#2-create-target-capacity-without-retiring-source-workers))

- [x] On the existing compute path, create mapped target MachineSets and
  wait for worker Machines and Nodes in `ensureWorkloadMigrated`.
- [ ] Consume phase 01's durable reviewed plan at `Running`; refuse absent,
  blocked or changed plans before enabling the new execution path.
- [ ] Split target worker readiness from CPMS rollout and source retirement;
  publish storage capacity readiness by domain and gate the downstream path.
- [ ] Label and verify site identity on MachineSet templates and Nodes, including replacements.
- [ ] Test direct start, inventory drift, stale labels and missing/cordoned
  target Nodes. Test restart with CPMS already updated, zero SWMs, and all
  SWMs waiting: none may trigger source scale-down. Keep compute-only coverage.

### APIs and reconcilers ([§3](#3-api-and-controller-ownership))

- [x] Expose the storage opt-in, strategy and class mappings on VCFM, and
  namespace inventory plus an immutable migration reference on SWM.
- [ ] Extend SWM status and actions; add and register the VolumeCopy API,
  scheme, generated manifests, status subresource and least-privilege roles.
- [ ] Wire SWM and VolumeCopy watches, identity checks and status aggregation.
- [ ] Use envtest to verify immutable specs, per-namespace ownership, status
  updates, collision rejection, and the hard stop despite an early approval.

### Mover and verified target provisioning ([§4](#4-volumemover-contract), [§5](#5-prepare-and-verify-each-target))

- [ ] Define the mover contract and step results; connect read-only planning
  validation and concrete method resolution to execution dispatch.
- [ ] Pin and integrate `pvc-transfer`; implement rsync `Prepare` with WFFC
  receiver placement, deferred policy checks and target CNS verification.
- [ ] Test retries after each resource creation and after binding but before
  status persistence. Reject wrong vCenter, domain, policy, capacity, handle
  or owner without starting a writer.

### Precopy and customer handoff ([§6](#6-seed-copies-and-hand-off-the-namespace))

- [ ] Implement safe reader placement, capacity rechecks, concurrency limits,
  rsync `PreCopy`, pass recovery and explicit skip results.
- [ ] Drive each SWM to `AwaitingQuiesce` only on the per-volume evidence
  above; expose progress and failures on SWM and VolumeCopy status.
- [ ] Test RWO co-location, RWOP skip, all-skipped and mixed namespaces;
  simulate low space, transfer failure, pause and restart during a pass.
  Verify no second writer, false completion, rebind or source deletion.
- [ ] Exercise two-vCenter end-to-end cases from the master plan: single-zone
  and zonal targets, RWX file volumes, CSI-migrated in-tree sources, and a
  datastore-pinned source class mapped to a suitable target. Verify applications
  can still use the original PVCs at the handoff.
