# Phase 02 follow-up: vSphere CSI startup and target worker fencing

Follow-up to [Phase 02: Target preparation and precopy](docs/csi-migration-plan/02-target-preparation-and-precopy.md).

## Later snapshot: fencing left no eligible node for the migration operator

**Result:** The same migration recovered from the CSI startup failure and
rolled the control plane and three workers onto the target vCenter. It did
not complete. The fenced target workers could run OVN and CSI, but not the
replacement migration operator pod or several other cluster workloads. The
last source worker was cordoned and its drain was blocked by PodDisruptionBudgets.

Read-only snapshot collected **2026-12-11, 20:35:25–20:36:51 UTC** on `vs-510`
(`lab3-nested-devqe`, OpenShift `5.1.0-ec.3`) through bastion `192.168.1.239`.
`openshift-vcf-migration/cluster` was generation 4, UID
`c9fc01f7-93b0-4525-9087-537992fd227e`, created at 16:55:54 UTC. Its start
time was still 17:03:56 UTC, and the retained `MigrationStarted` Event refers
to that UID. This is a later snapshot of the earlier run, not a recreated CR.

### Migration and node placement

- At **17:59:18 UTC**, `MultiSiteConfigured` changed to `True`; the deployed
  `v0.3.1` also reported `StorageExecutionUnsupported`. After `v0.3.2` started,
  a `WorkersCreated` Event at **18:18:21 UTC** recorded the target MachineSet
  creation. The stored `StorageCSIReady=True` condition last transitioned
  at **19:03:36 UTC**. At **19:31:49 UTC**, Events recorded that the
  control-plane rollout completed and the source worker MachineSet was
  scaled to zero.
- Machine API placement showed three control-plane and three worker Machines
  on target `vc01-lab1.devqe.ibmc.devcluster.openshift.com`, all `Running`
  with `Ready` nodes. The control-plane MachineSet had three updated and
  ready replicas. The three target worker nodes (`-54l4t`, `-d7f2w`,
  `-rv5s9` under `lab3-nested-cmt9h-worker-target-fd-1`) and their MachineSet
  template carried exactly
  `migration.openshift.io/storage-target=c9fc01f7-93b0-4525-9087-537992fd227e:NoSchedule`.
  This taint blocks new scheduling without a matching toleration; it is not
  an eviction taint. The three control-plane nodes carried
  `node-role.kubernetes.io/master:NoSchedule`, not the worker fence.
- Source `vc01-lab3.devqe.ibmc.devcluster.openshift.com` had one Machine/node
  left, `lab3-nested-cmt9h-worker-0-lndr7`. The Machine was `Deleting` from
  19:31:49 UTC and still reported `poweredOn`. The node was `Ready` but
  cordoned (`spec.unschedulable=true`,
  `node.kubernetes.io/unschedulable:NoSchedule`); the other two old worker
  Machines and nodes were absent. Placement and power state here come from
  OpenShift, not an independent vCenter inventory check.
- The CR still requested `Running` with `migrateStorage: true`; it showed
  `Ready=False / Progressing` and `WorkloadMigrated=False / Progressing`.
  `WorkloadMigrated` last transitioned at 18:18:21 UTC. There was no
  `SourceCleaned` condition or
  completion time. The **19:32:08 UTC** status update still said three
  source workers remained; the live count of one confirms that the count
  and wait message are stale. The remaining worker's drain was still blocked
  independently of that status.

### Why the operator and other pods could not schedule

- The migration operator's `v0.3.2` Deployment was `0/1` available and the
  CSV was `Installing / InstallWaiting`. The last leader (`…-49zqn`) renewed
  its 15-second lease at **19:32:08 UTC**. A replacement (`…-5x4wq`) briefly
  started on `-lndr7` and was stopped at **19:32:30 UTC**. Neither old pod
  was still in the API, so their container logs were unavailable. The sole
  current pod (`vcf-migration-operator-controller-manager-5f98986b6-cqfbc`)
  was `Pending`, unbound, and had never started.
  The expired lease, unavailable Deployment, and unchanged status update
  indicate that the operator was not reconciling at the snapshot.
- The live operator pod had no node selector or affinity and only three
  tolerations: `node.kubernetes.io/not-ready` and
  `node.kubernetes.io/unreachable` with `Exists`, `NoExecute`, and 300 seconds,
  and `node.kubernetes.io/memory-pressure` with `Exists` and `NoSchedule`.
  It tolerated neither the worker fence nor the control-plane taint. Its
  `FailedScheduling` Event, last observed at **20:28:19 UTC**, reported
  `0/7` nodes: one unschedulable and six with untolerated taints; preemption
  would not help. The live node taints account for those six (three fenced
  workers and three control-plane nodes).
