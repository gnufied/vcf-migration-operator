package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	configfake "github.com/openshift/client-go/config/clientset/versioned/fake"
	machinefake "github.com/openshift/client-go/machine/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// planningFixture applies test-specific overrides before wiring the storage controller.
func planningFixture(t interface {
	Helper()
	Fatal(...any)
}, configure ...func(*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration)) (*VmwareCloudFoundationMigrationReconciler, *migrationv1alpha1.VmwareCloudFoundationMigration) {
	t.Helper()
	m := &migrationv1alpha1.VmwareCloudFoundationMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:       migrationv1alpha1.SingletonName,
			Namespace:  migrationv1alpha1.SingletonNamespace,
			Finalizers: []string{migrationv1alpha1.FinalizerName},
			UID:        "12345678-migration",
			Generation: 1,
		},
		Spec: migrationv1alpha1.VmwareCloudFoundationMigrationSpec{
			State: migrationv1alpha1.MigrationStatePlanning,
			TargetVCenterCredentialsSecret: migrationv1alpha1.SecretReference{
				Name: "target-creds",
			},
			MigrateStorage: true,
			Storage:        &migrationv1alpha1.StorageMigrationSpec{},
			FailureDomains: []configv1.VSpherePlatformFailureDomainSpec{
				{
					Name:   "target",
					Region: "new-region",
					Zone:   "new-zone",
					Server: "target.example.com",
					Topology: configv1.VSpherePlatformTopology{
						Datacenter:     "dc",
						ComputeCluster: "/dc/host/cluster",
						Datastore:      "/dc/datastore/ds",
						Networks: []string{
							"network",
						},
						ResourcePool: "/dc/host/cluster/Resources",
						Template:     "/dc/vm/template",
					},
				},
			},
		},
	}
	scheme := runtime.NewScheme()
	if err := migrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &VmwareCloudFoundationMigrationReconciler{Scheme: scheme, Recorder: events.NewFakeRecorder(100)}
	util.SetCondition(m, migrationv1alpha1.ConditionInfrastructurePrepared, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "validated")
	r.Client = clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(m).WithStatusSubresource(m, &migrationv1alpha1.StorageWorkloadMigration{}).WithInterceptorFuncs(assignUIDOnCreate()).Build()
	r.KubeClient = fakekube.NewClientset(
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pv",
				UID:  "pv-uid",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       vsphereCSIDriverName,
						VolumeHandle: "disk",
					},
				},
				ClaimRef: &corev1.ObjectReference{
					Namespace: "app",
					Name:      "data",
					UID:       "pvc-uid",
				},
				Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
			Status: corev1.PersistentVolumeStatus{
				Phase: corev1.VolumeBound,
			},
		},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "app", UID: "pvc-uid"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv", StorageClassName: ptr.To("thin-csi")}},
		&storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: "thin-csi",
				UID:  "thin-csi-uid",
			},
			Provisioner:       vsphereCSIDriverName,
			ReclaimPolicy:     ptr.To(corev1.PersistentVolumeReclaimRetain),
			VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
			Parameters: map[string]string{
				"storagepolicyname": "openshift-storage-policy-infra",
			},
		},
	)
	r.ConfigClient = configfake.NewClientset(&configv1.Infrastructure{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}, Spec: configv1.InfrastructureSpec{PlatformSpec: configv1.PlatformSpec{VSphere: &configv1.VSpherePlatformSpec{FailureDomains: []configv1.VSpherePlatformFailureDomainSpec{{Name: "source", Region: "old-region", Zone: "old-zone"}}}}}, Status: configv1.InfrastructureStatus{InfrastructureName: "infra"}})
	r.DynamicClient = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "operator.openshift.io/v1", "kind": "ClusterCSIDriver", "metadata": map[string]interface{}{"name": vsphereCSIDriverName}, "spec": map[string]interface{}{"managementState": "Managed"}}})
	for _, apply := range configure {
		apply(r, m)
	}
	r.StorageController = newFixtureStorageController(r, &fakeTargetReader{freeSpace: 1 << 50})
	return r, m
}

