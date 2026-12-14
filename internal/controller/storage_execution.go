//go:build !lab_worker_fencing

package controller

import "context"

const labWorkerFencing = false

func (r *VmwareCloudFoundationMigrationReconciler) labVolumeBlocker(context.Context) (string, error) {
	return "", nil
}