- The Deployment referenced `quay.io/gnufied/vcf-migration-operator:v0.3.2`.
  On `-lndr7`, the image pull and start Events for `…-5x4wq` and the node's
  image cache corroborate that image; the cache and Quay both reported
  `sha256:bcb54c07a48d871b62bd12ff8aa575b76896e7b36b6753ad20ffa5e7f684de8d`
  for the tag. The Pending pod has no runtime `imageID`, and the exact local
  source revision of the image was not verified.
- All 20 Pending pods at 20:36 UTC had the same current scheduler message.
  Sampled pods without a fence toleration included the replacement default
  ingress router, `prometheus-k8s-0`, `alertmanager-main-0`, the monitoring
  admission webhook, the migration catalog pod, and the Network Observability
  operator and flowlogs pipeline. Earlier Events additionally reported a
  host-port conflict for the router and pod anti-affinity for the webhook
  while a source worker was still eligible for consideration. Those are
  separate constraints; the latest Events for these samples did not report
  affinity, volume binding, or insufficient CPU or memory as the blocker.
- The last source worker still ran the surviving router and monitoring
  replicas. At **20:25:06 UTC**, Machine API logs showed their evictions
  refused because they would violate PodDisruptionBudgets; a `DrainRequeued`
  Event recorded the timeout. The relevant budgets allowed zero disruptions.
  The fence excludes replacement pods from target workers, and the budgets
  protect the remaining replicas from eviction.

### System health and what remains unverified

The API reported ready, with the etcd, API, network, machine-config, and
storage ClusterOperators available and not degraded. Ingress was available
but degraded (`1/2` default router replicas), and monitoring was unavailable,
progressing, and degraded. ClusterVersion was available but reported a
reconcile error because monitoring was unavailable.

The vSphere CSI controller was `2/2` ready and the node DaemonSet was `7/7`.
On all three fenced workers, OVN node pods were ready, the CSI node pods
were ready (their `Exists` toleration matches the fence), and `CSINode` and
`CSINodeTopology` confirmed registration and `target-region/target-zone-1`.
The remaining source node also registered and resolved CSI topology to
`default/default`. This confirms recovery from the earlier CSI failure;
it does not identify the change that resolved it. There were no PVs, PVCs,
or `StorageWorkloadMigration` objects. This run did not verify volume
provisioning, attach/remount, precopy, or recovery on a replacement fenced
worker.

Before repeating source worker scale-down, verify that the migration
operator and the system replicas needed for drain can schedule with the
fence still in place. Test operator rescheduling and the ingress and
monitoring disruption budgets, while confirming ordinary workloads remain
excluded from fenced workers.

## Earlier snapshot: vSphere CSI startup fails after adding the second vCenter

**Result:** The migration stayed `Running` at
`MultiSiteConfigured=False / WaitingForVSpherePods`. The vSphere CSI controller
repeatedly exited during topology initialization, and none of the six source
nodes resolved CSI region and zone. The destination tags were present and
correctly attached. The source-side topology was unusable to CSI; the
investigation could not establish whether the source categories or tags were
missing, attached incorrectly, or invisible to the driver's vCenter identity.

Read-only snapshot of `openshift-vcf-migration/cluster` on `vs-510`
(`lab3-nested-devqe`, OpenShift `5.1.0-ec.3`), collected on **2026-12-11,
17:08–17:10 UTC** through bastion `192.168.1.239`. The deployed operator was
`quay.io/gnufied/vcf-migration-operator:v0.3.1` (image digest
`sha256:c526488b374c188be5148f2e91f6c6df35104c76cdafcbee1f2f1802ab8aaed1`).
This snapshot does not establish that the local worker-fencing build was
deployed.

### What happened

- **16:58:14 UTC:** Preflight reported that
  `/vsphere9-lab1-dc/datastore/vsanDatastore` did not exist. The live target
  failure domain later used `/vsphere9-lab1-dc/datastore/nfsp`, which was
  verified in vCenter. The earlier datastore error had cleared by the time
  CSI started failing.
- **17:01:47–17:02:10 UTC:** `InfrastructurePrepared`, `StoragePlanned`, and
  `StoragePlanningAccepted` became true. Planning found zero volumes in
  zero namespaces. The later snapshot found no PVs, PVCs, or
  `StorageWorkloadMigration` objects.
- **17:03:56–17:03:57 UTC:** The migration recorded `status.startTime` and
  reported `DestinationInitialized=True` after preparing destination folders
  and tags. It then waited at `MultiSiteConfigured=False / WaitingForVSpherePods`.
  The vSphere `ClusterCSIDriver` was `Managed` and its controller rollout
  was progressing.
- **From 17:04:05 UTC:** Kubernetes reported `BackOff` for the controller's
  `csi-driver` container, followed by backoffs on controller sidecars and
  node registrars. Node-driver logs showed topology lookup errors as early
  as 17:04:24 UTC. At 17:06:46 UTC the controller logged discovery of the
  destination region and zone tag attachments, followed by
  `failed to fetch tags for category "openshift-zone"` and
  `failed to init controller`. A replacement controller pod reported the
  same startup failure at 17:10:18 UTC.