// newFixtureStorageController wires a storage controller to r's clients with
// target vCenter reads served by reader.
func newFixtureStorageController(r *VmwareCloudFoundationMigrationReconciler, reader storage.TargetReader) *storage.StorageController {
	s := storage.NewStorageController(r.Client, r.APIReader, r.KubeClient, r.ConfigClient, r.DynamicClient, r.Recorder)
	s.TargetReader = reader
	return s
}

// assignUIDOnCreate assigns UIDs on create, as the API server does.
func assignUIDOnCreate() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(uuid.NewUUID())
			}
			return c.Create(ctx, obj, opts...)
		},
	}
}

// fakeTargetReader serves target datastores and policies without a vCenter.
type fakeTargetReader struct {
	freeSpace int64
	err       error
}

func (f *fakeTargetReader) GetDatastore(_ context.Context, fd *configv1.VSpherePlatformFailureDomainSpec) (vsphere.DatastoreInfo, error) {
	return vsphere.DatastoreInfo{VCenter: fd.Server, ID: fd.Topology.Datastore, FreeSpace: f.freeSpace}, f.err
}

func (f *fakeTargetReader) IsPolicyCompatible(context.Context, *configv1.VSpherePlatformFailureDomainSpec, string) (bool, error) {
	return true, f.err
}

func reconcilePlan(t *testing.T, r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) *migrationv1alpha1.VmwareCloudFoundationMigration {
	t.Helper()
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &migrationv1alpha1.VmwareCloudFoundationMigration{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(m), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func requirePlanCondition(t *testing.T, m *migrationv1alpha1.VmwareCloudFoundationMigration, kind, reason string, status metav1.ConditionStatus) {
	t.Helper()
	c := apimeta.FindStatusCondition(m.Status.Conditions, kind)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Fatalf("condition %s: %+v; want %s %s", kind, c, status, reason)
	}
}

func TestPlanningBoundaryAndRefresh(t *testing.T) {
	r, m := planningFixture(t)
	got := reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonWaitingOnRunningAfterPlanning, metav1.ConditionFalse)
	if got.Status.StartTime != nil || apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionDestinationInitialized) != nil {
		t.Fatal("Planning crossed disruptive boundary")
	}
	var list migrationv1alpha1.StorageWorkloadMigrationList
	if err := r.List(context.Background(), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("SWM inventory: %+v %v", list, err)
	}
	if list.Items[0].Name != "vcf-storage-12345678" || len(list.Items[0].OwnerReferences) != 0 || list.Items[0].Status.Volumes[0].TargetFailureDomain != "target" {
		t.Fatalf("SWM: %+v", list.Items[0])
	}
	unchanged := reconcilePlan(t, r, m)
	if unchanged.ResourceVersion != got.ResourceVersion {
		t.Fatal("unchanged plan caused a status update")
	}
	// PVC metadata changes do not increment the migration generation.
	pvc, err := r.KubeClient.CoreV1().PersistentVolumeClaims("app").Get(context.Background(), "data", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pvc.Annotations = map[string]string{storageplan.TargetFailureDomainAnnotation: "missing"}
	if _, err := r.KubeClient.CoreV1().PersistentVolumeClaims("app").Update(context.Background(), pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	got = reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	pvc.Annotations[storageplan.TargetFailureDomainAnnotation] = "target"
	if _, err := r.KubeClient.CoreV1().PersistentVolumeClaims("app").Update(context.Background(), pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	got = reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonWaitingOnRunningAfterPlanning, metav1.ConditionFalse)
}

func TestPlanningStopsWhenPermissionChanges(t *testing.T) {
	for _, change := range []string{"deletion", "paused", "generation"} {
		t.Run(change, func(t *testing.T) {
			var live client.Client
			r, m := planningFixture(t, func(r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) {
				live = retentionTestClient(t, m.DeepCopy())
				r.APIReader = live
			})
			r.KubeClient.(*fakekube.Clientset).PrependReactor("list", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
				latest := m.DeepCopy()
				if err := live.Get(context.Background(), client.ObjectKeyFromObject(m), latest); err != nil {
					return true, nil, err
				}
				if change == "deletion" {
					return false, nil, live.Delete(context.Background(), latest)
				}
				if change == "paused" {
					latest.Spec.State = migrationv1alpha1.MigrationStatePaused
				} else {
					latest.Generation++
				}
				return false, nil, live.Update(context.Background(), latest)
			})
			got := reconcilePlan(t, r, m)
			var plans migrationv1alpha1.StorageWorkloadMigrationList
			if err := r.List(context.Background(), &plans); err != nil {
				t.Fatal(err)
			}
			if len(plans.Items) != 0 || got.Status.StartTime != nil || apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned) != nil {
				t.Fatalf("planning continued after permission changed: plans=%d status=%+v", len(plans.Items), got.Status)
			}
		})
	}
}

