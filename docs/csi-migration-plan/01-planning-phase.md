# 01: Planning Phase

Status: Preflight, live storage inventory, eligibility checks, and blocker
reporting are implemented. Storage
execution is disabled. The [implementation checklist](#7-implementation-checklist)
tracks completed and remaining code and test work by area.

Phase 01 owns storage discovery and eligibility checks. [Phase 02](02-target-preparation-and-precopy.md)
will prepare targets and check each namespace again before precopy.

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
and cutover belong to the later phases in the [end-to-end plan](../plans/csi-volume-migration-plan.md#workflow-description).

## 1. State semantics

VMO never writes `spec.state`. With storage migration enabled, set
`spec.state: Planning` and wait for `StoragePlanned=True` with reason
`Completed` before setting `Running`. A storage-disabled plan (`NotConfigured`)
does not qualify. The API server rejects creating a storage migration in
`Running`. If the planning admission policy is unavailable, the controller
reports `Ready=False` with reason `PlanningRequired` for an update to `Running`
without a successful plan.

- `Pending` (default): no migration workflow runs.
- `Planning`: stops after the planning conditions without setting `startTime`.
- `Running`: with storage enabled, refreshes the namespace SWMs. If there
  are no blockers, records `status.startTime` before starting
  [Phase 02 infrastructure setup](02-target-preparation-and-precopy.md).
  Once the start time is set, admission prevents changes to `spec.migrateStorage`.
- `Paused`: stops the workflow and reports `Ready=False`, reason `Paused`,
  for an in-progress migration. Resume by setting `Running`.

Once `status.startTime` is set, the API server only accepts state changes to
`Running` or `Paused`.

## 2. Reconcile loop

The [migration reconciler](../../internal/controller/vmwarecloudfoundationmigration_controller.go)
runs `InfrastructurePrepared` (preflight) before `StoragePlanned`. The first
condition beyond planning is `DestinationInitialized`.

In `Planning`, `Ready=False` has reason `Planning` while checks run,
`WaitingOnRunningAfterPlanning` when both planning conditions pass, or
`PlanBlocked` when the storage planner finds blockers. Preflight errors are
reported on `InfrastructurePrepared`. A successful plan is saved together with
the boundary status instead of writing an intermediate `Ready=Planning`
update. Waiting for `Running`, storage blockers, and unsupported storage execution
requeue after five minutes (`storage.PlanningResync`).

### Plan freshness

Before `status.startTime` is set, a planning condition is complete only if it
is `True` for the current `metadata.generation`. Changing `spec.state` from
`Planning` to `Running`, or editing other spec fields, triggers revalidation.
With storage enabled, once preflight passes, the `StoragePlanned` handler
rechecks inventory even if it already succeeded in the same generation. This
includes PVC events and the periodic resync (section 3.10). SWMs still in
`Planning` are updated when namespaces or their volumes change, including while
the recorded storage workflow is waiting for execution support. Unchanged SWMs
are left alone. A volume blocker is recorded on its SWM and contributes to the
parent `PlanBlocked` status.
The `StoragePlanningAccepted` condition records that the migration entered
`Running` after successful planning. New blockers can make `StoragePlanned`
false; the controller retries them in `Running` without requiring another
planning pass.

The reconciler persists `status.startTime` after successful revalidation, before
making infrastructure changes. Once it is set, the infrastructure preflight
stays complete across generation changes, while the recorded storage workflow
continues to refresh its storage inventory.

### Status and execution guards

`updateStatus` merges condition changes with the latest status for the same UID
and ignores stale-generation updates. Before execution, a newer generation may
downgrade a successful planning condition. A same-generation refresh may
downgrade `StoragePlanned=True` only if the committed condition still matches
the snapshot used by this reconcile.

Before recording the first `startTime`, the status writer checks that the
migration is not being deleted, that its generation and spec are unchanged,
that it is still `Running`, and that both planning conditions are satisfied.
A concurrent spec change prevents the first disruptive handler from running
on a stale plan.

## 3. `StoragePlanned` handler

[`StorageController.EnsureStoragePlanned`](../../internal/controller/storage/planning.go)
collects inventory, checks the target datastores, and writes namespace plans.
The inventory and
blocker rules live in [`internal/storageplan`](../../internal/storageplan);
the vCenter checks live in [target.go](../../internal/controller/storage/target.go).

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
3. Group the volumes by PVC namespace, one SWM per namespace. Generic
   ephemeral claims (identified by a `v1` Pod controller owner reference on
   the PVC) are kept in the inventory and blocked (section 3.12). Each entry
   records the source PVC and PV names and UIDs, the CSI volume handle or
   in-tree volume path when present, the target failure domain when resolved,
   the resolved target inputs (`target`), and the concrete mover
   (`dataMigrationMethod`).

### 3.3 Per-volume checks

Each failed check adds a `{reason, message}` blocker to the volume
(`status.volumes[].blockers`, see section 5).

- `SourceVolumeHandleMissing`: the PV does not provide a CSI volume handle
  or in-tree vSphere volume path.
- `EphemeralVolumeUnsupported`, `InTreeVolumeUnsupported`,
  `FileVolumeUnsupported`: source eligibility (section 3.12).
- `VolumeSizeUnknown`: neither the PV capacity nor the PVC storage request
  is set.
- `RawBlockUnsupported`: the PV uses `volumeMode: Block`, which the Rsync
  mover cannot copy.
- `DataMigrationStrategyUnsupported`: the strategy does not resolve to a
  supported mover.
- `StaticVolumeUnsupported`: the PVC names no StorageClass, or names an
  unmapped class that does not exist.
- `TargetStorageClassMissing`: the mapped target class does not exist.
- `TargetProvisionerUnsupported`: the effective target class does not use
  the `csi.vsphere.vmware.com` provisioner.
- `ImmediateBindingUnsupported`: the effective target class does not use
  `WaitForFirstConsumer`.
- `StorageClassPinnedToSource`: the effective target class's
  `allowedTopologies` exclude the target failure domain, or its
  `datastoreurl` parameter (case-insensitive) does not match the target
  datastore URL.
- `ReclaimPolicyNotRetain`: the effective target class does not use
  `reclaimPolicy: Retain` (an omitted policy defaults to `Delete`).
- `StoragePolicyMissing`: the effective target class has no nonempty
  `storagepolicyname` parameter, or its non-default policy is missing or
  incompatible with the target datastore (section 3.5).
- `TargetFailureDomainUnresolved`: no override, mapping, or single-target
  fallback resolves the target (section 3.4).
- `TargetFailureDomainInvalid`: the PVC override does not name an entry in
  `spec.failureDomains`.
- `IncompatiblePodTopology`: a non-terminal Pod uses inventoried PVCs
  resolving to different target failure domains.

StorageClass checks use the **effective target** class: the
`storageClassMapping` target for the PVC's class when an entry exists, and
the PVC's class otherwise. An Immediate-binding or pinned source class is
therefore allowed only with a suitable mapping. Messages for an unmapped
class suggest adding a mapping.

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

PBM checks use the effective target class's policy. Planning skips the PBM
lookup when that policy is `openshift-storage-policy-<infraID>`. The CSI
operator creates that default policy after the target vCenter is added to
Infrastructure; the enhancement defers its verification to target
preparation.

For other named policies with a resolved target failure domain,
[`internal/vsphere/pbm.go`](../../internal/vsphere/pbm.go) uses `QueryProfile`
and `RetrieveContent` to find the policy by name, then `CheckRequirements`
against the exact `topology.datastore` in the target failure domain.
Compatibility results are cached per vCenter, policy, datacenter, and datastore
for the pass. A missing policy or an incompatible datastore is a blocker;
connection, permission, or PBM query failures are reconcile errors instead.
The same pass reads each target datastore's identity, URL, and free space
([`internal/vsphere/datastore.go`](../../internal/vsphere/datastore.go)).

### 3.6 Cluster-level checks

These blockers appear in the migration's `StoragePlanned` condition message,
not on individual volumes:

- `UnboundVolume`, `PVCBindingMismatch`: inventory failures (section 3.2).
- `TopologyCategoriesConflict`: there is one target failure domain and the
  CSI driver's nonempty `spec.driverConfig.vSphere.topologyCategories` is
  not exactly `openshift-zone` and `openshift-region` (either order).
- `TargetTopologyOverlapsSource`: a target shares both region and zone
  with a source failure domain.
- `SourceTopologyUnavailable`: the source inventory does not resolve to the
  region and zone declared in Infrastructure using the CSI credentials.
  This check also runs with no PVs or PVCs.
- `StorageClassMappingTargetMissing`: a target named in
  `spec.storage.storageClassMapping` does not exist, even if no inventoried
  volume currently uses the corresponding source class.
- `PlatformNamespaceUnsupported`: an inventoried PVC belongs to a platform
  namespace outside the allowlist in section 3.11.
- `InsufficientDatastoreCapacity`: planned target sizes on one datastore
  exceed its free space (section 3.12).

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
- `Planning` and pre-start `Running` both reconcile planning-phase SWMs.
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
`Running`, and either `startTime` is unset or the storage workflow was recorded.
Updates to generation, annotations,
owner references, or deletion timestamp can trigger a refresh; an update
that only changes server-managed metadata does not. The planner lists PVs,
PVCs, Pods, and StorageClasses with `KubeClient` on each pass. Changes without
a matching PVC event, such as a deleted SWM or a replaced StorageClass, are
picked up on the periodic resync.

### 3.11 Platform namespaces

Among namespaces prefixed `openshift-` or `kube-`, only
`openshift-monitoring` and `openshift-image-registry` are allowed by planning.
Other platform namespaces with inventoried volumes still get an SWM, but
also cause a plan-wide `PlatformNamespaceUnsupported` blocker. Planning
does not quiesce operator-managed workloads in either allowlisted namespace.

### 3.12 Additional storage eligibility checks

These checks run during `Planning` and pre-start `Running`.
Inventory support is not execution support: unsupported bound volumes stay
visible as blocked SWM entries rather than being silently left behind.
Where support has not been verified, the planner fails closed; there is no
switch to enable these cases.

- **Source eligibility.** Bound generic ephemeral claims are blocked with
  `EphemeralVolumeUnsupported`. In-tree (`spec.vsphereVolume`) and
  CSI-migrated (`pv.kubernetes.io/migrated-to`) sources are blocked with
  `InTreeVolumeUnsupported`, because remounting them with both vCenters
  configured has not been verified. For example, OCP 4.22 disables in-tree
  CSI migration with multiple vCenters in both the
  [CSI operator][csi-operator-migration] and [driver][csi-driver-migration].
  A volume staying mounted during precopy is not evidence that it can
  remount after a Pod restart. Neither a class mapping nor skipping the seed
  makes these volumes eligible.
- **Target eligibility.** vSAN file volumes (`file:` handle) and any PV or
  PVC access mode other than `ReadWriteOnce` or `ReadWriteOncePod` are
  blocked with `FileVolumeUnsupported`, because provisioning the required
  target file volume has not been verified.
- **Effective target class.** Section 3.3 lists the checks. They cover the
  provisioner, binding mode, `allowedTopologies` against the target region
  and zone (`topology.csi.vmware.com/openshift-*` and
  `topology.kubernetes.io/*` keys; empty terms and unknown keys match
  nothing), `datastoreurl` against the target datastore URL, `Retain`, and
  the target policy. Only the operator-created default policy lookup is
  deferred to target preparation.
- **Aggregate free space.** Each volume's planned size is the larger of its
  PV capacity and PVC request. Sizes are summed across namespaces per target
  datastore, keyed by the vCenter instance UUID and datastore managed object
  ID, so failure domains naming the same datastore count together and
  same-named datastores in different vCenters do not. The plan is blocked
  if the total exceeds the smallest free space observed in the pass. This
  is a read-only check, not a reservation; blocked volumes are counted too.
- **Mover suitability.** `Auto` (the default) and explicit `Rsync` both
  resolve to `Rsync`, recorded per volume in `dataMigrationMethod`. The
  read-only capability check rejects raw block volumes. Inability to seed
  safely while applications are running may justify a precopy skip in a later
  phase, but it does not make an unsupported volume eligible.

[csi-operator-migration]: https://github.com/openshift/vmware-vsphere-csi-driver-operator/blob/55bf9e8ab6849212e5ebbdd996f1e0e66d05b2eb/pkg/operator/driverfeaturescontroller.go#L101-L124
[csi-driver-migration]: https://github.com/openshift/vmware-vsphere-csi-driver/blob/a267a1b211756adc590add702ce90e608fb314ea/pkg/csi/service/vanilla/controller.go#L2383-L2401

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
  (default) and `Rsync` for `spec.storage.dataMigrationStrategy`; planning
   resolves both to the `Rsync` mover.
- [`StorageWorkloadMigration`](../../api/v1alpha1/storageworkloadmigration_types.go):
  `status.phase` remains `Planning` whether or not there are blockers.
  The `Planned` condition summarizes per-volume blockers.
  `status.volumes[].blockers` is a list keyed by `reason`, with a
  `message` of up to 1024 characters. `status.volumes[].target` records the
  resolved target server, datastore, effective StorageClass (name and UID),
  storage policy, and planned capacity; `status.volumes[].dataMigrationMethod`
  records the concrete mover.

## 6. RBAC

The [manager role](../../config/rbac/role.yaml) grants PVC get/list/watch,
StorageClass get/list, owner lookups for ReplicaSets, StatefulSets, DaemonSets,
Jobs, and CronJobs, plus SWM get/list/watch/create/update/delete and SWM
status get/update/patch. Planning also uses existing read permissions for
Deployments, PVs, Pods, Infrastructure, and `ClusterCSIDriver`.
The planner does not list Namespace objects.

## 7. Implementation checklist

### Planning APIs ([§5](#5-planning-api))

- [x] Add the v1alpha1 storage opt-in and require it for `spec.storage`.
- [x] Expose SWM status for volume identities, target domains, consumers, and blockers.
- [x] Expose resolved target inputs and the concrete mover per SWM volume;
  envtest validates the generated schema.
- [x] Reject changes to `migrateStorage` after `status.startTime` is set;
  [API tests](../../api/v1alpha1/transition_validation_test.go) cover this rule.
- [x] Use CEL to allow `spec.storage` edits only before `startTime` and only
  when both the old and new states are `Pending` or `Planning`.

### State transitions and plan freshness ([§1](#1-state-semantics), [§2](#2-reconcile-loop))

- [x] Publish the planning result and persist `status.startTime` before
  `DestinationInitialized`, including when the inventory is empty.
- [x] Refresh pre-start inventory even for the same generation; guard status
  writes and the first `startTime` against stale results.
- [x] Cover refresh, execution guards, and `startTime` ordering in
  [controller tests](../../internal/controller/storage_planning_test.go).
- [x] Report `PlanningRequired` when storage is enabled and `Running` is
  requested without successful storage planning.
- [x] In pre-start `Running`, create and update namespace SWMs from live
  inventory, leave unchanged SWMs alone, and retry blockers. Covered by
  [controller tests](../../internal/controller/storage_refresh_test.go) and
  [envtest](../../internal/controller/storage_planning_envtest_test.go).

### Inventory, topology, and mover selection ([§3.2](#32-inventory), [§3.4](#34-target-failure-domain-resolution), [§3.7](#37-consumers), [§3.12](#312-additional-storage-eligibility-checks))

- [x] Verify bindings and record PVC and PV identities by namespace.
- [x] Resolve target domains by override, mapping, then single-target fallback;
  flag non-terminal Pods using volumes mapped to different domains.
- [x] Record each observed consumer once by UID, including bare Pods and
  owners identified only by reference.
- [x] Cover bindings, topology, blockers, and owner resolution in
  [planner tests](../../internal/storageplan/plan_test.go).
- [x] Report a planning blocker for bound generic ephemeral claims.
- [x] Update the planner test that currently expects those claims to be skipped;
  verify that the plan is blocked instead (`TestEphemeralVolumesAreBlocked`).
- [x] Block in-tree/CSI-migrated sources without verified multi-vCenter
  remount support and RWX volumes without verified target file-volume support.
  No configuration has been verified, so these are always blocked; enabling
  any of them needs manual validation on a deployed release first.
- [x] Test that unsupported or unknown combinations block in `Planning`
  (`TestVolumeBlockers`) and on revalidation (`TestRunningBlocksUnsupportedVolumes`),
  before `startTime` or infrastructure changes.
- [x] Resolve and persist the concrete mover for each volume and validate
  its copy capabilities read-only. Creating a `VolumeCopy` belongs to
  target preparation.
- [x] Test mover selection for both the default `Auto` and explicit `Rsync`
  strategies (`TestResolvedTargetInputs`).

### StorageClass mapping, policy, and capacity ([§3.3](#33-per-volume-checks), [§3.5](#35-storage-policy-checks), [§3.6](#36-cluster-level-checks), [§3.12](#312-additional-storage-eligibility-checks))

- [x] Report missing mapped target classes even if no volume uses their source.
- [x] Check named non-default policies against the exact target datastore;
  [PBM simulator tests](../../internal/vsphere/pbm_test.go) cover lookup and compatibility.
- [x] Validate that the resolved target class can provision the volume in its
  target domain. Allow an Immediate-binding or pinned source class only with
  a suitable explicit mapping.
- [x] Test each restricted source class with and without a suitable mapping
  (`TestEffectiveTargetStorageClass`, `TestTargetClassDatastoreURL`).
- [x] Require `Retain` on the effective target class. Test that a class
  using `Delete` or the default reclaim policy blocks planning.
- [x] Use the resolved target class for the PBM check and the default-policy
  exception. Verification of the operator-created policy belongs to target preparation.
- [x] Test a mapping where the source and target name different policies;
  the target policy must determine the result
  ([simulator test](../../internal/controller/storage/target_test.go)
  `TestTargetPolicyDeterminesPlanning`).
- [x] Block a plan if the total space needed on a target datastore across all
  namespaces exceeds its free space.
- [x] Test two namespaces that each fit on a datastore alone but exceed its
  capacity together (`TestAggregateDatastoreCapacityAcrossNamespaces`, simulator).
  `TestDatastoreDemandsKeyedByVCenterAndDatastore` covers shared datastores
  and same-named datastores in different vCenters.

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

### Deferred

- [ ] Manually verify the checks above on a cluster with two vCenters,
  including real datastore free space, datastore URLs, and PBM policies.
  Automated coverage uses fakes and the govmomi simulator only.
- [ ] Enable in-tree/CSI-migrated sources or file (RWX/ROX) volumes once support is
  verified for a deployed release; until then they stay blocked.
