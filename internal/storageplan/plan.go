// Package storageplan inventories source volumes and resolves non-disruptive migration plans.
package storageplan

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/util"
)

const (
	// Driver is the vSphere CSI driver name.
	Driver = "csi.vsphere.vmware.com"
	// TargetFailureDomainAnnotation overrides the destination of one PVC.
	TargetFailureDomainAnnotation = "migration.openshift.io/target-failure-domain"

	migratedToAnnotation = "pv.kubernetes.io/migrated-to"
	fileVolumePrefix     = "file:"
)

// Target failure domain resolution errors. Their text is used as the volume
// blocker reason, so it must stay a CamelCase identifier.
var (
	errTargetFailureDomainInvalid    = fmt.Errorf("TargetFailureDomainInvalid")
	errTargetFailureDomainUnresolved = fmt.Errorf("TargetFailureDomainUnresolved")
)

// Input is a consistent-enough inventory; binding identities are checked before use.
type Input struct {
	Migration          *migrationv1alpha1.VmwareCloudFoundationMigration
	Infrastructure     *configv1.Infrastructure
	PVs                []corev1.PersistentVolume
	PVCs               []corev1.PersistentVolumeClaim
	Pods               []corev1.Pod
	StorageClasses     []storagev1.StorageClass
	TopologyCategories []string
}

// NamespacePlan contains the volume inventory for one workload namespace.
type NamespacePlan struct {
	Volumes   []migrationv1alpha1.StorageWorkloadMigrationVolume
	Consumers []migrationv1alpha1.StorageWorkloadMigrationConsumer
}

// Plan contains namespace inventories and cluster-wide blockers.
type Plan struct {
	NamespaceMigrationPlanInstances map[string]*NamespacePlan
	Blockers                        []migrationv1alpha1.StorageWorkloadMigrationBlocker
}

// AddBlocker adds one message per reason, matching the API's list-map semantics.
func AddBlocker(volume *migrationv1alpha1.StorageWorkloadMigrationVolume, reason, message string) {
	for _, b := range volume.Blockers {
		if b.Reason == reason {
			return
		}
	}
	volume.Blockers = append(volume.Blockers, blocker(reason, message))
}

func blocker(reason, message string) migrationv1alpha1.StorageWorkloadMigrationBlocker {
	// API messages have a 1024-character limit; inventory names are UTF-8 safe.
	runes := []rune(message)
	if len(runes) > 1024 {
		message = string(runes[:1021]) + "..."
	}
	return migrationv1alpha1.StorageWorkloadMigrationBlocker{Reason: reason, Message: message}
}

// Build computes volume blockers, target placement, and Pod topology compatibility.
func Build(in Input) *Plan {
	plan := &Plan{NamespaceMigrationPlanInstances: map[string]*NamespacePlan{}}

	sources := plan.sourceFailureDomains(in)
	plan.checkFailureDomainTopology(sources, in.Migration.Spec.FailureDomains, in.TopologyCategories)

	classes := indexStorageClasses(in.StorageClasses)
	plan.checkStorageClassMapping(in.Migration.Spec.Storage, classes)

	plan.inventoryPersistentVolumes(in, sources, classes)
	checkPodTopology(plan, in.Pods)
	plan.sortResults()
	return plan
}

func (p *Plan) sourceFailureDomains(in Input) []configv1.VSpherePlatformFailureDomainSpec {
	if in.Infrastructure == nil {
		p.Blockers = append(p.Blockers, blocker("TopologyUnavailable", "source Infrastructure is unavailable; source failure domains cannot be resolved"))
		return nil
	}
	platform := in.Infrastructure.Spec.PlatformSpec.VSphere
	if platform == nil {
		return nil
	}
	if in.Migration.Status.StartTime == nil || !in.Migration.Spec.MigrateStorage {
		return platform.FailureDomains
	}
	// During Running, MultiSiteConfigured adds the target domains to
	// Infrastructure. They must not be treated as source domains on refresh.
	var sourceDomains []configv1.VSpherePlatformFailureDomainSpec
	for _, domain := range platform.FailureDomains {
		if !slices.ContainsFunc(in.Migration.Spec.FailureDomains, func(target configv1.VSpherePlatformFailureDomainSpec) bool {
			return domain.Name == target.Name && domain.Server == target.Server
		}) {
			sourceDomains = append(sourceDomains, domain)
		}
	}
	return sourceDomains
}