func TestPlanningStopsAfterInventoryCreation(t *testing.T) {
	r, m := planningFixture(t, func(r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) {
		live := retentionTestClient(t, m.DeepCopy())
		r.APIReader = live
		r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				return live.Delete(ctx, m.DeepCopy())
			},
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return fmt.Errorf("writing status after deletion")
			},
		})
	})
	reconcilePlan(t, r, m)
	var plans migrationv1alpha1.StorageWorkloadMigrationList
	if err := r.List(context.Background(), &plans); err != nil {
		t.Fatal(err)
	}
	if len(plans.Items) != 1 || len(plans.Items[0].Status.Volumes) != 0 {
		t.Fatalf("unexpected inventory after deletion: %+v", plans.Items)
	}
}

// TestRunningBlockedPlan verifies that Running updates the SWM and retries
// blockers without returning to Planning.
func TestRunningBlockedPlan(t *testing.T) {
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	pv, err := r.KubeClient.CoreV1().PersistentVolumes().Get(context.Background(), "pv", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pv.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
	if _, err := r.KubeClient.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	got := reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	if got.Status.StartTime != nil {
		t.Fatal("blocked Running migration started")
	}
	recorder := r.Recorder.(*events.FakeRecorder)
	for len(recorder.Events) > 0 {
		<-recorder.Events
	}
	again := reconcilePlan(t, r, m)
	requirePlanCondition(t, again, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	if again.ResourceVersion != got.ResourceVersion {
		t.Fatal("unchanged blocker caused a status update")
	}
	if drainRecorder(recorder, "Migration is running") {
		t.Fatal("unchanged blocked plan announced that the migration is running")
	}
	pv.Spec.VolumeMode = nil
	if _, err := r.KubeClient.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	unblocked := reconcilePlan(t, r, m)
	requirePlanCondition(t, unblocked, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	requirePlanCondition(t, unblocked, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
	if unblocked.Status.StartTime == nil || !unblocked.Status.StorageMigrationSelected {
		t.Fatal("unblocked Running migration did not record the storage workflow")
	}
}

func TestPlanningAfterStart(t *testing.T) {
	for _, state := range []migrationv1alpha1.MigrationState{migrationv1alpha1.MigrationStatePlanning, migrationv1alpha1.MigrationStatePending} {
		t.Run(string(state), func(t *testing.T) {
			r, m := planningFixture(t)
			m.Spec.State = state
			if err := r.Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			now := metav1.Now()
			m.Status.StartTime = &now
			if err := r.Status().Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			got := reconcilePlan(t, r, m)
			requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanningAfterStart, metav1.ConditionFalse)
			if apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned) != nil {
				t.Fatal("planning ran after migration start")
			}
		})
	}
}

func TestPlanningGenerationFreshness(t *testing.T) {
	r, m := planningFixture(t)
	got := reconcilePlan(t, r, m)
	got.Spec.State = migrationv1alpha1.MigrationStateRunning
	got.Generation++
	if err := r.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	// The changed generation must rerun preflight, which fails without target credentials.
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
	if err == nil || !strings.Contains(err.Error(), "target credentials secret") {
		t.Fatalf("Reconcile did not rerun preflight: %v", err)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(m), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.StartTime != nil {
		t.Fatal("failed preflight started migration")
	}
	c := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionInfrastructurePrepared)
	if c == nil || c.Status != metav1.ConditionFalse || c.ObservedGeneration != got.Generation {
		t.Fatalf("preflight downgrade: %+v", c)
	}
}

func TestRunningRejectsPlanWithStorageDisabled(t *testing.T) {
	r, m := planningFixture(t)
	ctx := context.Background()
	util.SetCondition(m, migrationv1alpha1.ConditionStoragePlanned, metav1.ConditionTrue, migrationv1alpha1.ReasonNotConfigured, "Storage migration is not enabled")
	if err := r.Status().Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	got := reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanningRequired, metav1.ConditionFalse)
	if got.Status.StartTime != nil {
		t.Fatal("Running accepted a storage-disabled plan")
	}
}

func TestRunningStorageExecutionUnsupported(t *testing.T) {
	for _, tt := range []struct {
		name          string
		withoutVolume bool
	}{
		{name: "Planning to Running with volumes"},
		{name: "Planning to Running without volumes", withoutVolume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, m := planningFixture(t)
			ctx := context.Background()
			if tt.withoutVolume {
				if err := r.KubeClient.CoreV1().PersistentVolumes().Delete(ctx, "pv", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			m = reconcilePlan(t, r, m)
			requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonWaitingOnRunningAfterPlanning, metav1.ConditionFalse)
			requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
			m.Spec.State = migrationv1alpha1.MigrationStateRunning
			if err := r.Update(ctx, m); err != nil {
				t.Fatal(err)
			}
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if result.RequeueAfter != storage.PlanningResync {
				t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, storage.PlanningResync)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
				t.Fatal(err)
			}
			requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
			requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
			if m.Status.StartTime == nil || !m.Status.StorageMigrationSelected {
				t.Fatal("storage workflow choice and StartTime were not persisted")
			}
			if tt.withoutVolume && len(listStoragePlans(t, r)) != 0 {
				t.Fatal("empty inventory created namespace storage plans")
			}
			for _, condition := range conditionOrder {
				if isPlanningCondition(condition) || condition == migrationv1alpha1.ConditionReady {
					continue
				}
				if apimeta.FindStatusCondition(m.Status.Conditions, condition) != nil {
					t.Fatalf("unsupported storage execution entered %s", condition)
				}
			}
			recorder := r.Recorder.(*events.FakeRecorder)
			if !drainRecorder(recorder, migrationv1alpha1.ReasonStorageExecutionUnsupported) {
				t.Fatal("missing StorageExecutionUnsupported event")
			}
			unchanged := reconcilePlan(t, r, m)
			if unchanged.ResourceVersion != m.ResourceVersion {
				t.Fatal("unchanged execution guard caused a status update")
			}
			if drainRecorder(recorder, migrationv1alpha1.ReasonStorageExecutionUnsupported) {
				t.Fatal("unchanged execution guard repeated its warning event")
			}
		})
	}
}

