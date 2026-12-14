package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	configv1 "github.com/openshift/api/config/v1"
	machinev1beta1 "github.com/openshift/api/machine/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/execution"
	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
)

const storageSiteLabel = "migration.openshift.io/site"
const storageTargetTaintKey = "migration.openshift.io/storage-target"

// +kubebuilder:rbac:groups="",resources=nodes,verbs=update

func storageTargetTaint(m *migrationv1alpha1.VmwareCloudFoundationMigration) corev1.Taint {
	return corev1.Taint{Key: storageTargetTaintKey, Value: string(m.UID), Effect: corev1.TaintEffectNoSchedule}
}

// EnsureWorkerSites verifies existing target workers before allowing new
// MachineSets to be created or existing Nodes to be used. A target without a
// fence is a conflict: patching on a taint now cannot prove it was fenced at boot.
func (s *StorageController) EnsureWorkerSites(ctx context.Context, sourceServer string) (bool, error) {
	m := s.migration
	if !m.Spec.MigrateStorage || m.UID == "" || m.Status.StartTime == nil || m.Spec.State != migrationv1alpha1.MigrationStateRunning {
		return false, fmt.Errorf("preparing worker sites requires a started, running storage migration")
	}
	sourceSite, targetSite := string(m.UID)+"-source", string(m.UID)+"-target"
	taint := storageTargetTaint(m)

	sourceSets, targetSets, err := s.storageWorkerSets(ctx, sourceServer, targetSite, taint)
	if err != nil {
		return false, err
	}

	machines, err := s.MachineClient.MachineV1beta1().Machines(openshift.MachineAPINamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("listing Machines for storage worker sites: %w", err)
	}
	var nodesToLabel []*corev1.Node
	targetNodes := map[string]bool{}
	nodeMachines := map[types.UID]string{}
	targetsLinked := true
	for i := range machines.Items {
		machine := &machines.Items[i]
		switch machine.Labels["machine.openshift.io/cluster-api-machine-role"] {
		case "master", "control-plane":
			// CPMS replacements do not use a worker MachineSet or its fence.
			continue
		}
		site, target, err := s.storageMachineSite(machine, sourceServer)
		if err != nil {
			return false, err
		}
		if site == "" {
			continue
		}
		for _, siteLabels := range []map[string]string{machine.Labels, machine.Spec.Labels} {
			if err := verifySiteLabel(siteLabels, site); err != nil {
				return false, fmt.Errorf("checking Machine %q: %w", machine.Name, err)
			}
		}
		if target {
			if err := verifyStorageTargetMachine(machine, targetSets, site, taint); err != nil {
				return false, err
			}
		}

		node, err := s.storageMachineNode(ctx, machine)
		if err != nil {
			return false, err
		}
		if node == nil {
			if target {
				targetsLinked = false
			}
			continue
		}
		if other, found := nodeMachines[node.UID]; found {
			return false, fmt.Errorf("node %q is referenced by both Machine %q and Machine %q", node.Name, other, machine.Name)
		}
		nodeMachines[node.UID] = machine.Name
		if err := verifySiteLabel(node.Labels, site); err != nil {
			return false, fmt.Errorf("checking Node %q: %w", node.Name, err)
		}
		if target {
			if !hasStorageTargetTaint(node.Spec.Taints, taint) {
				return false, fmt.Errorf("target Node %q lacks its migration scheduling fence", node.Name)
			}
			targetNodes[node.Name] = true
		}
		if node.Labels[storageSiteLabel] != site {
			if node.Labels == nil {
				node.Labels = map[string]string{}
			}
			node.Labels[storageSiteLabel] = site
			nodesToLabel = append(nodesToLabel, node)
		}
	}

	if err := s.checkStorageWorkloadTolerations(ctx, taint, targetNodes); err != nil {
		return false, err
	}
	for _, set := range sourceSets {
		if err := s.labelStorageSourceSet(ctx, set, sourceSite); err != nil {
			return false, err
		}
	}
	for _, node := range nodesToLabel {
		if err := execution.Check(ctx); err != nil {
			return false, err
		}
		if _, err := s.KubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
			return false, fmt.Errorf("labeling storage Node %q: %w", node.Name, err)
		}
	}
	return targetsLinked, nil
}