func (p *Plan) checkFailureDomainTopology(sources, targets []configv1.VSpherePlatformFailureDomainSpec, categories []string) {
	for _, target := range targets {
		for _, source := range sources {
			if target.Region == source.Region && target.Zone == source.Zone {
				p.Blockers = append(p.Blockers, blocker("TargetTopologyOverlapsSource", fmt.Sprintf("target failure domain %s shares region and zone with source %s", target.Name, source.Name)))
			}
		}
	}
	if len(targets) == 1 && len(categories) > 0 && !standardCategories(categories) {
		p.Blockers = append(p.Blockers, blocker("TopologyCategoriesConflict", "use topology categories openshift-zone and openshift-region"))
	}
}

func (p *Plan) inventoryPersistentVolumes(in Input, sources []configv1.VSpherePlatformFailureDomainSpec, classes map[string]*storagev1.StorageClass) {
	pvcs := make(map[string]*corev1.PersistentVolumeClaim, len(in.PVCs))
	for i := range in.PVCs {
		pvc := &in.PVCs[i]
		pvcs[util.GetObjectKey(pvc.Name, pvc.Namespace)] = pvc
	}

	for i := range in.PVs {
		pv := &in.PVs[i]
		if !IsVSphereVolume(pv) {
			continue
		}
		pvc := p.boundClaim(pv, pvcs)
		if pvc == nil {
			continue
		}

		nsPlan := p.NamespaceMigrationPlanInstances[pvc.Namespace]
		if nsPlan == nil {
			nsPlan = &NamespacePlan{}
			p.NamespaceMigrationPlanInstances[pvc.Namespace] = nsPlan
			if PlatformNamespaceUnsupported(pvc.Namespace) {
				p.Blockers = append(p.Blockers, blocker("PlatformNamespaceUnsupported", fmt.Sprintf("namespace %s requires an unsupported platform quiesce procedure", pvc.Namespace)))
			}
		}

		v := planVolume(in.Migration, pv, pvc, sources, classes)
		nsPlan.Volumes = append(nsPlan.Volumes, v)
	}
}

func (p *Plan) boundClaim(pv *corev1.PersistentVolume, pvcs map[string]*corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	if pv.Status.Phase != corev1.VolumeBound {
		p.Blockers = append(p.Blockers, blocker("UnboundVolume", fmt.Sprintf("PV %s is %s; delete or bind it before migration", pv.Name, pv.Status.Phase)))
		return nil
	}

	ref := pv.Spec.ClaimRef
	var pvc *corev1.PersistentVolumeClaim
	if ref != nil {
		pvc = pvcs[util.GetObjectKey(ref.Name, ref.Namespace)]
	}
	if pvc == nil || ref.UID == "" || pvc.UID != ref.UID || pvc.Spec.VolumeName != pv.Name {
		p.Blockers = append(p.Blockers, blocker("PVCBindingMismatch", fmt.Sprintf("PV %s does not have a matching PVC binding and UID", pv.Name)))
		return nil
	}
	return pvc
}

func (p *Plan) sortResults() {
	for _, nsPlan := range p.NamespaceMigrationPlanInstances {
		sort.Slice(nsPlan.Volumes, func(i, j int) bool { return nsPlan.Volumes[i].SourcePVC.Name < nsPlan.Volumes[j].SourcePVC.Name })
	}
	sort.Slice(p.Blockers, func(i, j int) bool {
		return p.Blockers[i].Reason+p.Blockers[i].Message < p.Blockers[j].Reason+p.Blockers[j].Message
	})
}

// IsVSphereVolume identifies native CSI, in-tree, and CSI-migrated vSphere volumes for inventory.
func IsVSphereVolume(pv *corev1.PersistentVolume) bool {
	return pv.Spec.CSI != nil && pv.Spec.CSI.Driver == Driver || isLegacyVSphereVolume(pv)
}