func TestRecordedStorageWorkflowNeverEntersCompute(t *testing.T) {
	for _, tt := range []struct {
		name               string
		clearOptIn         bool
		selectVMotion      bool
		workloadMigrated   bool
		cpmsUpdated        bool
		allAwaitingQuiesce bool
	}{
		{name: "restart immediately after recording start"},
		{name: "storage opt-in cleared", clearOptIn: true},
		{name: "vMotion selected", selectVMotion: true},
		{name: "storage opt-in cleared and vMotion selected", clearOptIn: true, selectVMotion: true},
		{name: "WorkloadMigrated already true", workloadMigrated: true},
		{name: "CPMS already points to destination", cpmsUpdated: true},
		{name: "all namespaces awaiting quiesce", allAwaitingQuiesce: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			r, m := planningFixture(t)
			if tt.clearOptIn {
				// Clearing the opt-in is allowed when there is no spec.storage
				// that would also have to be removed after start.
				m.Spec.Storage = nil
				if err := r.Update(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			if tt.allAwaitingQuiesce {
				addPlannedVolume(t, r, "another-app")
			}
			m = reconcilePlan(t, r, m)
			m.Spec.State = migrationv1alpha1.MigrationStateRunning
			if err := r.Update(ctx, m); err != nil {
				t.Fatal(err)
			}
			started := reconcilePlan(t, r, m)
			if started.Status.StartTime == nil || !started.Status.StorageMigrationSelected {
				t.Fatal("storage workflow choice and StartTime were not persisted")
			}
			if tt.clearOptIn || tt.selectVMotion {
				if tt.clearOptIn {
					started.Spec.MigrateStorage = false
				}
				if tt.selectVMotion {
					started.Spec.NodeMigration = newVMotionPlanMigration().Spec.NodeMigration
				}
				started.Generation++
				if err := r.Update(ctx, started); err != nil {
					t.Fatal(err)
				}
			}
			if tt.workloadMigrated || tt.cpmsUpdated {
				for _, condition := range []string{migrationv1alpha1.ConditionDestinationInitialized, migrationv1alpha1.ConditionMultiSiteConfigured} {
					util.SetCondition(started, condition, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "done")
				}
				if tt.workloadMigrated {
					util.SetCondition(started, migrationv1alpha1.ConditionWorkloadMigrated, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "done")
				}
				if err := r.Status().Update(ctx, started); err != nil {
					t.Fatal(err)
				}
			}
			if tt.allAwaitingQuiesce {
				for _, swm := range listStoragePlans(t, r) {
					swm.Status.Phase = migrationv1alpha1.StorageWorkloadMigrationPhaseAwaitingQuiesce
					if err := r.Status().Update(ctx, &swm); err != nil {
						t.Fatal(err)
					}
				}
			}
			machineClient := machinefake.NewClientset()
			if tt.cpmsUpdated {
				machineClient = machinefake.NewClientset(newCPMSUpdatedForRollout([]string{"target"}, true))
			}
			restarted := &VmwareCloudFoundationMigrationReconciler{
				Client: r.Client, Scheme: r.Scheme, KubeClient: r.KubeClient, ConfigClient: r.ConfigClient,
				DynamicClient: r.DynamicClient, MachineClient: machineClient, Recorder: events.NewFakeRecorder(100),
			}
			restarted.StorageController = newFixtureStorageController(restarted, &fakeTargetReader{freeSpace: 1 << 50})
			got := reconcilePlan(t, restarted, started)
			requireStorageWorkflowStillBlocked(t, started, got, machineClient.Actions())
			if tt.selectVMotion {
				ready := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionReady)
				if !strings.Contains(ready.Message, "Cannot switch to cross-vCenter vMotion") {
					t.Fatalf("missing vMotion rejection in Ready message: %s", ready.Message)
				}
			}
			plans := listStoragePlans(t, restarted)
			if tt.allAwaitingQuiesce {
				if len(plans) != 2 {
					t.Fatalf("found %d storage plans after restart, want 2", len(plans))
				}
				for _, swm := range plans {
					if swm.Status.Phase != migrationv1alpha1.StorageWorkloadMigrationPhaseAwaitingQuiesce {
						t.Fatalf("namespace %s regressed to %s", swm.Namespace, swm.Status.Phase)
					}
				}
			} else if len(plans) != 1 {
				t.Fatalf("found %d storage plans after restart, want 1", len(plans))
			}
		})
	}
}

