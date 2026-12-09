package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/utils/ptr"

	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
)

const storageWorkerUserDataKey = "userData"
const storageWorkerKubeletConfig = "/etc/openshift/kubelet.conf.d/99-vcf-migration-storage-target.conf"

// FencedWorkerTemplate returns the worker template with its site label and an
// immutable bootstrap Secret that adds the migration taint at Node registration.
func (s *StorageController) FencedWorkerTemplate(ctx context.Context, source *machinev1beta1.MachineSet) (*machinev1beta1.MachineSet, error) {
	m := s.migration
	// The worker kubelet service starts loading config drop-ins in OCP 4.21
	// (Kubernetes 1.34). Older kubelets would ignore this registration fence.
	serverVersion, err := s.KubeClient.Discovery().ServerVersion()
	if err != nil {
		return nil, fmt.Errorf("checking worker bootstrap support: %w", err)
	}
	minimum := utilversion.MajorMinor(1, 34)
	version, err := utilversion.ParseGeneric(serverVersion.GitVersion)
	if err != nil || version.LessThan(minimum) {
		return nil, fmt.Errorf("cannot fence worker registration on Kubernetes %q; OpenShift 4.21 or later is required", serverVersion.GitVersion)
	}

	template := source.DeepCopy()
	sourceSite := string(m.UID) + "-source"
	for _, siteLabels := range []map[string]string{template.Spec.Template.Labels, template.Spec.Template.Spec.Labels} {
		if err := verifySiteLabel(siteLabels, sourceSite); err != nil {
			return nil, fmt.Errorf("checking source MachineSet %q: %w", source.Name, err)
		}
	}
	site := string(m.UID) + "-target"
	if err := setWorkerTemplateSite(template, site); err != nil {
		return nil, err
	}
	taint := storageTargetTaint(m)
	for _, existing := range template.Spec.Template.Spec.Taints {
		if existing.Key == taint.Key {
			return nil, fmt.Errorf("source MachineSet %q already uses the reserved taint %q", source.Name, taint.Key)
		}
	}
	template.Spec.Template.Spec.Taints = append(template.Spec.Template.Spec.Taints, taint)

	provider, err := openshift.ExtractVSphereProviderSpec(source)
	if err != nil {
		return nil, err
	}
	if provider.UserDataSecret == nil || provider.UserDataSecret.Name == "" {
		return nil, fmt.Errorf("source MachineSet %q has no bootstrap Secret", source.Name)
	}
	secrets := s.KubeClient.CoreV1().Secrets(openshift.MachineAPINamespace)
	bootstrap, err := secrets.Get(ctx, provider.UserDataSecret.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading bootstrap Secret for MachineSet %q: %w", source.Name, err)
	}
	data, present, err := storageWorkerIgnition(bootstrap.Data[storageWorkerUserDataKey], taint)
	if err != nil {
		return nil, fmt.Errorf("adding registration fence to bootstrap Secret %q: %w", bootstrap.Name, err)
	}
	if present {
		return nil, fmt.Errorf("source bootstrap Secret %q already has a target worker registration fence", bootstrap.Name)
	}

	name := fencedWorkerSecretName(data)
	expected := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: openshift.MachineAPINamespace,
			Name:      name,
			Labels:    map[string]string{storageSiteLabel: site},
		},
		Immutable: ptr.To(true),
		Data:      map[string][]byte{storageWorkerUserDataKey: data},
	}
	if err := execution.Check(ctx); err != nil {
		return nil, err
	}
	if _, err := secrets.Create(ctx, expected, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, fmt.Errorf("creating fenced worker bootstrap Secret %q: %w", name, err)
		}
		if err := s.verifyFencedWorkerSecret(ctx, name, site, taint); err != nil {
			return nil, err
		}
	}
	provider.UserDataSecret = &corev1.LocalObjectReference{Name: name}
	raw, err := json.Marshal(provider)
	if err != nil {
		return nil, fmt.Errorf("encoding fenced provider spec for MachineSet %q: %w", source.Name, err)
	}
	template.Spec.Template.Spec.ProviderSpec.Value.Raw = raw
	return template, nil
}

func fencedWorkerSecretName(data []byte) string {
	digest := sha256.Sum256(data)
	return fmt.Sprintf("vcf-migration-worker-%x", digest[:16])
}