// isLegacyVSphereVolume identifies in-tree and CSI-migrated vSphere volumes.
func isLegacyVSphereVolume(pv *corev1.PersistentVolume) bool {
	return pv.Spec.VsphereVolume != nil || pv.Annotations[migratedToAnnotation] == Driver
}

func indexStorageClasses(storageClasses []storagev1.StorageClass) map[string]*storagev1.StorageClass {
	classes := make(map[string]*storagev1.StorageClass, len(storageClasses))
	for i := range storageClasses {
		sc := &storageClasses[i]
		classes[sc.Name] = sc
	}
	return classes
}

// checkStorageClassMapping blocks the plan when a mapped target StorageClass
// does not exist, even if no inventoried volume currently uses its source.
func (p *Plan) checkStorageClassMapping(storage *migrationv1alpha1.StorageMigrationSpec, classes map[string]*storagev1.StorageClass) {
	if storage == nil {
		return
	}
	for _, mapping := range storage.StorageClassMapping {
		if classes[mapping.Target] != nil {
			continue
		}
		p.Blockers = append(p.Blockers, blocker("StorageClassMappingTargetMissing", fmt.Sprintf("target StorageClass %s for source StorageClass %s does not exist", mapping.Target, mapping.Source)))
	}
}

// ephemeralVolumeOwner returns the Pod controller of a PVC created for a
// generic ephemeral volume, or nil for any other PVC.
func ephemeralVolumeOwner(pvc *corev1.PersistentVolumeClaim) *metav1.OwnerReference {
	owner := ControllerOwner(pvc)
	if owner == nil || owner.APIVersion != "v1" || owner.Kind != "Pod" {
		return nil
	}
	return owner
}

// supportedPlatformNamespaces lists platform namespaces that have a quiesce plan.
var supportedPlatformNamespaces = map[string]bool{
	"openshift-monitoring":     true,
	"openshift-image-registry": true,
}

// PlatformNamespaceUnsupported identifies platform namespaces without a quiesce plan.
func PlatformNamespaceUnsupported(ns string) bool {
	platformNamespace := strings.HasPrefix(ns, "openshift-") || strings.HasPrefix(ns, "kube-")
	return platformNamespace && !supportedPlatformNamespaces[ns]
}

func standardCategories(categories []string) bool {
	return len(categories) == 2 && (categories[0] == "openshift-zone" && categories[1] == "openshift-region" || categories[1] == "openshift-zone" && categories[0] == "openshift-region")
}

// Parameter reads a CSI parameter case-insensitively.
func Parameter(sc *storagev1.StorageClass, key string) (string, bool) {
	for k, v := range sc.Parameters {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// sourceFailureDomain resolves all affinity terms conservatively; ambiguous placement is unknown.
func sourceFailureDomain(pv *corev1.PersistentVolume, sources []configv1.VSpherePlatformFailureDomainSpec) string {
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		if len(sources) == 1 {
			return sources[0].Name
		}
		return ""
	}

	matches := map[string]bool{}
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, fd := range sources {
			if matchesTopology(term, fd.Region, fd.Zone) {
				matches[fd.Name] = true
			}
		}
	}
	if len(matches) == 1 {
		for name := range matches {
			return name
		}
	}
	return ""
}

// topologyValue returns the region or zone that a recognized topology key selects.
func topologyValue(key, region, zone string) (string, bool) {
	switch key {
	case "topology.csi.vmware.com/openshift-region", "topology.kubernetes.io/region":
		return region, true
	case "topology.csi.vmware.com/openshift-zone", "topology.kubernetes.io/zone":
		return zone, true
	default:
		return "", false
	}
}

func matchesTopology(term corev1.NodeSelectorTerm, region, zone string) bool {
	for _, req := range term.MatchExpressions {
		value, ok := topologyValue(req.Key, region, zone)
		if !ok {
			continue
		}
		contains := slices.Contains(req.Values, value)
		switch req.Operator {
		case corev1.NodeSelectorOpIn:
			if !contains {
				return false
			}
		case corev1.NodeSelectorOpNotIn:
			if contains {
				return false
			}
		case corev1.NodeSelectorOpExists:
		default:
			return false
		}
	}
	return true
}

