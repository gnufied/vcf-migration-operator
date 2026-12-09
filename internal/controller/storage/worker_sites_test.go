package storage

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	machinefake "github.com/openshift/client-go/machine/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
)

const sourceWorkerServer = "source.example.com"

func TestStorageWorkerSites(t *testing.T) {
	ctx := context.Background()
	const sourceSite = "test-migration-source"
	dest := configv1.VSpherePlatformFailureDomainSpec{Name: "target-fd-1", Server: "target.example.com"}
	m := newWorkerSitesMigration(dest)
	source := newSourceWorkerSet()
	ignition := []byte(`{"ignition":{"version":"3.4.0","config":{"merge":[{"source":"https://machine-config-server/config/worker"}]}}}`)
	sourceBootstrap := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: openshift.MachineAPINamespace, Name: "worker-user-data"},
		Data:       map[string][]byte{storageWorkerUserDataKey: ignition},
	}
	// Site comes from the Machine's vCenter, regardless of the Node's name.
	sourceNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "named-like-a-target", UID: "source-node-uid"}}
	sourceMachine := &machinev1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "source-machine", Namespace: source.Namespace},
		Spec:       *source.Spec.Template.Spec.DeepCopy(),
		Status:     machinev1beta1.MachineStatus{NodeRef: &corev1.ObjectReference{Name: sourceNode.Name, UID: sourceNode.UID}},
	}
	kube := fakekube.NewClientset(sourceNode, sourceBootstrap)
	kube.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: "v1.34.1"}
	s := &StorageController{KubeClient: kube, MachineClient: machinefake.NewClientset(source, sourceMachine), migration: m}
	secrets := kube.CoreV1().Secrets(openshift.MachineAPINamespace)
	mgr := openshift.NewMachineManager(kube, s.MachineClient, nil)
	verified, err := s.EnsureWorkerSites(ctx, sourceWorkerServer)
	if err != nil || !verified {
		t.Fatalf("EnsureWorkerSites labeling source: verified = %v, err = %v", verified, err)
	}
	source, err = mgr.GetMachineSet(ctx, source.Name)
	if err != nil {
		t.Fatal(err)
	}
	if source.Spec.Template.Labels[storageSiteLabel] != sourceSite ||
		source.Spec.Template.Spec.Labels[storageSiteLabel] != sourceSite ||
		len(source.Spec.Template.Spec.Taints) != 0 {
		t.Fatalf("source MachineSet template = %#v", source.Spec.Template)
	}
	nodes := kube.CoreV1().Nodes()
	labeledSource, err := nodes.Get(ctx, sourceNode.Name, metav1.GetOptions{})
	if err != nil || labeledSource.Labels[storageSiteLabel] != sourceSite {
		t.Fatalf("source Node = %#v, err = %v", labeledSource, err)
	}
	template, err := s.FencedWorkerTemplate(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	target, err := mgr.CreateWorkerMachineSet(ctx, "target-worker", 1, &dest, template, "test-infra")
	if err != nil {
		t.Fatal(err)
	}
	taint := corev1.Taint{Key: storageTargetTaintKey, Value: string(m.UID), Effect: corev1.TaintEffectNoSchedule}
	if !slices.Contains(target.Spec.Template.Spec.Taints, taint) {
		t.Fatalf("created target template lacks fence: %#v", target.Spec.Template.Spec.Taints)
	}
	targetProvider, err := openshift.ExtractVSphereProviderSpec(target)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := secrets.Get(ctx, targetProvider.UserDataSecret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(bootstrap.Data[storageWorkerUserDataKey], []byte("https://machine-config-server/config/worker")) {
		t.Fatal("target bootstrap lost the worker Ignition merge source")
	}
	unchangedBootstrap, err := secrets.Get(ctx, sourceBootstrap.Name, metav1.GetOptions{})
	if err != nil || !bytes.Equal(unchangedBootstrap.Data[storageWorkerUserDataKey], ignition) {
		t.Fatalf("source bootstrap changed, err = %v", err)
	}
	// The fake API does not assign UIDs; simulate the MachineSet and its first
	// replacement getting their API-server-assigned identities.
	target.UID = "target-machineset-uid"
	sets := s.MachineClient.MachineV1beta1().MachineSets(openshift.MachineAPINamespace)
	if _, err := sets.Update(ctx, target, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	targetNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "named-like-a-source", UID: "initial-target-node-uid"},
		Spec:       corev1.NodeSpec{Taints: []corev1.Taint{taint}},
	}
	machine := &machinev1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "target-machine",
			Namespace:       target.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(target, machinev1beta1.GroupVersion.WithKind("MachineSet"))},
			Labels:          target.Spec.Template.Labels,
		},
		Spec:   *target.Spec.Template.Spec.DeepCopy(),
		Status: machinev1beta1.MachineStatus{NodeRef: &corev1.ObjectReference{Name: targetNode.Name, UID: targetNode.UID}},
	}
	machines := s.MachineClient.MachineV1beta1().Machines(openshift.MachineAPINamespace)
	if _, err := machines.Create(ctx, machine, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nodes.Create(ctx, targetNode, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	verified, err = s.EnsureWorkerSites(ctx, sourceWorkerServer)
	if err != nil || !verified {
		t.Fatalf("EnsureWorkerSites verifying fenced Node: verified = %v, err = %v", verified, err)
	}
	labeledTarget, err := nodes.Get(ctx, targetNode.Name, metav1.GetOptions{})
	if err != nil || labeledTarget.Labels[storageSiteLabel] != "test-migration-target" {
		t.Fatalf("target Node = %#v, err = %v", labeledTarget, err)
	}
	checkStorageWorkerReplacement(t, s, targetNode, machine, taint)
}

func checkStorageWorkerReplacement(t *testing.T, s *StorageController, targetNode *corev1.Node, machine *machinev1beta1.Machine, taint corev1.Taint) {
	t.Helper()
	ctx := context.Background()
	nodes := s.KubeClient.CoreV1().Nodes()
	machines := s.MachineClient.MachineV1beta1().Machines(openshift.MachineAPINamespace)
	if err := nodes.Delete(ctx, targetNode.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	targetNode.UID = "replacement-node-uid"
	targetNode.Spec.Taints = nil
	if _, err := nodes.Create(ctx, targetNode, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	verified, err := s.EnsureWorkerSites(ctx, sourceWorkerServer)
	if err == nil || !strings.Contains(err.Error(), "changed UID") || verified {
		t.Fatalf("EnsureWorkerSites accepted stale NodeRef: verified = %v, err = %v", verified, err)
	}
	machine.Status.NodeRef.UID = targetNode.UID
	if _, err := machines.UpdateStatus(ctx, machine, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	verified, err = s.EnsureWorkerSites(ctx, sourceWorkerServer)
	if err == nil || !strings.Contains(err.Error(), "lacks its migration scheduling fence") || verified {
		t.Fatalf("EnsureWorkerSites accepted unfenced replacement: verified = %v, err = %v", verified, err)
	}
	targetNode.Spec.Taints = []corev1.Taint{taint}
	targetNode.Labels = map[string]string{storageSiteLabel: "different-migration-target"}
	if _, err := nodes.Update(ctx, targetNode, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	verified, err = s.EnsureWorkerSites(ctx, sourceWorkerServer)
	if err == nil || !strings.Contains(err.Error(), "conflicting "+storageSiteLabel) || verified {
		t.Fatalf("EnsureWorkerSites accepted conflicting site ownership: verified = %v, err = %v", verified, err)
	}
}

func TestStorageWorkerSitesRejectBroadTolerations(t *testing.T) {
	ctx := context.Background()
	m := newWorkerSitesMigration(configv1.VSpherePlatformFailureDomainSpec{Name: "target-fd-1", Server: "target.example.com"})
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv"},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: storageplan.Driver}},
			ClaimRef:               &corev1.ObjectReference{Namespace: "app", Name: "data"},
		},
	}
	for _, toleration := range []corev1.Toleration{
		{Operator: corev1.TolerationOpExists},
		{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Operator: corev1.TolerationOpExists, Key: storageTargetTaintKey},
	} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "workload"},
			Spec: corev1.PodSpec{
				Tolerations: []corev1.Toleration{toleration},
				Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"},
				}}},
			},
		}
		source := newSourceWorkerSet()
		s := &StorageController{KubeClient: fakekube.NewClientset(pv, pod), MachineClient: machinefake.NewClientset(source), migration: m}
		verified, err := s.EnsureWorkerSites(ctx, sourceWorkerServer)
		if err == nil || !strings.Contains(err.Error(), "Pod app/workload uses vSphere PVC \"data\" and tolerates") || verified {
			t.Fatalf("EnsureWorkerSites with toleration %#v: verified = %v, err = %v", toleration, verified, err)
		}
		actual, err := s.MachineClient.MachineV1beta1().MachineSets(source.Namespace).Get(ctx, source.Name, metav1.GetOptions{})
		if err != nil || actual.Spec.Template.Spec.Labels[storageSiteLabel] != "" {
			t.Fatalf("source MachineSet changed after rejecting toleration %#v: set = %#v, err = %v", toleration, actual, err)
		}
	}
}