func (s *StorageController) storageWorkerSets(
	ctx context.Context, sourceServer, targetSite string, taint corev1.Taint,
) ([]*machinev1beta1.MachineSet, map[types.UID]*machinev1beta1.MachineSet, error) {
	machineMgr := openshift.NewMachineManager(s.KubeClient, s.MachineClient, s.DynamicClient)
	sets, err := machineMgr.ListMachineSets(ctx)
	if err != nil {
		return nil, nil, err
	}
	var sourceSets []*machinev1beta1.MachineSet
	targetSets := map[types.UID]*machinev1beta1.MachineSet{}
	for _, set := range sets {
		provider, err := openshift.ExtractVSphereProviderSpec(set)
		if err != nil || provider.Workspace == nil {
			continue
		}
		switch {
		case provider.Workspace.Server == sourceServer:
			sourceSets = append(sourceSets, set)
		case s.isTargetServer(provider.Workspace.Server):
			if err := s.verifyStorageTargetSet(ctx, set, provider, targetSite, taint); err != nil {
				return nil, nil, err
			}
			targetSets[set.UID] = set
		}
	}
	return sourceSets, targetSets, nil
}

func (s *StorageController) isTargetServer(server string) bool {
	return slices.ContainsFunc(s.migration.Spec.FailureDomains, func(fd configv1.VSpherePlatformFailureDomainSpec) bool {
		return fd.Server == server
	})
}

func (s *StorageController) storageMachineSite(machine *machinev1beta1.Machine, sourceServer string) (site string, target bool, err error) {
	raw := machine.Spec.ProviderSpec.Value
	if raw == nil {
		return "", false, fmt.Errorf("checking Machine %q: missing provider spec", machine.Name)
	}
	var provider machinev1beta1.VSphereMachineProviderSpec
	if err := json.Unmarshal(raw.Raw, &provider); err != nil {
		return "", false, fmt.Errorf("reading provider spec of Machine %q: %w", machine.Name, err)
	}
	if provider.Workspace == nil || provider.Workspace.Server == "" {
		return "", false, fmt.Errorf("checking Machine %q: missing vCenter", machine.Name)
	}
	switch server := provider.Workspace.Server; {
	case server == sourceServer:
		return string(s.migration.UID) + "-source", false, nil
	case s.isTargetServer(server):
		return string(s.migration.UID) + "-target", true, nil
	default:
		return "", false, nil
	}
}

func (s *StorageController) storageMachineNode(ctx context.Context, machine *machinev1beta1.Machine) (*corev1.Node, error) {
	ref := machine.Status.NodeRef
	if ref == nil {
		return nil, nil
	}
	node, err := s.KubeClient.CoreV1().Nodes().Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading Node %q for Machine %q: %w", ref.Name, machine.Name, err)
	}
	if ref.UID == "" || node.UID != ref.UID {
		return nil, fmt.Errorf("validating Node %q: Machine %q references a missing or changed UID", node.Name, machine.Name)
	}
	if machine.Spec.ProviderID != nil && *machine.Spec.ProviderID != "" && node.Spec.ProviderID != "" &&
		node.Spec.ProviderID != *machine.Spec.ProviderID {
		return nil, fmt.Errorf("validating Node %q: its provider ID conflicts with Machine %q", node.Name, machine.Name)
	}
	if !node.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return node, nil
}

func verifySiteLabel(existing map[string]string, expected string) error {
	if value, found := existing[storageSiteLabel]; found && value != expected {
		return fmt.Errorf("conflicting %s label %q (expected %q)", storageSiteLabel, value, expected)
	}
	return nil
}

func setWorkerTemplateSite(set *machinev1beta1.MachineSet, site string) error {
	template := &set.Spec.Template
	if template.Labels == nil {
		template.Labels = map[string]string{}
	}
	template.Labels[storageSiteLabel] = site
	if template.Spec.Labels == nil {
		template.Spec.Labels = map[string]string{}
	}
	template.Spec.Labels[storageSiteLabel] = site
	selector, err := metav1.LabelSelectorAsSelector(&set.Spec.Selector)
	if err != nil {
		return fmt.Errorf("reading selector of MachineSet %q: %w", set.Name, err)
	}
	if !selector.Matches(labels.Set(template.Labels)) {
		return fmt.Errorf("labeling worker template of MachineSet %q would violate its selector", set.Name)
	}
	return nil
}

