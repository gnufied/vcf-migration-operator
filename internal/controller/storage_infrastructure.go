package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	"gopkg.in/gcfg.v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/controller/storage"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

const (
	csiDriverNamespace  = "openshift-cluster-csi-drivers"
	csiConfigSecret     = "vsphere-csi-config-secret"
	reasonWaitingForCSI = "WaitingForStorageCSI"
)

// ensureStorageCSIReady checks that the CSI Operator has configured the required
// vCenters and the driver has rolled out that configuration.
func (r *VmwareCloudFoundationMigrationReconciler) ensureStorageCSIReady(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration) (ctrl.Result, error) {
	const condition = migrationv1alpha1.ConditionStorageCSIReady
	sourceCleaned := labWorkerFencing && isConditionComplete(migration, migrationv1alpha1.ConditionSourceCleaned)
	waiting, err := r.checkStorageCSI(ctx, migration, sourceCleaned)
	if err != nil {
		util.SetCondition(migration, migrationv1alpha1.ConditionReady, metav1.ConditionFalse, reasonWaitingForCSI, err.Error())
		return ctrl.Result{}, err
	}
	if waiting != "" {
		util.SetCondition(migration, condition, metav1.ConditionFalse, reasonWaitingForCSI, waiting)
		util.SetCondition(migration, migrationv1alpha1.ConditionReady, metav1.ConditionFalse, reasonWaitingForCSI, waiting)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	message := "The vSphere CSI controller has rolled out the source and target vCenter configuration"
	if sourceCleaned {
		message = "The vSphere CSI controller has rolled out the target-only vCenter configuration"
	}
	if util.SetCondition(migration, condition, metav1.ConditionTrue, migrationv1alpha1.ReasonCompleted, message) && r.Recorder != nil {
		r.Recorder.Eventf(migration, nil, "Normal", condition, condition, "%s", message)
	}
	return ctrl.Result{}, nil
}

func (r *VmwareCloudFoundationMigrationReconciler) checkStorageCSI(ctx context.Context, migration *migrationv1alpha1.VmwareCloudFoundationMigration, sourceCleaned bool) (string, error) {
	driverObject, err := r.DynamicClient.Resource(storage.ClusterCSIDriverGVR).Get(ctx, vsphereCSIDriverName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading vSphere ClusterCSIDriver: %w", err)
	}
	managementState, _, err := unstructured.NestedString(driverObject.Object, "spec", "managementState")
	if err != nil {
		return "", fmt.Errorf("reading vSphere ClusterCSIDriver management state: %w", err)
	}
	if managementState != "Managed" {
		return "Waiting for the vSphere ClusterCSIDriver to be Managed", nil
	}
	var driver struct {
		Status struct {
			Conditions []metav1.Condition `json:"conditions"`
		} `json:"status"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(driverObject.Object, &driver); err != nil {
		return "", fmt.Errorf("decoding vSphere ClusterCSIDriver status: %w", err)
	}
	for _, cond := range driver.Status.Conditions {
		// The operator can report a login failure as an upgrade block instead
		// of a degradation, depending on whether storage is already in use.
		if (strings.HasSuffix(cond.Type, "Degraded") && cond.Status == metav1.ConditionTrue) ||
			(cond.Reason == "vsphere_connection_failed" && cond.Status != metav1.ConditionTrue) {
			return fmt.Sprintf("Waiting for the vSphere CSI Operator: %s (%s)", cond.Type, cond.Reason), nil
		}
	}

	infra, err := openshift.NewInfrastructureManager(r.ConfigClient).Get(ctx)
	if err != nil {
		return "", fmt.Errorf("reading Infrastructure for storage CSI: %w", err)
	}
	platform := infra.Spec.PlatformSpec.VSphere
	if platform == nil {
		return "Waiting for vSphere configuration in Infrastructure", nil
	}
	var servers []string
	if !sourceCleaned {
		source, err := sourceVCenterServer(platform.FailureDomains, migration.Status.FailureDomainMappings)
		if err != nil {
			return "", err
		}
		servers = append(servers, source)
	}
	for _, fd := range migration.Spec.FailureDomains {
		if !slices.Contains(servers, fd.Server) {
			servers = append(servers, fd.Server)
		}
	}
	for _, server := range servers {
		if !slices.ContainsFunc(platform.VCenters, func(vc configv1.VSpherePlatformVCenterSpec) bool { return vc.Server == server }) {
			return fmt.Sprintf("Waiting for vCenter %q in Infrastructure", server), nil
		}
	}

	return r.checkStorageCSIDriverConfig(ctx, servers, sourceCleaned)
}

func (r *VmwareCloudFoundationMigrationReconciler) checkStorageCSIDriverConfig(ctx context.Context, servers []string, sourceCleaned bool) (string, error) {
	secret, err := r.KubeClient.CoreV1().Secrets(csiDriverNamespace).Get(ctx, csiConfigSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "Waiting for the CSI Operator to render the vSphere driver configuration", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading vSphere CSI configuration Secret: %w", err)
	}
	var config struct {
		VirtualCenter map[string]*struct{ User, Password string }
	}
	// Ignore fields unrelated to vCenter login. Do not publish parser errors
	// because the configuration includes credentials.
	if err := gcfg.FatalOnly(gcfg.ReadInto(&config, bytes.NewReader(secret.Data["cloud.conf"]))); err != nil {
		return "Waiting for a valid vSphere CSI configuration", nil
	}
	for _, server := range servers {
		vc := config.VirtualCenter[server]
		if vc == nil || vc.User == "" || vc.Password == "" {
			return fmt.Sprintf("Waiting for vCenter %q in the rendered CSI configuration", server), nil
		}
	}
	if sourceCleaned && len(config.VirtualCenter) != len(servers) {
		return "Waiting for only target vCenters in the rendered CSI configuration", nil
	}

	return r.checkStorageCSIControllerRollout(ctx, secret)
}

func (r *VmwareCloudFoundationMigrationReconciler) checkStorageCSIControllerRollout(ctx context.Context, secret *corev1.Secret) (string, error) {
	// The OpenShift CSI Operator annotates the controller Pod template with
	// the library-go hash of the rendered Secret's data.
	secretKey := fmt.Sprintf("%s.%s.secret", csiDriverNamespace, csiConfigSecret)
	dependency := fmt.Sprintf("operator.openshift.io/dep-%x", sha256.Sum256([]byte(secretKey)))[:63]
	hasher := fnv.New32()
	if err := json.NewEncoder(hasher).Encode(secret.Data); err != nil {
		return "", fmt.Errorf("hashing vSphere CSI configuration Secret: %w", err)
	}
	wantHash := base64.URLEncoding.EncodeToString(hasher.Sum(nil))
	for _, name := range []string{"vmware-vsphere-csi-driver-controller", "vsphere-csi-driver-controller"} {
		deployment, err := r.KubeClient.AppsV1().Deployments(csiDriverNamespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading vSphere CSI controller Deployment: %w", err)
		}
		replicas := ptr.Deref(deployment.Spec.Replicas, 1)
		if deployment.Spec.Template.Annotations[dependency] == wantHash && deployment.Status.ObservedGeneration >= deployment.Generation &&
			replicas > 0 && deployment.Status.UpdatedReplicas == replicas && deployment.Status.Replicas == replicas &&
			deployment.Status.AvailableReplicas == replicas {
			return "", nil
		}
	}
	return "Waiting for the vSphere CSI controller to roll out the rendered vCenter configuration", nil
}