// targetFailureDomain applies PVC override, source map, and single-target fallback in order.
func targetFailureDomain(m *migrationv1alpha1.VmwareCloudFoundationMigration, pvc *corev1.PersistentVolumeClaim, source string) (string, error) {
	target, override := pvc.Annotations[TargetFailureDomainAnnotation]
	if override {
		for _, entry := range m.Spec.FailureDomains {
			if entry.Name == target {
				return target, nil
			}
		}
		return "", errTargetFailureDomainInvalid
	}

	for _, entry := range m.Spec.FailureDomainMappings {
		if source != "" && entry.Source == source {
			return entry.Destination, nil
		}
	}

	// if there is only one failure domain pick first one
	if len(m.Spec.FailureDomains) == 1 {
		return m.Spec.FailureDomains[0].Name, nil
	}

	return "", errTargetFailureDomainUnresolved
}

// PodVolumes returns inventory indices mounted by a Pod.
func PodVolumes(pod *corev1.Pod, volumes []migrationv1alpha1.StorageWorkloadMigrationVolume) []int {
	var indices []int
	for i, v := range volumes {
		for _, mount := range pod.Spec.Volumes {
			if mount.PersistentVolumeClaim != nil && mount.PersistentVolumeClaim.ClaimName == v.SourcePVC.Name {
				indices = append(indices, i)
				break
			}
		}
	}
	return indices
}

// ControllerOwner returns only the controlling owner, ignoring incidental owner references.
func ControllerOwner(meta metav1.Object) *metav1.OwnerReference { return metav1.GetControllerOf(meta) }

func planVolume(m *migrationv1alpha1.VmwareCloudFoundationMigration, pv *corev1.PersistentVolume, pvc *corev1.PersistentVolumeClaim, sources []configv1.VSpherePlatformFailureDomainSpec, classes map[string]*storagev1.StorageClass) migrationv1alpha1.StorageWorkloadMigrationVolume {

	handle := ""
	if pv.Spec.CSI != nil {
		handle = pv.Spec.CSI.VolumeHandle
	} else if pv.Spec.VsphereVolume != nil {
		handle = pv.Spec.VsphereVolume.VolumePath
	}

	v := migrationv1alpha1.StorageWorkloadMigrationVolume{
		SourcePVC: migrationv1alpha1.MigrationObjectReference{
			Name: pvc.Name, UID: pvc.UID,
		},
		SourcePV: migrationv1alpha1.StorageWorkloadMigrationSourcePV{
			Name: pv.Name, UID: pv.UID, VolumeHandle: handle,
		},
		Target: &migrationv1alpha1.StorageWorkloadMigrationVolumeTarget{},
	}

	if handle == "" {
		AddBlocker(&v, "SourceVolumeHandleMissing", fmt.Sprintf("PV %s has no CSI volume handle or in-tree vSphere volume path", pv.Name))
	}
	checkSourceEligibility(&v, pv, pvc)

	target, err := targetFailureDomain(m, pvc, sourceFailureDomain(pv, sources))

	v.TargetFailureDomain = target

	if err != nil {
		AddBlocker(&v, err.Error(), "set the PVC target-failure-domain annotation to a target in spec.failureDomains")
	}
	fd := util.FindFailureDomainByName(m.Spec.FailureDomains, target)
	if fd != nil {
		v.Target.Server = fd.Server
		v.Target.Datastore = fd.Topology.Datastore
	}

	if capacity, ok := plannedCapacity(pv, pvc); ok {
		v.Target.Capacity = &capacity
	} else {
		AddBlocker(&v, "VolumeSizeUnknown", fmt.Sprintf("neither PV %s capacity nor the PVC storage request is set", pv.Name))
	}
	resolveDataMigrationMethod(&v, m.Spec.Storage, pv)
	resolveTargetStorageClass(&v, m.Spec.Storage, pvc, classes, fd)
	return v
}