func (s *StorageController) labelStorageSourceSet(ctx context.Context, set *machinev1beta1.MachineSet, site string) error {
	for _, siteLabels := range []map[string]string{set.Spec.Template.Labels, set.Spec.Template.Spec.Labels} {
		if err := verifySiteLabel(siteLabels, site); err != nil {
			return fmt.Errorf("checking source MachineSet %q: %w", set.Name, err)
		}
	}
	if set.Spec.Template.Labels[storageSiteLabel] == site && set.Spec.Template.Spec.Labels[storageSiteLabel] == site {
		return nil
	}
	set = set.DeepCopy()
	if err := setWorkerTemplateSite(set, site); err != nil {
		return err
	}
	if err := execution.Check(ctx); err != nil {
		return err
	}
	if _, err := s.MachineClient.MachineV1beta1().MachineSets(set.Namespace).Update(ctx, set, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("labeling source MachineSet %q: %w", set.Name, err)
	}
	return nil
}

func hasStorageTargetTaint(taints []corev1.Taint, expected corev1.Taint) bool {
	return slices.ContainsFunc(taints, func(t corev1.Taint) bool {
		return t.Key == expected.Key && t.Value == expected.Value && t.Effect == expected.Effect
	})
}

func verifyStorageTargetMachine(machine *machinev1beta1.Machine, sets map[types.UID]*machinev1beta1.MachineSet, site string, taint corev1.Taint) error {
	owner := metav1.GetControllerOf(machine)
	if owner == nil || owner.Kind != "MachineSet" || owner.APIVersion != machinev1beta1.GroupVersion.String() {
		return fmt.Errorf("target Machine %q has no verified MachineSet owner", machine.Name)
	}
	set := sets[owner.UID]
	if set == nil || set.Name != owner.Name || machine.DeletionTimestamp != nil ||
		machine.Labels[storageSiteLabel] != site || machine.Spec.Labels[storageSiteLabel] != site ||
		!hasStorageTargetTaint(machine.Spec.Taints, taint) {
		return fmt.Errorf("target Machine %q does not match a fenced target MachineSet", machine.Name)
	}
	var provider machinev1beta1.VSphereMachineProviderSpec
	if err := json.Unmarshal(machine.Spec.ProviderSpec.Value.Raw, &provider); err != nil {
		return fmt.Errorf("reading provider spec of target Machine %q: %w", machine.Name, err)
	}
	templateProvider, err := openshift.ExtractVSphereProviderSpec(set)
	if err != nil {
		return err
	}
	if provider.Workspace == nil || templateProvider.Workspace == nil || provider.Workspace.Server != templateProvider.Workspace.Server ||
		provider.UserDataSecret == nil || templateProvider.UserDataSecret == nil || provider.UserDataSecret.Name != templateProvider.UserDataSecret.Name {
		return fmt.Errorf("target Machine %q has different vCenter or bootstrap data than MachineSet %q", machine.Name, set.Name)
	}
	return nil
}

// checkStorageWorkloadTolerations checks admitted Pods, including tolerations
// added by namespace policy, without requiring PV node affinity. Until verified
// target PVCs can be distinguished, every vSphere PV with a claim is in scope.
func (s *StorageController) checkStorageWorkloadTolerations(ctx context.Context, taint corev1.Taint, targetNodes map[string]bool) error {
	pvs, err := s.KubeClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing storage claims for the scheduling fence: %w", err)
	}
	claims := map[types.NamespacedName]bool{}
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if ref := pv.Spec.ClaimRef; ref != nil && storageplan.IsVSphereVolume(pv) {
			claims[types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}] = true
		}
	}
	if len(claims) == 0 {
		return nil
	}
	pods, err := s.KubeClient.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing Pods to verify the scheduling fence: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, volume := range pod.Spec.Volumes {
			var claim string
			switch {
			case volume.PersistentVolumeClaim != nil:
				claim = volume.PersistentVolumeClaim.ClaimName
			case volume.Ephemeral != nil:
				claim = pod.Name + "-" + volume.Name
			}
			if !claims[types.NamespacedName{Namespace: pod.Namespace, Name: claim}] {
				continue
			}
			if targetNodes[pod.Spec.NodeName] {
				return fmt.Errorf("checking scheduling fence: Pod %s/%s uses vSphere PVC %q on target Node %q", pod.Namespace, pod.Name, claim, pod.Spec.NodeName)
			}
			for _, toleration := range pod.Spec.Tolerations {
				// Check comparison operators too, even if their feature gate is disabled.
				if toleration.ToleratesTaint(klog.FromContext(ctx), &taint, true) {
					return fmt.Errorf("checking scheduling fence: Pod %s/%s uses vSphere PVC %q and tolerates the target worker fence", pod.Namespace, pod.Name, claim)
				}
			}
		}
	}
	return nil
}
