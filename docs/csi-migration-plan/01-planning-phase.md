# 01: Planning Phase

Status: Preflight, storage inventory, and blocker reporting are implemented.
Storage execution is disabled. The [implementation checklist](#7-implementation-checklist)
tracks completed and remaining code and test work by area.

Design: [vSphere Storage Transfer with VMO enhancement](https://github.com/gnufied/enhancements-1/blob/add-vmo-storage-migration/enhancements/storage/vsphere-storage-transfer-vmo.md).
See also the [repository's end-to-end plan](../plans/csi-volume-migration-plan.md).
This document describes the current controller unless a behavior is explicitly
marked as a design requirement. It covers the node replacement workflow;
VMotion has a separate planning flow and does not run this storage planner.

Planning checks the cluster and target vCenter, inventories vSphere volumes
into per-namespace `StorageWorkloadMigration` (SWM) objects, and reports
blockers. It writes migration records and events but does not reconfigure
the cluster or either vCenter, or modify source workloads or volumes.
Preflight can create and delete temporary probe VMs in the target vCenter.
Target PVCs, `VolumeCopy` objects, transfer Pods, placement changes, quiesce,
and cutover belong to the later phases in the [end-to-end plan](../plans/csi-volume-migration-plan.md#6-target-preparation-and-precopy).

## 1. State semantics

VMO never writes `spec.state`. With storage migration enabled, setting
`Running` before an explicit `Planning` pass succeeds reports `Ready=False`,
reason `PlanningRequired`, without running preflight or starting execution.
`StoragePlanned=True` with reason `Completed` admits revalidation in `Running`.
Reason `NotConfigured` does not count as a successful storage plan. If
revalidation sets `StoragePlanned=False`, go back to `Planning` to resolve
the blocker and complete the checks again.

- `Pending` (default): no migration workflow runs.
- `Planning`: stops after the planning conditions without setting `startTime`.
- `Running`: after any required explicit planning pass, revalidates planning. If
  `migrateStorage: true` and planning succeeds, sets `Ready=False` with reason
  `StorageExecutionUnsupported` and leaves `StoragePlanned=True`. This happens
  even with zero inventoried volumes, before `startTime` or any disruptive
  condition. With storage migration disabled, the compute workflow can proceed.
- `Paused`: stops the workflow and reports `Ready=False`, reason `Paused`,
  for an in-progress migration. Resume by setting `Running`.

With `status.startTime` already set, `Planning` or `Pending` (including an
empty state) stops the workflow with `Ready=False`, reason `PlanningAfterStart`.

## 2. Reconcile loop

The [migration reconciler](../../internal/controller/vmwarecloudfoundationmigration_controller.go)
runs `InfrastructurePrepared` (preflight) before `StoragePlanned`. The first
condition beyond planning is `DestinationInitialized`.

In `Planning`, `Ready=False` has reason `Planning` while checks run,
`WaitingOnRunningAfterPlanning` when both planning conditions pass, or
`PlanBlocked` when the storage planner finds blockers. Preflight errors are
reported on `InfrastructurePrepared`. A successful plan is saved together with
the boundary status instead of writing an intermediate `Ready=Planning`
update. The review boundary, storage blockers, and unsupported storage execution
requeue after five minutes (`storage.PlanningResync`).

### Plan freshness

Before `status.startTime` is set, a planning condition is complete only if it
is `True` for the current `metadata.generation`. Changing `spec.state` from
`Planning` to `Running`, or editing other spec fields, triggers revalidation.
With storage enabled, once preflight passes, `StoragePlanned` refreshes the
inventory on every pre-start pass, even if it already succeeded in the same
generation. This includes PVC events and the periodic resync (section 3.10).
The refresh rewrites the current inventory; it does not compare it against
a frozen, previously reviewed plan.

The reconciler persists `status.startTime` before the first disruptive handler
it runs, not when it first sees `Running`. Once `startTime` is set, planning
conditions that are `True` stay complete across generation changes.

### Status and execution guards

`updateStatus` merges condition changes with the latest status for the same UID
and ignores stale-generation updates. Before execution, a newer generation may
downgrade a successful planning condition. A same-generation refresh may
downgrade `StoragePlanned=True` only if the committed condition still matches
the snapshot used by this reconcile. The merge also lets
`PlanningAfterStart`, `PlanningRequired`, or `StorageExecutionUnsupported` replace `Ready=True`
when rejecting a newer spec generation.

Before recording the first `startTime`, the status writer checks that the
migration is not being deleted, that its generation and spec are unchanged,
that it is still `Running`, and that both planning conditions are satisfied.
A concurrent spec change prevents the first disruptive handler from running
on a stale plan.

## 3. `StoragePlanned` handler

[`StorageController.EnsureStoragePlanned`](../../internal/controller/storage/planning.go)
collects inventory, checks target datastore policy compatibility, and writes
plans. The inventory and blocker rules live in
[`internal/storageplan`](../../internal/storageplan).

### 3.1 Storage migration not enabled

When `spec.migrateStorage` is false and preflight has passed, the handler
deletes stale planning SWMs and sets `StoragePlanned=True`, reason
`NotConfigured`. When `migrateStorage` is true, inventory runs even if the
optional `spec.storage` configuration is omitted.

### 3.2 Inventory

1. List PVs and select native vSphere CSI PVs (`spec.csi.driver:
   csi.vsphere.vmware.com`), in-tree `spec.vsphereVolume` PVs, and PVs
   annotated `pv.kubernetes.io/migrated-to: csi.vsphere.vmware.com`.
2. Any PV not in `Bound` phase gets the plan-wide blocker `UnboundVolume`.
   A bound PV must have a claim reference with a nonempty UID, a PVC at the
   referenced name and namespace with that UID, and
   `pvc.spec.volumeName` equal to the PV name. Otherwise the planner
   records `PVCBindingMismatch` and does not add the volume to an SWM.
3. After validating the binding, skip generic ephemeral claims. The planner
   identifies them by a `v1` Pod controller owner reference on the PVC; it
   does not record a blocker solely because the claim is ephemeral.
4. Group the remaining volumes by PVC namespace, one SWM per namespace.
   Each entry records the source PVC and PV names and UIDs, the CSI volume
   handle or in-tree volume path when present, and the target failure domain
   when resolved.

### 3.3 Per-volume checks

Each failed check adds a `{reason, message}` blocker to the volume
(`status.volumes[].blockers`, see section 5).

- `SourceVolumeHandleMissing`: the PV does not provide a CSI volume handle
  or in-tree vSphere volume path.
- `RawBlockUnsupported`: the PV uses `volumeMode: Block`.
- `StaticVolumeUnsupported`: the PVC does not reference an existing
  StorageClass.
- `ImmediateBindingUnsupported`: the source StorageClass does not use
  `WaitForFirstConsumer`.
- `StorageClassPinnedToSource`: the source class has a `datastoreurl`
  parameter (case-insensitive) or nonempty `allowedTopologies`.
- `StoragePolicyMissing`: the source class has no nonempty `storagepolicyname`
  parameter, or its non-default policy is missing or incompatible with the
  target datastore (section 3.5).
- `TargetFailureDomainUnresolved`: no override, mapping, or single-target
  fallback resolves the target (section 3.4).
- `TargetFailureDomainInvalid`: the PVC override does not name an entry in
  `spec.failureDomains`.
- `IncompatiblePodTopology`: a non-terminal Pod uses inventoried PVCs
  resolving to different target failure domains.

StorageClass checks use the PVC's **source** class even when a
`storageClassMapping` entry exists. Planning checks that mapped target classes
exist (section 3.6) but does not apply the mapping. There is no blocker based
solely on the PV being in-tree, CSI-migrated, or a vSAN file volume (`file:`
handle); inventory support does not imply target provisioning or copy support.

### 3.4 Target failure domain resolution

Source failure domain of a PV:

1. Evaluate the required PV node-affinity terms against the region and zone
   of the source Infrastructure failure domains. The planner recognizes
   `topology.csi.vmware.com/openshift-region`,
   `topology.csi.vmware.com/openshift-zone`, `topology.kubernetes.io/region`,
   and `topology.kubernetes.io/zone`. Only a unique match across the
   alternative terms resolves a source domain.
2. If there is no required node affinity and exactly one source failure
   domain, use that domain. Otherwise, without a unique match, the source
   domain remains unknown.

Target failure domain:

```
migration.openshift.io/target-failure-domain annotation on the PVC
  -> failureDomainMappings[sourceFD]
  -> the only entry in spec.failureDomains, if there is exactly one
  -> TargetFailureDomainUnresolved
```

An invalid override blocks the volume rather than falling back. The
single-target fallback applies to volume placement; it does not bypass
the compute workflow's failure-domain mapping validation.

`IncompatiblePodTopology` is computed from current Pods (any phase except
`Succeeded`/`Failed`). Workloads scaled to zero are not checked.

### 3.5 Storage policy checks

Planning skips PBM lookup for any source class whose policy name is
`openshift-storage-policy-<infraID>`. The CSI operator creates that default
policy after the target vCenter is added to Infrastructure; the enhancement
defers its verification to target preparation.

For other named policies with a resolved target failure domain,
[`internal/vsphere/pbm.go`](../../internal/vsphere/pbm.go) uses `QueryProfile`
and `RetrieveContent` to find the policy by name, then `CheckRequirements`
against the exact `topology.datastore` in the target failure domain.
Compatibility results are cached per vCenter, policy, datacenter, and datastore
for the pass. A missing policy or an incompatible datastore is a blocker;
connection, permission, or PBM query failures are reconcile errors instead.

### 3.6 Cluster-level checks

These blockers appear in the migration's `StoragePlanned` condition message,
not on individual volumes:

- `UnboundVolume`, `PVCBindingMismatch`: inventory failures (section 3.2).
- `TopologyCategoriesConflict`: there is one target failure domain and the
  CSI driver's nonempty `spec.driverConfig.vSphere.topologyCategories` is
  not exactly `openshift-zone` and `openshift-region` (either order).
- `TargetTopologyOverlapsSource`: a target shares both region and zone
  with a source failure domain.
- `StorageClassMappingTargetMissing`: a target named in
  `spec.storage.storageClassMapping` does not exist, even if no inventoried
  volume currently uses the corresponding source class.
- `PlatformNamespaceUnsupported`: an inventoried PVC belongs to a platform
  namespace outside the allowlist in section 3.11.

### 3.7 Consumers

For each non-terminal Pod that uses an inventoried PVC, the planner follows
controller owner references through `apps/v1` ReplicaSets, Deployments,
StatefulSets, and DaemonSets and `batch/v1` Jobs and CronJobs. It verifies
the UID of each fetched owner. It records an unsupported or deleted owner by
reference and stops there; a bare Pod is recorded itself. The resulting
consumer list is deduplicated by UID and is informational, not a quiesce check.

### 3.8 Writing SWMs

- SWMs are named `vcf-storage-<first 8 characters of migration UID>` and
  labeled `migration.openshift.io/migration-uid=<uid>`. They have no owner
  reference to the migration because it lives in a different namespace.
- The controller sets `spec.migrationRef` at creation and rejects a reference
  mismatch on an existing SWM. It does not rewrite customer action fields.
  For SWMs with phase empty or `Planning`, it writes `status.phase: Planning`,
  `status.volumes`, `status.consumers`, and `Planned=True` (`NoBlockers`) or
  `Planned=False` (`Blocked`, `<n> of <m> volumes blocked`). `Planned`
  reflects volume blockers in that namespace, not plan-wide blockers.
- A namespace-local failure becomes a plan-wide `ConsumerResolutionFailed`,
  `NamespaceTerminating`, or `StoragePlanWriteFailed` blocker. The planner
  continues with the remaining namespaces unless reconciliation is no
  longer permitted.
- The controller deletes its own stale SWMs with phase empty or `Planning`
  when a namespace leaves the inventory, when a predecessor's plan remains,
  when the disabled-storage handler runs, or when the migration record is
  released before finalizer removal. A deletion request alone does not
  release the record: the migration must be complete or an administrator
  must set `migration.openshift.io/allow-deletion: "true"`. The planner does
  not update or delete SWMs past `Planning`.

### 3.9 Migration condition

- `StoragePlanned=True`, reason `Completed`: "Planned <m> volumes in <k> namespaces".
- `StoragePlanned=False` and `Ready=False`, both with reason `PlanBlocked`:
  a bounded summary of blocked volumes and namespaces, plan-wide blockers,
  and a pointer to SWM status.

Reported blockers trigger the five-minute requeue without a reconcile error.
Inventory or PBM read failures that prevent planning go through the reconcile
error path instead.

### 3.10 Watches

The metadata-only PVC watch (`builder.OnlyMetadata`) enqueues the singleton
`cluster` migration when storage is enabled, the state is `Planning` or
`Running`, and `startTime` is unset. Updates to generation, annotations,
owner references, or deletion timestamp can trigger a refresh; an update
that only changes server-managed metadata does not. The planner lists PVs,
PVCs, Pods, and StorageClasses with `KubeClient` on each pass. Changes without
a matching PVC event are picked up on the periodic resync.

### 3.11 Platform namespaces

Among namespaces prefixed `openshift-` or `kube-`, only
`openshift-monitoring` and `openshift-image-registry` are allowed by planning.
Other platform namespaces with inventoried volumes still get an SWM, but
also cause a plan-wide `PlatformNamespaceUnsupported` blocker. Planning
does not quiesce operator-managed workloads in either allowlisted namespace.

## 4. Storage preflight

In `runPreflightChecks`:

- With `spec.migrateStorage: false`, `checkNoVSphereCSIPersistentVolumes`
  blocks native PVs using `spec.csi.driver: csi.vsphere.vmware.com` and
  suggests enabling storage planning or removing those PVs. This check does
  not use the broader in-tree and migrated-volume detection in section 3.2.
  `StorageController.CheckStorageManagement` requires the vSphere
  `ClusterCSIDriver` to be `Removed`. `Storage/cluster` not being `Unmanaged`
  or `Removed` is a warning, not a blocker.
- With `spec.migrateStorage: true`, preflight skips that PV check and requires
  the vSphere `ClusterCSIDriver` to be `Managed`. The opt-in controls both
  checks, regardless of whether `spec.storage` is set.

## 5. Planning API

- [`VmwareCloudFoundationMigration`](../../api/v1alpha1/vmwarecloudfoundationmigration_types.go):
  `migrateStorage` defaults to `false`; `spec.storage` is optional and allowed
  only when `migrateStorage` is `true`. The CRD rejects newly enabling
  `migrateStorage` after `status.startTime` is set. The API accepts `Auto`
  (default) and `Rsync` for `spec.storage.dataMigrationStrategy`, but planning
  does not select a mover.
- [`StorageWorkloadMigration`](../../api/v1alpha1/storageworkloadmigration_types.go):
  `status.phase` remains `Planning` whether or not there are blockers.
  The `Planned` condition summarizes per-volume blockers.
  `status.volumes[].blockers` is a list keyed by `reason`, with a
  `message` of up to 1024 characters.

## 6. RBAC

The [manager role](../../config/rbac/role.yaml) grants PVC get/list/watch,
StorageClass get/list, owner lookups for ReplicaSets, StatefulSets, DaemonSets,
Jobs, and CronJobs, plus SWM get/list/watch/create/update/delete and SWM
status get/update/patch. Planning also uses existing read permissions for
Deployments, PVs, Pods, Infrastructure, and `ClusterCSIDriver`. The planner
does not list Namespace objects.

## 7. Implementation checklist

### Planning APIs ([§5](#5-planning-api))

- [x] Add the v1alpha1 storage opt-in and require it for `spec.storage`.
- [x] Expose SWM status for volume identities, target domains, consumers, and blockers.
- [x] Reject newly enabling `migrateStorage` after `startTime`;
  [envtest](../../internal/controller/storage_planning_envtest_test.go) covers this rule.
- [x] Use CEL to allow `spec.storage` edits only before `startTime` and only
  when both the old and new states are `Pending` or `Planning`.

### State transitions and plan freshness ([§1](#1-state-semantics), [§2](#2-reconcile-loop))

- [x] Publish the planning result before `DestinationInitialized`. In `Running`
  with storage enabled, report `StorageExecutionUnsupported` even for an empty plan.
- [x] Refresh pre-start inventory even for the same generation; guard status
  writes and the first `startTime` against stale results.
- [x] Cover refresh, execution guards, and `startTime` ordering in
  [controller tests](../../internal/controller/storage_planning_test.go).
- [x] Require successful `Planning` before a storage-enabled start.
- [x] Test that a direct start in `Running` reports `PlanningRequired` and leaves `startTime` unset.
- [ ] Compare inventory with the reviewed plan on transition to `Running`;
  require another review for a new or replaced PVC or PV. Checks before later
  disruptive transitions belong to execution.
- [ ] Test new and replaced volumes, including a replacement with the same
  name but a different UID, and an unchanged inventory that passes revalidation.

### Inventory, topology, and mover selection ([§3.2](#32-inventory), [§3.4](#34-target-failure-domain-resolution), [§3.7](#37-consumers))

- [x] Verify bindings and record PVC and PV identities by namespace.
- [x] Resolve target domains by override, mapping, then single-target fallback;
  flag non-terminal Pods using volumes mapped to different domains.
- [x] Record each observed consumer once by UID, including bare Pods and
  owners identified only by reference.
- [x] Cover bindings, topology, blockers, and owner resolution in
  [planner tests](../../internal/storageplan/plan_test.go).
- [ ] Report a planning blocker for bound generic ephemeral claims.
- [ ] Update the planner test that currently expects those claims to be skipped;
  verify that the plan is blocked instead.
- [ ] Resolve `spec.storage.dataMigrationStrategy` to a concrete mover for each
  volume. Creating a `VolumeCopy` belongs to target preparation.
- [ ] Test mover selection for both the default `Auto` and explicit `Rsync` strategies.

### StorageClass mapping, policy, and capacity ([§3.3](#33-per-volume-checks), [§3.5](#35-storage-policy-checks), [§3.6](#36-cluster-level-checks))

- [x] Report missing mapped target classes even if no volume uses their source.
- [x] Check named non-default policies against the exact target datastore;
  [PBM simulator tests](../../internal/vsphere/pbm_test.go) cover lookup and compatibility.
- [ ] Validate that the resolved target class can provision the volume in its
  target domain. Allow an Immediate-binding or pinned source class only with
  a suitable explicit mapping.
- [ ] Test each restricted source class with and without a suitable mapping.
- [ ] Use the resolved target class for the PBM check and the default-policy
  exception. Verification of the operator-created policy belongs to target preparation.
- [ ] Test a mapping where the source and target name different policies;
  the target policy must determine the result.
- [ ] Block a plan if the total space needed on a target datastore across all
  namespaces exceeds its free space.
- [ ] Test two namespaces that each fit on a datastore alone but exceed its
  capacity together.

### SWM lifecycle and blocker reporting ([§3.1](#31-storage-migration-not-enabled), [§3.8](#38-writing-swms), [§3.9](#39-migration-condition), [§3.11](#311-platform-namespaces))

- [x] Publish namespace plans with per-volume reasons and messages. Report
  namespace-local failures while continuing to plan other namespaces.
- [x] Report `Completed` or `PlanBlocked` on the migration and distinguish
  blockers from errors that prevent planning.
- [x] Inventory unsupported platform namespaces while reporting a plan-wide blocker.
- [x] Clean up operator-owned stale planning records, including when storage
  is disabled; report `NotConfigured` in the disabled case.
- [x] Cover cleanup and namespace-local failures in
  [lifecycle tests](../../internal/controller/storage_planning_lifecycle_test.go).

### Preflight, watches, and permissions ([§4](#4-storage-preflight), [§3.10](#310-watches), [§6](#6-rbac))

- [x] Select PV and CSI management-state checks using `migrateStorage`,
  including when `spec.storage` is omitted.
- [x] Enqueue eligible pre-start migrations on planning-relevant PVC metadata changes.
- [x] Grant inventory reads, the PVC watch, and SWM lifecycle and status permissions.
- [x] Cover management-state checks, watch predicates, stale plans, and policy
  selection in [storage controller tests](../../internal/controller/storage/planning_test.go).
- [x] Verify persisted plans, blocker changes after annotation edits, and
  generation revalidation in [envtest](../../internal/controller/storage_planning_envtest_test.go).