func requireStorageWorkflowStillBlocked(t *testing.T, started, got *migrationv1alpha1.VmwareCloudFoundationMigration, machineActions []k8stesting.Action) {
	t.Helper()
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
	if !got.Status.StorageMigrationSelected || !got.Status.StartTime.Equal(started.Status.StartTime) {
		t.Fatal("restart changed the recorded storage workflow or StartTime")
	}
	if got.Status.NodeMigration != nil || got.Status.CompletionTime != nil || len(machineActions) != 0 {
		t.Fatalf("storage migration entered compute continuation: status=%+v machine actions=%v", got.Status, machineActions)
	}
	for _, condition := range []string{migrationv1alpha1.ConditionDestinationInitialized, migrationv1alpha1.ConditionMultiSiteConfigured, migrationv1alpha1.ConditionWorkloadMigrated, migrationv1alpha1.ConditionSourceCleaned} {
		want := apimeta.FindStatusCondition(started.Status.Conditions, condition)
		if current := apimeta.FindStatusCondition(got.Status.Conditions, condition); !reflect.DeepEqual(current, want) {
			t.Fatalf("compute condition %s changed: got %+v, want %+v", condition, current, want)
		}
	}
}

func TestVMotionWithStorageMigrationIsUnsupported(t *testing.T) {
	for _, state := range []migrationv1alpha1.MigrationState{migrationv1alpha1.MigrationStatePlanning, migrationv1alpha1.MigrationStateRunning} {
		t.Run(string(state), func(t *testing.T) {
			r, m := planningFixture(t)
			m.Spec.State = state
			m.Spec.NodeMigration = newVMotionPlanMigration().Spec.NodeMigration
			if err := r.Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			got := reconcilePlan(t, r, m)
			requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
			ready := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionReady)
			if !strings.Contains(ready.Message, "cross-vCenter vMotion") {
				t.Fatalf("missing vMotion incompatibility in Ready message: %s", ready.Message)
			}
			if got.Status.StartTime != nil || got.Status.StorageMigrationSelected || got.Status.NodeMigration != nil || len(listStoragePlans(t, r)) != 0 {
				t.Fatal("incompatible storage and vMotion selection entered a migration workflow")
			}
		})
	}
}

