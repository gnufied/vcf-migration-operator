package controller

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/util"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

func TestStorageSourceTopologyBeforeAddingTarget(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		r, m := planningFixture(t, func(r *VmwareCloudFoundationMigrationReconciler, _ *migrationv1alpha1.VmwareCloudFoundationMigration) {
			r.KubeClient = fakekube.NewClientset() // No PVs or PVCs.
		})
		r.StorageController.(*storage.StorageController).SourceTopologyCheck = nil

		host, port, err := net.SplitHostPort(c.URL().Host)
		if err != nil {
			t.Fatal(err)
		}
		password, _ := simulator.DefaultLogin.Password()
		source, err := vsphere.NewSession(ctx, vsphere.Params{
			Server: c.URL().Host, Datacenter: "DC0", Username: simulator.DefaultLogin.Username(), Password: password, Insecure: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close(ctx)
		dc, err := source.Finder.Datacenter(ctx, source.Datacenter)
		if err != nil {
			t.Fatal(err)
		}
		cluster, err := source.Finder.DefaultClusterComputeResource(ctx)
		if err != nil {
			t.Fatal(err)
		}
		infras := r.ConfigClient.ConfigV1().Infrastructures()
		infra, err := infras.Get(ctx, "cluster", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		platform := infra.Spec.PlatformSpec.VSphere
		platform.VCenters = []configv1.VSpherePlatformVCenterSpec{{Server: host, Datacenters: []string{dc.Name()}}}
		domain := &platform.FailureDomains[0]
		domain.Server = host
		domain.Topology.Datacenter = dc.Name()
		domain.Topology.ComputeCluster = cluster.InventoryPath
		if _, err := infras.Update(ctx, infra, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		// The rendered single-vCenter config has no [Labels] section. No
		// kube-system vsphere-creds Secret exists in this fixture.
		config := fmt.Sprintf("[VirtualCenter %q]\nuser = %q\npassword = %q\nport = %q\n", host, simulator.DefaultLogin.Username(), password, port)
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: csiDriverNamespace, Name: csiConfigSecret},
			Data:       map[string][]byte{"cloud.conf": []byte(config)},
		}
		if _, err := r.KubeClient.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}

		m = reconcilePlan(t, r, m)
		requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonPlanBlocked, metav1.ConditionFalse)
		condition := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
		if !strings.Contains(condition.Message, "SourceTopologyUnavailable") || !strings.Contains(condition.Message, "no visible tag") {
			t.Fatalf("missing source tags: %s", condition.Message)
		}

		regionID, zoneID, err := vsphere.CreateRegionAndZoneTags(ctx, source, domain.Region, domain.Zone)
		if err != nil {
			t.Fatal(err)
		}
		if err := vsphere.AttachFailureDomainTags(ctx, source, regionID, zoneID, dc, cluster); err != nil {
			t.Fatal(err)
		}
		m = reconcilePlan(t, r, m)
		requirePlanCondition(t, m, migrationv1alpha1.ConditionStoragePlanned, migrationv1alpha1.ReasonCompleted, metav1.ConditionTrue)

		m.Spec.State = migrationv1alpha1.MigrationStateRunning
		if err := r.Update(ctx, m); err != nil {
			t.Fatal(err)
		}
		m = reconcilePlan(t, r, m)
		if m.Status.StartTime == nil {
			t.Fatal("migration did not record start after successful planning")
		}
		util.SetCondition(m, migrationv1alpha1.ConditionDestinationInitialized, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, "initialized")
		if err := r.Status().Update(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := source.TagManager.DetachTag(ctx, zoneID, cluster); err != nil {
			t.Fatal(err)
		}
		_, mismatchedZoneID, err := vsphere.CreateRegionAndZoneTags(ctx, source, domain.Region, "wrong-zone")
		if err != nil {
			t.Fatal(err)
		}
		if err := source.TagManager.AttachTag(ctx, mismatchedZoneID, cluster); err != nil {
			t.Fatal(err)
		}

		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(m)})
		if err == nil || !strings.Contains(err.Error(), `resolves category "openshift-zone" to "wrong-zone", expected "old-zone"`) {
			t.Fatalf("reconcile with mismatched source zone: %v", err)
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
			t.Fatal(err)
		}
		requirePlanCondition(t, m, migrationv1alpha1.ConditionMultiSiteConfigured, migrationv1alpha1.ReasonFailed, metav1.ConditionFalse)
		applied, err := r.hasTargetVCenterConfiguration(ctx, m)
		if err != nil || applied {
			t.Fatalf("target vCenter configuration applied = %v, err = %v", applied, err)
		}
	})
}

func TestStoragePreflightWithLegacyInfrastructure(t *testing.T) {
	ctx := context.Background()
	r, m := planningFixture(t)
	infras := r.ConfigClient.ConfigV1().Infrastructures()
	infra, err := infras.Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	platform := infra.Spec.PlatformSpec.VSphere
	platform.VCenters = []configv1.VSpherePlatformVCenterSpec{{Server: "source.example.com"}}
	platform.FailureDomains = nil
	if _, err := infras.Update(ctx, infra, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.validateMigrationFailureDomains(ctx, m); err == nil || !strings.Contains(err.Error(), "configure spec.platformSpec.vsphere.failureDomains") {
		t.Fatalf("legacy Infrastructure preflight: %v", err)
	}
}