// checkSourceEligibility blocks bound volumes that inventory recognizes but
// whose migration has not been verified, keeping them visible in the plan.
func checkSourceEligibility(v *migrationv1alpha1.StorageWorkloadMigrationVolume, pv *corev1.PersistentVolume, pvc *corev1.PersistentVolumeClaim) {
	if owner := ephemeralVolumeOwner(pvc); owner != nil {
		AddBlocker(v, "EphemeralVolumeUnsupported", fmt.Sprintf("PVC is a generic ephemeral volume of Pod %s; it is deleted and recreated with the Pod and cannot be migrated", owner.Name))
	}
	if isLegacyVSphereVolume(pv) {
		AddBlocker(v, "InTreeVolumeUnsupported", "in-tree and CSI-migrated vSphere volumes cannot be migrated: remounting them with both vCenters configured has not been verified")
	}
	if requiresFileVolume(pv, pvc) {
		AddBlocker(v, "FileVolumeUnsupported", "file volumes and ReadWriteMany or ReadOnlyMany access modes cannot be migrated: target file volume provisioning has not been verified")
	}
}

// requiresFileVolume reports whether the volume is a vSAN file volume or uses
// an access mode that vSphere CSI provisions only with file volumes.
func requiresFileVolume(pv *corev1.PersistentVolume, pvc *corev1.PersistentVolumeClaim) bool {
	if pv.Spec.CSI != nil && strings.HasPrefix(pv.Spec.CSI.VolumeHandle, fileVolumePrefix) {
		return true
	}
	for _, mode := range slices.Concat(pv.Spec.AccessModes, pvc.Spec.AccessModes) {
		if mode != corev1.ReadWriteOnce && mode != corev1.ReadWriteOncePod {
			return true
		}
	}
	return false
}

// plannedCapacity returns the target size: the larger of the PV capacity and
// the PVC storage request. It reports false when neither is set.
func plannedCapacity(pv *corev1.PersistentVolume, pvc *corev1.PersistentVolumeClaim) (resource.Quantity, bool) {
	capacity := pv.Spec.Capacity[corev1.ResourceStorage]
	request := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if request.Cmp(capacity) > 0 {
		capacity = request
	}
	return capacity.DeepCopy(), !capacity.IsZero()
}

// resolveDataMigrationMethod selects the concrete mover for the configured
// strategy and checks, without side effects, that it can copy pv. The initial
// build resolves both Auto and Rsync to Rsync.
func resolveDataMigrationMethod(v *migrationv1alpha1.StorageWorkloadMigrationVolume, storage *migrationv1alpha1.StorageMigrationSpec, pv *corev1.PersistentVolume) {
	strategy := migrationv1alpha1.VolumeDataMigrationStrategyAuto
	if storage != nil && storage.DataMigrationStrategy != "" {
		strategy = storage.DataMigrationStrategy
	}
	switch strategy {
	case migrationv1alpha1.VolumeDataMigrationStrategyAuto, migrationv1alpha1.VolumeDataMigrationStrategyRsync:
		v.DataMigrationMethod = migrationv1alpha1.StorageDataMigrationMethodRsync
	default:
		AddBlocker(v, "DataMigrationStrategyUnsupported", fmt.Sprintf("data migration strategy %s is not supported", strategy))
		return
	}
	if pv.Spec.VolumeMode != nil && *pv.Spec.VolumeMode == corev1.PersistentVolumeBlock {
		AddBlocker(v, "RawBlockUnsupported", "the Rsync mover copies only Filesystem volumes; raw block volumes cannot be migrated")
	}
}