func TestRunningPersistsStartBeforeDisruption(t *testing.T) {
	r, m := planningFixture(t)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	m.Spec.MigrateStorage = false
	m.Spec.Storage = nil
	if err := r.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	// Destination initialization fails on the incomplete compute fixture, after planning passes.
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
	if err == nil {
		t.Fatal("expected destination initialization to fail")
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(m), m); err != nil {
		t.Fatal(err)
	}
	if m.Status.StartTime == nil {
		t.Fatal("disruptive handler ran without persisting StartTime")
	}
	if m.Status.StorageMigrationSelected {
		t.Fatal("compute-only migration recorded the storage workflow")
	}
	requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonNotConfigured, metav1.ConditionTrue)
}

func TestStatusRejectsStalePlanDowngrade(t *testing.T) {
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	base := *m.Status.DeepCopy()
	stale := m.DeepCopy()
	// A concurrent writer changes the committed plan after this reconcile read it.
	util.SetCondition(m, migrationv1alpha1.ConditionStoragePlanned, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "newer inventory")
	if err := r.Status().Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	util.SetCondition(stale, migrationv1alpha1.ConditionStoragePlanned, metav1.ConditionFalse, migrationv1alpha1.ReasonPlanBlocked, "stale blocker")
	if err := r.updateStatus(context.Background(), stale, base); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(m), m); err != nil {
		t.Fatal(err)
	}
	requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
}