func newWorkerSitesMigration(dest configv1.VSpherePlatformFailureDomainSpec) *migrationv1alpha1.VmwareCloudFoundationMigration {
	start := metav1.Now()
	return &migrationv1alpha1.VmwareCloudFoundationMigration{
		ObjectMeta: metav1.ObjectMeta{UID: "test-migration"},
		Spec: migrationv1alpha1.VmwareCloudFoundationMigrationSpec{
			State:          migrationv1alpha1.MigrationStateRunning,
			MigrateStorage: true,
			FailureDomains: []configv1.VSpherePlatformFailureDomainSpec{dest},
		},
		Status: migrationv1alpha1.VmwareCloudFoundationMigrationStatus{StartTime: &start},
	}
}

func newSourceWorkerSet() *machinev1beta1.MachineSet {
	const name = "source-worker"
	const machineSetLabel = "machine.openshift.io/cluster-api-machineset"
	return &machinev1beta1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: openshift.MachineAPINamespace},
		Spec: machinev1beta1.MachineSetSpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{machineSetLabel: name}},
			Template: machinev1beta1.MachineTemplateSpec{
				ObjectMeta: machinev1beta1.ObjectMeta{Labels: map[string]string{machineSetLabel: name}},
				Spec: machinev1beta1.MachineSpec{ProviderSpec: machinev1beta1.ProviderSpec{Value: &runtime.RawExtension{Raw: []byte(
					`{"kind":"VSphereMachineProviderSpec","apiVersion":"machine.openshift.io/v1beta1","workspace":{"server":"` + sourceWorkerServer + `"},"userDataSecret":{"name":"worker-user-data"}}`,
				)}}},
			},
		},
	}
}
