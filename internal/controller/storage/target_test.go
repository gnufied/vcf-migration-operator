package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// addVolume adds a bound vSphere PV and PVC named data in namespace.
func addVolume(t *testing.T, s *StorageController, namespace, size string) {
	t.Helper()
	ctx := context.Background()
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: namespace + "-pv", UID: types.UID(namespace + "-pv-uid")},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: storageplan.Driver, VolumeHandle: namespace + "-disk"},
			},
			ClaimRef: &corev1.ObjectReference{Namespace: namespace, Name: "data", UID: types.UID(namespace + "-pvc-uid")},
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
	if _, err := s.KubeClient.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating PV: %v", err)
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: namespace, UID: pv.Spec.ClaimRef.UID},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: pv.Name, StorageClassName: ptr.To("thin-csi")},
	}
	if _, err := s.KubeClient.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating PVC: %v", err)
	}
}

// removeFixtureVolume deletes the volume that storageFixture seeds.
func removeFixtureVolume(t *testing.T, s *StorageController) {
	t.Helper()
	ctx := context.Background()
	if err := s.KubeClient.CoreV1().PersistentVolumes().Delete(ctx, "pv", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.KubeClient.CoreV1().PersistentVolumeClaims("app").Delete(ctx, "data", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

func storagePlanned(t *testing.T, m *migrationv1alpha1.VmwareCloudFoundationMigration) *metav1.Condition {
	t.Helper()
	c := apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned)
	if c == nil {
		t.Fatal("StoragePlanned condition missing")
	}
	return c
}

// useSimulator points the fixture's target failure domain and credentials at
// the simulator and connects through the real vSphere reader.
func useSimulator(ctx context.Context, t *testing.T, s *StorageController, m *migrationv1alpha1.VmwareCloudFoundationMigration, c *vim25.Client) *mo.Datastore {
	t.Helper()
	s.TargetReader = nil
	finder := find.NewFinder(c, true)
	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	finder.SetDatacenter(dc)
	ds, err := finder.DefaultDatastore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var props mo.Datastore
	if err := ds.Properties(ctx, ds.Reference(), []string{"summary"}, &props); err != nil {
		t.Fatal(err)
	}
	fd := &m.Spec.FailureDomains[0]
	fd.Server = c.URL().Host
	fd.Topology.Datacenter = dc.Name()
	fd.Topology.Datastore = ds.InventoryPath
	password, _ := simulator.DefaultLogin.Password()
	_, err = s.KubeClient.CoreV1().Secrets(m.Namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: m.Spec.TargetVCenterCredentialsSecret.Name},
		Data: map[string][]byte{
			fd.Server + ".username": []byte(simulator.DefaultLogin.Username()),
			fd.Server + ".password": []byte(password),
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return &props
}

func TestTargetPolicyDeterminesPlanning(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		s, m := storageFixture(t)
		useSimulator(ctx, t, s, m, c)
		target := &storagev1.StorageClass{
			ObjectMeta:        metav1.ObjectMeta{Name: "target-csi", UID: "target-csi-uid"},
			Provisioner:       storageplan.Driver,
			ReclaimPolicy:     ptr.To(corev1.PersistentVolumeReclaimRetain),
			VolumeBindingMode: ptr.To(storagev1.VolumeBindingWaitForFirstConsumer),
		}
		if _, err := s.KubeClient.StorageV1().StorageClasses().Create(ctx, target, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		m.Spec.Storage.StorageClassMapping = []migrationv1alpha1.StorageClassMapping{{Source: "thin-csi", Target: "target-csi"}}
		for _, tt := range []struct {
			name, source, target string
			blocked              bool
		}{
			{name: "compatible target policy", source: "missing-policy", target: "vSAN Default Storage Policy"},
			{name: "missing target policy", source: "vSAN Default Storage Policy", target: "missing-policy", blocked: true},
			{name: "default target policy is deferred", source: "missing-policy", target: "openshift-storage-policy-infra"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				setPolicy(ctx, t, s, "thin-csi", tt.source)
				setPolicy(ctx, t, s, "target-csi", tt.target)
				if _, err := s.EnsureStoragePlanned(ctx); err != nil {
					t.Fatalf("EnsureStoragePlanned: %v", err)
				}
				condition := storagePlanned(t, m)
				if (condition.Status == metav1.ConditionFalse) != tt.blocked {
					t.Fatalf("StoragePlanned = %+v, want blocked %v", condition, tt.blocked)
				}
				if tt.blocked && !strings.Contains(condition.Message, "1 volumes blocked") {
					t.Fatalf("StoragePlanned message = %q, want a blocked volume", condition.Message)
				}
			})
		}
	})
}

func setPolicy(ctx context.Context, t *testing.T, s *StorageController, class, policy string) {
	t.Helper()
	sc, err := s.KubeClient.StorageV1().StorageClasses().Get(ctx, class, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sc.Parameters = map[string]string{"storagepolicyname": policy}
	if _, err := s.KubeClient.StorageV1().StorageClasses().Update(ctx, sc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestAggregateDatastoreCapacityAcrossNamespaces(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		s, m := storageFixture(t)
		ds := useSimulator(ctx, t, s, m, c)
		// Each volume fits alone; together they exceed the free space.
		size := resource.NewQuantity(ds.Summary.FreeSpace*2/3, resource.BinarySI).String()
		removeFixtureVolume(t, s)
		addVolume(t, s, "first", size)
		if _, err := s.EnsureStoragePlanned(ctx); err != nil {
			t.Fatalf("EnsureStoragePlanned one namespace: %v", err)
		}
		if condition := storagePlanned(t, m); condition.Status != metav1.ConditionTrue {
			t.Fatalf("StoragePlanned with one namespace = %+v, want True", condition)
		}

		addVolume(t, s, "second", size)
		if _, err := s.EnsureStoragePlanned(ctx); err != nil {
			t.Fatalf("EnsureStoragePlanned two namespaces: %v", err)
		}
		condition := storagePlanned(t, m)
		if condition.Status != metav1.ConditionFalse || !strings.Contains(condition.Message, "InsufficientDatastoreCapacity") || !strings.Contains(condition.Message, "for 2 volumes") {
			t.Fatalf("StoragePlanned with two namespaces = %+v, want InsufficientDatastoreCapacity for both volumes", condition)
		}
	})
}

func TestDatastoreDemandsKeyedByVCenterAndDatastore(t *testing.T) {
	gi := resource.MustParse("1Gi")
	fd := func(name, server string) *configv1.VSpherePlatformFailureDomainSpec {
		return &configv1.VSpherePlatformFailureDomainSpec{Name: name, Server: server, Topology: configv1.VSpherePlatformTopology{Datastore: "/dc/datastore/ds"}}
	}
	shared := vsphere.DatastoreInfo{VCenter: "vc-a", ID: "datastore-1", FreeSpace: gi.Value() * 3 / 2}

	demands := datastoreDemands{}
	demands.add(shared, fd("a", "vc-a.example.com"), &gi)
	demands.add(shared, fd("b", "vc-a.example.com"), &gi)
	if blockers := demands.blockers(); len(blockers) != 1 || blockers[0].Reason != "InsufficientDatastoreCapacity" {
		t.Fatalf("blockers for failure domains sharing a datastore = %+v, want one capacity blocker", blockers)
	}

	demands = datastoreDemands{}
	demands.add(shared, fd("a", "vc-a.example.com"), &gi)
	demands.add(vsphere.DatastoreInfo{VCenter: "vc-b", ID: "datastore-1", FreeSpace: shared.FreeSpace}, fd("b", "vc-b.example.com"), &gi)
	if blockers := demands.blockers(); len(blockers) != 0 {
		t.Fatalf("blockers for same-named datastores in different vCenters = %+v, want none", blockers)
	}
}

func TestTargetClassDatastoreURL(t *testing.T) {
	for _, tt := range []struct {
		name    string
		url     string
		blocked bool
	}{
		{name: "matches target datastore", url: "ds:////dc/datastore/ds"},
		{name: "pinned to source datastore", url: "ds:///vmfs/volumes/source/", blocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, m := storageFixture(t)
			ctx := context.Background()
			sc, err := s.KubeClient.StorageV1().StorageClasses().Get(ctx, "thin-csi", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			sc.Parameters["datastoreurl"] = tt.url
			if _, err := s.KubeClient.StorageV1().StorageClasses().Update(ctx, sc, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.EnsureStoragePlanned(ctx); err != nil {
				t.Fatalf("EnsureStoragePlanned: %v", err)
			}
			if blocked := storagePlanned(t, m).Status == metav1.ConditionFalse; blocked != tt.blocked {
				t.Fatalf("StoragePlanned = %+v, want blocked %v", storagePlanned(t, m), tt.blocked)
			}
		})
	}
}

func TestTargetReadFailureIsNotABlocker(t *testing.T) {
	s, m := storageFixture(t)
	s.TargetReader = &fakeTargetReader{err: fmt.Errorf("vCenter unreachable")}
	if _, err := s.EnsureStoragePlanned(context.Background()); err == nil || !strings.Contains(err.Error(), "vCenter unreachable") {
		t.Fatalf("EnsureStoragePlanned = %v, want the read error", err)
	}
	if apimeta.FindStatusCondition(m.Status.Conditions, migrationv1alpha1.ConditionStoragePlanned) != nil {
		t.Fatalf("inconclusive check published a result: %+v", m.Status)
	}
}