- **17:10:24–17:10:40 UTC:** The CSI operator Deployment was `1/1` ready,
  while the CSI controller Deployment was `0/2` and the node DaemonSet
  was `1/6`. The storage ClusterOperator was `Available=False`,
  `Progressing=True`, and `Degraded=False`, waiting for the CSI controller
  Deployment. `ClusterCSIDriver` also reported controller availability false.
  Both vSphere cloud-controller-manager pods were ready. The migration
  operator resumed after its pod restarted and requeued at the same CSI
  readiness wait. There was no `StorageCSIReady`, `WorkloadMigrated`,
  `SourceCleaned`, completion time, or target MachineSet in the snapshot.

### What the driver actually saw

- `Infrastructure/cluster` listed both vCenters. The source `default` failure
  domain declared `default/default` on `vsphere8-lab3-dc` /
  `vsphere8-lab3-cluster`. The destination `target-fd-1` declared
  `target-region/target-zone-1` on `vsphere9-lab1-dc` /
  `vsphere9-lab1-cluster`.
- The mounted CSI `cloud.conf` contained both vCenters and their datacenters,
  and `topology-categories = "openshift-zone,openshift-region"`. Controller
  startup logs confirmed those categories were in use. The live
  `ClusterCSIDriver.spec.driverConfig` had no explicit category override, so
  checking that field alone would have missed the effective configuration.
- All three control-plane and three worker Machines still pointed at the
  source vCenter. All six `CSINodeTopology` objects reported `Error` because
  the node VMs did not resolve `openshift-zone` and `openshift-region`. The
  sampled nodes had no topology labels and none advertised the vSphere CSI
  driver in `CSINode`. Some node pods nevertheless appeared `Running`, and
  `ClusterCSIDriver` briefly reported the node service available. Neither
  signal proves that CSI registered or discovered topology.
- Read-only destination inventory confirmed that the `openshift-region`
  and `openshift-zone` categories both had `SINGLE` cardinality,
  `target-region` was attached to `vsphere9-lab1-dc`, and `target-zone-1`
  was attached to `vsphere9-lab1-cluster`. The available source vCenter
  profile was rejected at login. The inspection could not independently
  check the source attachments or what the CSI identity could see there.
  That login failure does not establish a failure of CSI's own credentials.

The failure occurred during CSI topology discovery, before target-worker
scheduling or precopy. The best-supported explanation is that the
two-vCenter configuration required topology categories that were unusable
on the still-active source. The controller error did not name a vCenter;
the separate source node topology errors support that explanation without
identifying the exact source-side defect. Concurrent source node updates
and brief unreachability complicated the rollout, but the tag-fetch error
recurred on a replacement CSI controller pod. The separate CSI log message
`vSphere CSI Migration is not supported on the multi vCenter setup` was
informational; it was not the startup error and does not establish that
this operator's migration is unsupported.

### Changes to carry into Phase 02

1. **Check topology on both sites before applying the two-vCenter CSI
   configuration.** Determine the categories CSI will actually use after
   the change, including defaults. With the identity used by CSI on each
   vCenter, verify category and tag visibility and confirm that the source
   and mapped destination inventory resolve to the expected region and
   zone. Check the attached tag values, including
   [reused destination tags](docs/user/spec-examples.md), rather than only
   checking that a tag exists in the category. Run the check even when
   planning finds no PVCs: CSI initializes topology before serving volume
   requests. For this run, the unresolved check is source category
   visibility and attachment to the source datacenter and compute cluster.
2. **Report CSI startup failures during the rollout wait.** The wait in
   `MultiSiteConfigured` can prevent the later `StorageCSIReady` check from
   running. Report the affected CSI component, readiness counts, and the
   topology or startup failure where available; distinguish a progressing
   rollout from repeated initialization failure. Keep the wait
   non-destructive. `DestinationInitialized=True` and a rendered file with
   both vCenters establish progress, but neither establishes usable topology
   on the source.
3. **Test the transition with a healthy destination and unusable source
   topology.** Include a source without working CSI topology and verify
   that preflight stops before a configuration change disrupts the driver.
   For a successful transition, confirm CSI controller availability and
   source-node registration and topology before creating target workers.
   Verify networking, CSI registration, and advertised topology on the first
   fenced target node and on a replacement while the taint is still present.
   Record the deployed image digest and verify it is the intended lab build.
4. **Keep the storage checks separate from the empty-volume lab.** The
   earlier snapshot did not reach target worker creation or verify fencing. A
   successful empty-volume run can verify fenced worker preparation and
   rollout, but needs a separate run with supported volumes and a suitable
   target StorageClass to demonstrate source PVC attach and remount after
   the topology transition, target provisioning, and precopy through
   `AwaitingQuiesce`.