func TestStatusRejectsStartingWithChangedSpec(t *testing.T) {
	ctx := context.Background()
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	changed := false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, live client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if candidate, ok := obj.(*migrationv1alpha1.VmwareCloudFoundationMigration); ok && candidate.Status.StartTime != nil && !changed {
				if !candidate.Status.StorageMigrationSelected {
					t.Fatal("start status write did not include the storage workflow")
				}
				latest := &migrationv1alpha1.VmwareCloudFoundationMigration{}
				if err := live.Get(ctx, client.ObjectKeyFromObject(m), latest); err != nil {
					return err
				}
				latest.Spec.TargetVCenterCredentialsSecret.Name = "changed-credentials"
				latest.Generation++
				if err := live.Update(ctx, latest); err != nil {
					return err
				}
				changed = true
			}
			return live.SubResource(name).Update(ctx, obj, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err == nil || !strings.Contains(err.Error(), "spec or execution permission changed") {
		t.Fatalf("Reconcile after concurrent spec edit: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
		t.Fatal(err)
	}
	if !changed || m.Spec.TargetVCenterCredentialsSecret.Name != "changed-credentials" ||
		m.Status.StartTime != nil || m.Status.StorageMigrationSelected {
		t.Fatalf("concurrent spec edit did not reject the entire start update: spec=%+v status=%+v", m.Spec, m.Status)
	}
}

type fakeStorageController struct {
	ensureCalls  int
	cleanupCalls int
	blockCalls   int
	refreshCalls int
	ensureFunc   func(context.Context, *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error)
	blockResult  bool
	refresh      bool
}

type fakeStorageMigration struct {
	*fakeStorageController
	migration *migrationv1alpha1.VmwareCloudFoundationMigration
}

func (f *fakeStorageController) ForMigration(migration *migrationv1alpha1.VmwareCloudFoundationMigration) storage.MigrationController {
	return &fakeStorageMigration{fakeStorageController: f, migration: migration}
}

func (f *fakeStorageMigration) EnsureStoragePlanned(ctx context.Context) (ctrl.Result, error) {
	f.ensureCalls++
	if f.ensureFunc != nil {
		return f.ensureFunc(ctx, f.migration)
	}
	return ctrl.Result{}, nil
}

func (f *fakeStorageMigration) DeleteStaleStoragePlans(context.Context, *storageplan.Plan) error {
	f.cleanupCalls++
	return nil
}

func (f *fakeStorageMigration) BlockUnsupportedStorageMigration() bool {
	f.blockCalls++
	return f.blockResult
}

func (f *fakeStorageMigration) ShouldRefreshPlan() bool {
	f.refreshCalls++
	return f.refresh
}

func (f *fakeStorageController) CheckStorageManagement(context.Context, bool) (string, error) {
	return "", nil
}

func (f *fakeStorageController) SetupWatches(bldr *builder.Builder) *builder.Builder {
	return bldr
}

func TestReconcilerDelegatesToStorageController(t *testing.T) {
	r, m := planningFixture(t)
	fake := &fakeStorageController{
		refresh: true,
		ensureFunc: func(_ context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
			util.SetCondition(migration, migrationv1alpha1.ConditionStoragePlanned, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "stubbed plan")
			return ctrl.Result{}, nil
		},
	}
	r.StorageController = fake

	got := reconcilePlan(t, r, m)
	if fake.ensureCalls != 1 {
		t.Fatalf("EnsureStoragePlanned calls = %d, want 1", fake.ensureCalls)
	}
	if fake.refreshCalls != 1 {
		t.Fatalf("ShouldRefreshPlan calls = %d, want 1", fake.refreshCalls)
	}
	requirePlanCondition(t, got, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)

	// Verify deletion delegates DeleteStaleStoragePlans to the injected StorageController.
	ctx := context.Background()
	got.Annotations = map[string]string{migrationv1alpha1.AnnotationAllowDeletion: "true"}
	if err := r.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(got)}); err != nil {
		t.Fatalf("Reconcile deletion: %v", err)
	}
	if fake.cleanupCalls != 1 {
		t.Fatalf("DeleteStaleStoragePlans calls = %d, want 1", fake.cleanupCalls)
	}
}
