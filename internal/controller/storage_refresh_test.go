package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
)

func TestRunningRefreshesNamespaceStoragePlans(t *testing.T) {
	ctx := context.Background()
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	original := listStoragePlans(t, r)[0]
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}

	addPlannedVolume(t, r, "app")
	addPlannedVolume(t, r, "new")
	pv, err := r.KubeClient.CoreV1().PersistentVolumes().Get(ctx, "new-pv", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pv.Spec.VolumeMode = ptr.To(corev1.PersistentVolumeBlock)
	if _, err := r.KubeClient.CoreV1().PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	got := reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	plans := make(map[string]migrationv1alpha1.StorageWorkloadMigration)
	for _, swm := range listStoragePlans(t, r) {
		plans[swm.Namespace] = swm
	}
	app := plans["app"]
	if len(plans) != 2 || app.UID != original.UID || len(app.Status.Volumes) != 2 {
		t.Fatalf("expected an updated app SWM and a new SWM: %+v", plans)
	}
	if !apimeta.IsStatusConditionTrue(app.Status.Conditions, migrationv1alpha1.StorageWorkloadMigrationConditionPlanned) {
		t.Fatalf("healthy namespace blocked: %+v", app.Status.Conditions)
	}
	blocked := plans["new"]
	if !apimeta.IsStatusConditionFalse(blocked.Status.Conditions, migrationv1alpha1.StorageWorkloadMigrationConditionPlanned) {
		t.Fatalf("new namespace not blocked: %+v", blocked.Status)
	}
	volumes := blocked.Status.Volumes
	if len(volumes) != 1 || len(volumes[0].Blockers) != 1 || volumes[0].Blockers[0].Reason != "RawBlockUnsupported" {
		t.Fatalf("new namespace volume blockers = %+v, want RawBlockUnsupported", volumes)
	}
}

func TestRunningRecoversFromTemporaryFailures(t *testing.T) {
	ctx := context.Background()
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	reader := r.StorageController.(*storage.StorageController).TargetReader.(*fakeTargetReader)

	reader.freeSpace = 1
	got := reconcilePlan(t, r, m)
	requirePlanCondition(t, got, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	condition := apimeta.FindStatusCondition(got.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
	if !strings.Contains(condition.Message, "InsufficientDatastoreCapacity") {
		t.Fatalf("low free space not reported: %s", condition.Message)
	}

	reader.freeSpace, reader.err = 1<<50, fmt.Errorf("vCenter unreachable")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err == nil {
		t.Fatal("inconclusive storage refresh succeeded")
	}

	reader.err = nil
	recovered := reconcilePlan(t, r, m)
	requirePlanCondition(t, recovered, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	requirePlanCondition(t, recovered, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
	if recovered.Status.StartTime == nil || !recovered.Status.StorageMigrationSelected {
		t.Fatal("recovered migration did not record the storage workflow")
	}

	addPlannedVolume(t, r, "late")
	reader.freeSpace = 1
	refreshed := reconcilePlan(t, r, recovered)
	requirePlanCondition(t, refreshed, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	requirePlanCondition(t, refreshed, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
	if !refreshed.Status.StorageMigrationSelected || !refreshed.Status.StartTime.Equal(recovered.Status.StartTime) || len(listStoragePlans(t, r)) != 2 {
		t.Fatal("live storage refresh did not preserve the start or discover the new namespace")
	}
}
