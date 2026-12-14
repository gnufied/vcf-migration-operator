//go:build lab_worker_fencing

package controller

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/vcf-migration-operator/internal/storageplan"
)

const labWorkerFencing = true

// labVolumeBlocker checks live inventory independently of the storage plan,
// which only plans bound vSphere volumes and can omit pending claims.
func (r *VmwareCloudFoundationMigrationReconciler) labVolumeBlocker(ctx context.Context) (string, error) {
	pvs, err := r.KubeClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing PVs for the worker fencing lab: %w", err)
	}
	for _, pv := range pvs.Items {
		if pv.Spec.CSI != nil || storageplan.IsVSphereVolume(&pv) {
			return fmt.Sprintf("Worker fencing lab requires no CSI or legacy vSphere PVs; found PV %q", pv.Name), nil
		}
	}

	pvcs, err := r.KubeClient.CoreV1().PersistentVolumeClaims(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing PVCs for the worker fencing lab: %w", err)
	}
	if len(pvcs.Items) == 0 {
		return "", nil
	}
	classes, err := r.KubeClient.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing StorageClasses for the worker fencing lab: %w", err)
	}
	provisioners := make(map[string]string, len(classes.Items))
	for _, class := range classes.Items {
		provisioners[class.Name] = class.Provisioner
	}
	for _, pvc := range pvcs.Items {
		if isVSphereProvisioner(pvc.Annotations["volume.kubernetes.io/storage-provisioner"]) ||
			isVSphereProvisioner(pvc.Annotations["volume.beta.kubernetes.io/storage-provisioner"]) ||
			(pvc.Spec.StorageClassName != nil && isVSphereProvisioner(provisioners[*pvc.Spec.StorageClassName])) {
			return fmt.Sprintf("Worker fencing lab requires no vSphere PVCs; found PVC %s/%s", pvc.Namespace, pvc.Name), nil
		}
	}
	return "", nil
}

func isVSphereProvisioner(provisioner string) bool {
	return provisioner == storageplan.Driver || provisioner == "kubernetes.io/vsphere-volume"
}
