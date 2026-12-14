//go:build lab_worker_fencing

package controller

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	machinefake "github.com/openshift/client-go/machine/clientset/versioned/fake"
	machineconfigfake "github.com/openshift/client-go/machineconfiguration/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

func TestLabStorageExecutionCompletesWithFencedWorkers(t *testing.T) {
	ctx := context.Background()
	source := newSourceMachineSetForMapping("source-worker", "dc-source", "", 1, 4)
	provider := mappingTestProviderSpec(t, source)
	provider.UserDataSecret = &corev1.LocalObjectReference{Name: "worker-user-data"}
	raw, err := json.Marshal(provider)
	if err != nil {
		t.Fatal(err)
	}
	source.Spec.Template.Spec.ProviderSpec.Value.Raw = raw
	bootstrap := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: source.Namespace, Name: "worker-user-data"},
		Data:       map[string][]byte{"userData": []byte(`{"ignition":{"version":"3.4.0"}}`)},
	}
	r, m := planningFixture(t, func(r *VmwareCloudFoundationMigrationReconciler, _ *migrationv1alpha1.VmwareCloudFoundationMigration) {
		kube := fakekube.NewClientset(bootstrap, &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "thin-csi"}, Provisioner: storageplan.Driver,
		})
		kube.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.34.1"}
		r.KubeClient = kube
		r.MachineClient = machinefake.NewClientset(source, newCPMSUpdatedForRollout([]string{"source"}, true))
		r.MachineConfigClient = machineconfigfake.NewClientset(newConvergedReadyTestPool("worker"))
	})
	m = reconcilePlan(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	setStorageCSIConfiguration(t, r, m)
	for _, condition := range []string{migrationv1alpha1.ConditionDestinationInitialized, migrationv1alpha1.ConditionMultiSiteConfigured} {
		util.SetCondition(m, condition, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "done")
	}
	if err := r.Status().Update(ctx, m); err != nil {
		t.Fatal(err)
	}

	// A pending claim never enters the volume plan but still blocks the lab.
	claims := r.KubeClient.CoreV1().PersistentVolumeClaims("app")
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pending"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("thin-csi")},
	}
	if _, err := claims.Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
	if len(r.MachineClient.(*machinefake.Clientset).Actions()) != 0 {
		t.Fatal("lab worker preparation ran while a pending vSphere claim existed")
	}
	if err := claims.Delete(ctx, pvc.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionWorkloadMigrated, migrationv1alpha1.ReasonProgressing, metav1.ConditionFalse)
	if len(m.Status.WorkerMachineSetNames) != 1 {
		t.Fatalf("recorded MachineSets = %v, want one target", m.Status.WorkerMachineSetNames)
	}
	target := getMappingMachineSet(t, ctx, r, m.Status.WorkerMachineSetNames[0])
	taint := corev1.Taint{Key: "migration.openshift.io/storage-target", Value: string(m.UID), Effect: corev1.TaintEffectNoSchedule}
	if !slices.Contains(target.Spec.Template.Spec.Taints, taint) {
		t.Fatalf("target MachineSet taints = %v, want %v", target.Spec.Template.Spec.Taints, taint)
	}
	targetProvider, err := openshift.ExtractVSphereProviderSpec(target)
	if err != nil || targetProvider.UserDataSecret == nil || targetProvider.UserDataSecret.Name == bootstrap.Name {
		t.Fatalf("target MachineSet did not get separate bootstrap data: %v, err = %v", targetProvider, err)
	}
	if got := getMappingMachineSet(t, ctx, r, source.Name); ptr.Deref(got.Spec.Replicas, 0) != 1 {
		t.Fatalf("lab changed the source MachineSet replica count to %v", got.Spec.Replicas)
	}
	target.UID = "target-machineset"
	sets := r.MachineClient.MachineV1beta1().MachineSets(source.Namespace)
	if _, err := sets.Update(ctx, target, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "target-worker", UID: "target-worker"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{taint}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	if _, err := r.KubeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	worker := &machinev1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "target-worker", Labels: target.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(target, machinev1beta1.GroupVersion.WithKind("MachineSet"))},
		},
		Spec: *target.Spec.Template.Spec.DeepCopy(),
		Status: machinev1beta1.MachineStatus{
			Phase: ptr.To(machinev1beta1.PhaseRunning), NodeRef: &corev1.ObjectReference{Name: node.Name, UID: node.UID},
		},
	}
	machines := r.MachineClient.MachineV1beta1().Machines(source.Namespace)
	if _, err := machines.Create(ctx, worker, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	mgr := openshift.NewMachineManager(r.KubeClient, r.MachineClient, r.DynamicClient)
	cpmsUpdated, err := mgr.IsCPMSUpdatedForFailureDomains(ctx, []string{m.Spec.FailureDomains[0].Name})
	if err != nil || !cpmsUpdated {
		t.Fatalf("CPMS did not switch to the target failure domain: %v", err)
	}
	// The control plane replaces its Machines on the target vCenter without
	// using the worker fence. Their arrival must not block source-worker drain.
	master := &machinev1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "target-master", Labels: map[string]string{"machine.openshift.io/cluster-api-machine-role": "master"}},
		Spec:       machinev1beta1.MachineSpec{ProviderSpec: worker.Spec.ProviderSpec},
	}
	if _, err := machines.Create(ctx, master, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	if got := getMappingMachineSet(t, ctx, r, source.Name); ptr.Deref(got.Spec.Replicas, -1) != 0 {
		t.Fatalf("source worker replicas = %v, want zero", got.Spec.Replicas)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionWorkloadMigrated, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	if _, err := sets.Get(ctx, source.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("source MachineSet after drain: %v", err)
	}

	const sourceServer = "source.example.com"
	targetServer := m.Spec.FailureDomains[0].Server
	creds := newTargetCredentialsSecret(openshift.VSphereCredsSecretNamespace, openshift.VSphereCredsSecretName, sourceServer, "source-user", "source-password")
	creds.Data[targetServer+".username"] = []byte("target-user")
	creds.Data[targetServer+".password"] = []byte("target-password")
	if _, err := r.KubeClient.CoreV1().Secrets(creds.Namespace).Create(ctx, creds, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: openshift.CloudProviderConfigMapNamespace, Name: openshift.CloudProviderConfigMapName},
		Data:       map[string]string{"config": "global: {}\nvcenter:\n  source.example.com:\n    server: source.example.com\n    datacenters:\n    - dc-source\n"},
	}
	if _, err := r.KubeClient.CoreV1().ConfigMaps(cm.Namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionSourceCleaned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, reasonWaitingForCSI, metav1.ConditionFalse)

	if err := r.KubeClient.CoreV1().Secrets(csiDriverNamespace).Delete(ctx, csiConfigSecret, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.KubeClient.AppsV1().Deployments(csiDriverNamespace).Delete(ctx, "vmware-vsphere-csi-driver-controller", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	installStorageCSIDriverFixture(t, r, targetServer)
	r.readyStabilityCount = readyStabilityThreshold - 1
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	if complete, err := isCompletionRecordedForSpec(m); err != nil || !complete {
		t.Fatalf("migration completion was not recorded: %v", err)
	}
	node, err = r.KubeClient.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil || !slices.Contains(node.Spec.Taints, taint) {
		t.Fatalf("target Node lost its fence: %v, err = %v", node, err)
	}
}
