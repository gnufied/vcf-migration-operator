package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

func TestStorageInfrastructureRechecksCSIConfiguration(t *testing.T) {
	ctx := context.Background()
	r, m := planningFixture(t)
	m = reconcilePlan(t, r, m)
	m.Spec.State = migrationv1alpha1.MigrationStateRunning
	if err := r.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	if m.Status.StartTime == nil {
		t.Fatal("storage migration start time was not persisted")
	}

	// The first reconcile after recording the start time attempts destination
	// initialization. The fixture deliberately has no target credentials yet.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err == nil || !strings.Contains(err.Error(), "getting credentials for target.example.com") {
		t.Fatalf("destination initialization on resume: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
		t.Fatal(err)
	}
	if cond := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionDestinationInitialized); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("DestinationInitialized = %+v, want Failed", cond)
	}

	// Seed a successful destination initialization; vCenter folder/tag writes
	// are covered by TestEnsureDestinationInitialized.
	util.SetCondition(m, migrationv1alpha1.ConditionDestinationInitialized, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "initialized")
	source := setStorageSourceInfrastructure(t, r, m)
	target := m.Spec.FailureDomains[0].Server
	if err := r.Status().Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	secrets := r.KubeClient.CoreV1().Secrets(m.Namespace)
	if _, err := secrets.Create(ctx, newTargetCredentialsSecret(m.Namespace, m.Spec.TargetVCenterCredentialsSecret.Name, target, "target-user", "target-password"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	credSecret := newTargetCredentialsSecret(openshift.VSphereCredsSecretNamespace, openshift.VSphereCredsSecretName, source, "source-user", "source-password")
	if _, err := r.KubeClient.CoreV1().Secrets(credSecret.Namespace).Create(ctx, credSecret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: openshift.CloudProviderConfigMapNamespace, Name: openshift.CloudProviderConfigMapName},
		Data:       map[string]string{"config": fmt.Sprintf("global: {}\nvcenter:\n  %s:\n    server: %s\n    datacenters:\n    - dc-source\n", source, source)},
	}
	if _, err := r.KubeClient.CoreV1().ConfigMaps(cm.Namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionMultiSiteConfigured, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	creds, err := r.KubeClient.CoreV1().Secrets(credSecret.Namespace).Get(ctx, credSecret.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(creds.Data[source+".username"]) != "source-user" || string(creds.Data[target+".username"]) != "target-user" {
		t.Fatal("multi-site configuration did not preserve source credentials and add target credentials")
	}

	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, reasonWaitingForCSI, metav1.ConditionFalse)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionStorageCSIReady, reasonWaitingForCSI, metav1.ConditionFalse)
	installStorageCSIDriverFixture(t, r, source, target)
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, migrationv1alpha1.ReasonStorageExecutionUnsupported, metav1.ConditionFalse)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionStorageCSIReady, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)
	if apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionWorkloadMigrated) != nil {
		t.Fatal("storage reconciliation advanced to worker migration")
	}
	if unchanged := reconcilePlan(t, r, m); unchanged.ResourceVersion != m.ResourceVersion {
		t.Fatal("unchanged CSI readiness caused an extra status update")
	}

	csiSecrets := r.KubeClient.CoreV1().Secrets(csiDriverNamespace)
	secret, err := csiSecrets.Get(ctx, csiConfigSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// An otherwise Available CSI controller still has to pick up the new
	// configuration. Recheck after recording the infrastructure conditions.
	secret.Data["cloud.conf"] = append(secret.Data["cloud.conf"], []byte("\n[Labels]\ntopology-categories = \"openshift-zone,openshift-region\"\n")...)
	secret, err = csiSecrets.Update(ctx, secret, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, reasonWaitingForCSI, metav1.ConditionFalse)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionStorageCSIReady, reasonWaitingForCSI, metav1.ConditionFalse)
	if c := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionReady); !strings.Contains(c.Message, "roll out") {
		t.Fatalf("wait message does not report the pending CSI rollout: %s", c.Message)
	}

	secret.Data["cloud.conf"] = []byte(storageCSIVCenterConfig(target))
	if _, err := csiSecrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, reasonWaitingForCSI, metav1.ConditionFalse)
	if c := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionReady); !strings.Contains(c.Message, source) {
		t.Fatalf("wait message does not identify the missing source vCenter: %s", c.Message)
	}

	drivers := r.DynamicClient.Resource(storage.ClusterCSIDriverGVR)
	driver, err := drivers.Get(ctx, vsphereCSIDriverName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(driver.Object, []any{map[string]any{
		"type": "VMwareVSphereControllerUpgradeable", "status": "False", "reason": "vsphere_connection_failed",
	}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	if _, err := drivers.UpdateStatus(ctx, driver, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	m = reconcilePlan(t, r, m)
	requirePlanCondition(t, m, migrationv1alpha1.ConditionReady, reasonWaitingForCSI, metav1.ConditionFalse)
	if c := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionReady); !strings.Contains(c.Message, "vsphere_connection_failed") {
		t.Fatalf("wait message does not report the operator's connection failure: %s", c.Message)
	}
}

func setStorageSourceInfrastructure(t *testing.T, r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) string {
	t.Helper()
	ctx := context.Background()
	const source = "source.example.com"
	infras := r.ConfigClient.ConfigV1().Infrastructures()
	infra, err := infras.Get(ctx, openshift.InfrastructureName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	platform := infra.Spec.PlatformSpec.VSphere
	platform.VCenters = []configv1.VSpherePlatformVCenterSpec{{Server: source, Datacenters: []string{"dc-source"}}}
	platform.FailureDomains[0].Server = source
	platform.FailureDomains[0].Topology.Datacenter = "dc-source"
	if _, err := infras.Update(ctx, infra, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	m.Status.FailureDomainMappings = []migrationv1alpha1.FailureDomainMapping{{Source: platform.FailureDomains[0].Name, Destination: m.Spec.FailureDomains[0].Name}}
	return source
}

func setStorageCSIConfiguration(t *testing.T, r *VmwareCloudFoundationMigrationReconciler, m *migrationv1alpha1.VmwareCloudFoundationMigration) {
	t.Helper()
	ctx := context.Background()
	source := setStorageSourceInfrastructure(t, r, m)
	manager := openshift.NewInfrastructureManager(r.ConfigClient)
	infra, err := manager.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AddTargetVCenter(ctx, infra, m.Spec.FailureDomains); err != nil {
		t.Fatal(err)
	}
	installStorageCSIDriverFixture(t, r, source, m.Spec.FailureDomains[0].Server)
}

func storageCSIVCenterConfig(server string) string {
	return fmt.Sprintf("[VirtualCenter %q]\nuser = \"user\"\npassword = \"password\"\n", server)
}

func installStorageCSIDriverFixture(t *testing.T, r *VmwareCloudFoundationMigrationReconciler, servers ...string) {
	t.Helper()
	ctx := context.Background()
	var config strings.Builder
	config.WriteString("[Global]\ncluster-id = \"infra\"\n\n")
	for _, server := range servers {
		config.WriteString(storageCSIVCenterConfig(server))
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: csiDriverNamespace, Name: csiConfigSecret},
		Data:       map[string][]byte{"cloud.conf": []byte(config.String())},
	}
	if _, err := r.KubeClient.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	hasher := fnv.New32()
	if err := json.NewEncoder(hasher).Encode(secret.Data); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("openshift-cluster-csi-drivers.vsphere-csi-config-secret.secret"))
	annotation := fmt.Sprintf("operator.openshift.io/dep-%x", key)[:63]
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: csiDriverNamespace, Name: "vmware-vsphere-csi-driver-controller", Generation: 2},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{annotation: base64.URLEncoding.EncodeToString(hasher.Sum(nil))},
		}}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
	if _, err := r.KubeClient.AppsV1().Deployments(deployment.Namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}