// resolveTargetStorageClass records the effective target StorageClass, which
// is the mapped target when spec.storage.storageClassMapping has an entry for
// the PVC's class and the PVC's class otherwise, and blocks the volume unless
// that class can provision it in the target failure domain fd. A restricted
// source class is therefore allowed only with a suitable mapping. The target
// datastore URL and policy compatibility need vCenter and are checked later.
func resolveTargetStorageClass(v *migrationv1alpha1.StorageWorkloadMigrationVolume, storage *migrationv1alpha1.StorageMigrationSpec, pvc *corev1.PersistentVolumeClaim, classes map[string]*storagev1.StorageClass, fd *configv1.VSpherePlatformFailureDomainSpec) {
	source := ptr.Deref(pvc.Spec.StorageClassName, "")
	if source == "" {
		AddBlocker(v, "StaticVolumeUnsupported", "PVC must reference a StorageClass")
		return
	}
	name, mapped := mappedStorageClass(storage, source)
	sc := classes[name]
	if sc == nil {
		if mapped {
			AddBlocker(v, "TargetStorageClassMissing", fmt.Sprintf("target StorageClass %s for source StorageClass %s does not exist", name, source))
		} else {
			AddBlocker(v, "StaticVolumeUnsupported", "PVC must reference an existing StorageClass")
		}
		return
	}
	v.Target.StorageClass = &migrationv1alpha1.MigrationObjectReference{Name: sc.Name, UID: sc.UID}
	policy, _ := Parameter(sc, "storagepolicyname")
	v.Target.StoragePolicyName = policy

	class, remedy := "StorageClass "+sc.Name, "; map it to a suitable target StorageClass in spec.storage.storageClassMapping"
	if mapped {
		class, remedy = fmt.Sprintf("target StorageClass %s (mapped from %s)", sc.Name, source), ""
	}
	if sc.Provisioner != Driver {
		AddBlocker(v, "TargetProvisionerUnsupported", fmt.Sprintf("%s must use provisioner %s%s", class, Driver, remedy))
	}
	if sc.VolumeBindingMode == nil || *sc.VolumeBindingMode != storagev1.VolumeBindingWaitForFirstConsumer {
		AddBlocker(v, "ImmediateBindingUnsupported", fmt.Sprintf("%s must use WaitForFirstConsumer%s", class, remedy))
	}
	if fd != nil && !allowsFailureDomain(sc, fd) {
		AddBlocker(v, "StorageClassPinnedToSource", fmt.Sprintf("%s allowedTopologies exclude target failure domain %s%s", class, fd.Name, remedy))
	}
	if sc.ReclaimPolicy == nil || *sc.ReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		AddBlocker(v, "ReclaimPolicyNotRetain", fmt.Sprintf("%s must use reclaimPolicy Retain so a lost target claim does not delete the disk%s", class, remedy))
	}
	if policy == "" {
		AddBlocker(v, "StoragePolicyMissing", fmt.Sprintf("%s must specify storagepolicyname%s", class, remedy))
	}
}

// mappedStorageClass returns the mapped target for source, if any.
func mappedStorageClass(storage *migrationv1alpha1.StorageMigrationSpec, source string) (string, bool) {
	if storage != nil {
		for _, mapping := range storage.StorageClassMapping {
			if mapping.Source == source {
				return mapping.Target, true
			}
		}
	}
	return source, false
}

// allowsFailureDomain reports whether the class's allowedTopologies admit fd.
// Empty terms and terms with unrecognized keys conservatively admit nothing.
func allowsFailureDomain(sc *storagev1.StorageClass, fd *configv1.VSpherePlatformFailureDomainSpec) bool {
	if len(sc.AllowedTopologies) == 0 {
		return true
	}
	return slices.ContainsFunc(sc.AllowedTopologies, func(term corev1.TopologySelectorTerm) bool {
		if len(term.MatchLabelExpressions) == 0 {
			return false
		}
		for _, req := range term.MatchLabelExpressions {
			value, ok := topologyValue(req.Key, fd.Region, fd.Zone)
			if !ok || !slices.Contains(req.Values, value) {
				return false
			}
		}
		return true
	})
}

func checkPodTopology(plan *Plan, pods []corev1.Pod) {
	for _, pod := range pods {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		nsPlan := plan.NamespaceMigrationPlanInstances[pod.Namespace]
		if nsPlan == nil {
			continue
		}
		indices := PodVolumes(&pod, nsPlan.Volumes)
		targets := map[string]bool{}
		for _, i := range indices {
			if fd := nsPlan.Volumes[i].TargetFailureDomain; fd != "" {
				targets[fd] = true
			}
		}
		if len(targets) > 1 {
			for _, i := range indices {
				AddBlocker(&nsPlan.Volumes[i], "IncompatiblePodTopology", fmt.Sprintf("Pod %s mounts PVCs resolving to different target failure domains", pod.Name))
			}
		}
	}
}