func (s *StorageController) verifyStorageTargetSet(ctx context.Context, set *machinev1beta1.MachineSet, provider *machinev1beta1.VSphereMachineProviderSpec, site string, taint corev1.Taint) error {
	template := &set.Spec.Template
	if set.UID == "" || !set.DeletionTimestamp.IsZero() ||
		template.Labels[storageSiteLabel] != site || template.Spec.Labels[storageSiteLabel] != site ||
		!hasStorageTargetTaint(template.Spec.Taints, taint) || provider.UserDataSecret == nil {
		return fmt.Errorf("target MachineSet %q does not have this migration's site labels and scheduling fence", set.Name)
	}
	if err := s.verifyFencedWorkerSecret(ctx, provider.UserDataSecret.Name, site, taint); err != nil {
		return fmt.Errorf("verifying bootstrap data for target MachineSet %q: %w", set.Name, err)
	}
	return nil
}

func (s *StorageController) verifyFencedWorkerSecret(ctx context.Context, name, site string, taint corev1.Taint) error {
	secrets := s.KubeClient.CoreV1().Secrets(openshift.MachineAPINamespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading fenced worker bootstrap Secret %q: %w", name, err)
	}
	data := secret.Data[storageWorkerUserDataKey]
	if !ptr.Deref(secret.Immutable, false) || !secret.DeletionTimestamp.IsZero() ||
		secret.Labels[storageSiteLabel] != site || name != fencedWorkerSecretName(data) {
		return fmt.Errorf("bootstrap Secret %q does not match the migration's immutable worker bootstrap data", name)
	}
	_, present, err := storageWorkerIgnition(data, taint)
	if err != nil {
		return fmt.Errorf("checking registration fence in bootstrap Secret %q: %w", name, err)
	}
	if !present {
		return fmt.Errorf("bootstrap Secret %q lacks the registration fence", name)
	}
	return nil
}

// storageWorkerIgnition adds the fence to the worker's first Node registration.
// Machine API copies spec.taints only after registration, which alone leaves a
// scheduling window. Keep the original Ignition config and provision the
// kubelet drop-in in a separate Secret for target workers only.
func storageWorkerIgnition(data []byte, taint corev1.Taint) ([]byte, bool, error) {
	config := map[string]any{}
	if err := utiljson.Unmarshal(data, &config); err != nil {
		return nil, false, fmt.Errorf("decoding worker Ignition: %w", err)
	}
	version, _, err := unstructured.NestedString(config, "ignition", "version")
	if err != nil || !strings.HasPrefix(version, "3.") {
		return nil, false, fmt.Errorf("worker bootstrap must use Ignition 3")
	}
	// Ignition replacement takes precedence over local files, so this bootstrap
	// form cannot guarantee that the drop-in will be present.
	if _, found, err := unstructured.NestedFieldNoCopy(config, "ignition", "config", "replace", "source"); found || err != nil {
		return nil, false, fmt.Errorf("cannot add registration fence to replacement Ignition")
	}
	files, _, err := unstructured.NestedSlice(config, "storage", "files")
	if err != nil {
		return nil, false, fmt.Errorf("reading worker Ignition files: %w", err)
	}
	dropIn := fmt.Appendf(nil, "apiVersion: kubelet.config.k8s.io/v1beta1\nkind: KubeletConfiguration\nregisterWithTaints:\n- key: %q\n  value: %q\n  effect: %q\n", taint.Key, taint.Value, taint.Effect)
	content := "data:;base64," + base64.StdEncoding.EncodeToString(dropIn)
	present := false
	for _, entry := range files {
		file, ok := entry.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("invalid file in worker Ignition")
		}
		path, _, err := unstructured.NestedString(file, "path")
		if err != nil {
			return nil, false, fmt.Errorf("reading worker Ignition file path: %w", err)
		}
		if path == storageWorkerKubeletConfig {
			contents, _ := json.Marshal(file["contents"])
			expected, _ := json.Marshal(map[string]string{"source": content})
			if present || !bytes.Equal(contents, expected) || len(file) != 2 {
				return nil, false, fmt.Errorf("worker Ignition has conflicting file %q", path)
			}
			present = true
			continue
		}
		if strings.HasPrefix(path, "/etc/openshift/kubelet.conf.d/") && strings.HasSuffix(path, ".conf") {
			return nil, false, fmt.Errorf("cannot verify registration fence with existing worker kubelet drop-in %q", path)
		}
	}
	if present {
		return data, true, nil
	}
	files = append(files, map[string]any{"path": storageWorkerKubeletConfig, "contents": map[string]any{"source": content}})
	if err := unstructured.SetNestedSlice(config, files, "storage", "files"); err != nil {
		return nil, false, fmt.Errorf("adding registration fence to worker Ignition: %w", err)
	}
	data, err = json.Marshal(config)
	return data, false, err
}
