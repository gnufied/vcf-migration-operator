package storage

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	migrationv1alpha1 "github.com/openshift/vcf-migration-operator/api/v1alpha1"
	"github.com/openshift/vcf-migration-operator/internal/storageplan"
	"github.com/openshift/vcf-migration-operator/internal/util"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// TargetReader reads target vCenter state for read-only storage planning checks.
type TargetReader interface {
	// GetDatastore returns the identity, URL, and free space of fd's datastore.
	GetDatastore(ctx context.Context, fd *configv1.VSpherePlatformFailureDomainSpec) (vsphere.DatastoreInfo, error)
	// IsPolicyCompatible reports whether policy exists in fd's vCenter and is
	// compatible with fd's datastore. A missing policy is not an error.
	IsPolicyCompatible(ctx context.Context, fd *configv1.VSpherePlatformFailureDomainSpec, policy string) (bool, error)
}

// checkTargetDatastores checks planned volumes against their target datastores:
// a datastoreurl on the effective target StorageClass must name the planned
// datastore, a non-default target policy must be compatible with it, and the
// planned sizes of all volumes on one datastore, across namespaces and failure
// domains, must fit in its current free space. The capacity check is a
// read-only snapshot, not a reservation. Read failures are returned as errors
// rather than blockers so an inconclusive check never passes.
func (s *StorageController) checkTargetDatastores(ctx context.Context, in storageplan.Input, plan *storageplan.Plan) error {
	ctx, cancel := context.WithTimeout(ctx, policyCheckTimeout)
	defer cancel()
	reader := s.TargetReader
	if reader == nil {
		reader = newVSphereTargetReader(s)
		defer func() {
			// Log out on a fresh bounded context, as preflight does, so cached
			// session handles are released even when ctx has expired.
			logoutCtx, logoutCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer logoutCancel()
			vsphere.ClearSessions(logoutCtx)
		}()
	}

	classes := map[string]*storagev1.StorageClass{}
	for i := range in.StorageClasses {
		classes[in.StorageClasses[i].Name] = &in.StorageClasses[i]
	}
	defaultPolicy := ""
	if in.Infrastructure != nil && in.Infrastructure.Status.InfrastructureName != "" {
		defaultPolicy = "openshift-storage-policy-" + in.Infrastructure.Status.InfrastructureName
	}

	demands := datastoreDemands{}
	for _, namespace := range plannedNamespaces(plan) {
		volumes := plan.NamespaceMigrationPlanInstances[namespace].Volumes
		for i := range volumes {
			v := &volumes[i]
			fd := util.FindFailureDomainByName(s.migration.Spec.FailureDomains, v.TargetFailureDomain)
			if fd == nil || v.Target == nil {
				continue
			}
			ds, err := reader.GetDatastore(ctx, fd)
			if err != nil {
				return fmt.Errorf("reading target datastore %s on %s: %w", fd.Topology.Datastore, fd.Server, err)
			}
			checkDatastoreURL(v, fd, ds, classes)
			if err := checkTargetPolicy(ctx, reader, v, fd, defaultPolicy); err != nil {
				return err
			}
			demands.add(ds, fd, v.Target.Capacity)
		}
	}
	plan.Blockers = append(plan.Blockers, demands.blockers()...)
	return nil
}

// checkDatastoreURL blocks a volume whose effective target class pins
// provisioning to a datastore other than the planned one.
func checkDatastoreURL(v *migrationv1alpha1.StorageWorkloadMigrationVolume, fd *configv1.VSpherePlatformFailureDomainSpec, ds vsphere.DatastoreInfo, classes map[string]*storagev1.StorageClass) {
	if v.Target.StorageClass == nil {
		return
	}
	sc := classes[v.Target.StorageClass.Name]
	if sc == nil {
		return
	}
	url, pinned := storageplan.Parameter(sc, "datastoreurl")
	if !pinned || strings.TrimSuffix(url, "/") == strings.TrimSuffix(ds.URL, "/") {
		return
	}
	storageplan.AddBlocker(v, "StorageClassPinnedToSource", fmt.Sprintf("StorageClass %s datastoreurl %s does not match target datastore %s (%s)", sc.Name, url, fd.Topology.Datastore, ds.URL))
}

// checkTargetPolicy checks the effective target class's policy with PBM. The
// operator-created default policy is created in the target vCenter only after
// it is added to the cluster, so its verification is deferred to target
// preparation.
func checkTargetPolicy(ctx context.Context, reader TargetReader, v *migrationv1alpha1.StorageWorkloadMigrationVolume, fd *configv1.VSpherePlatformFailureDomainSpec, defaultPolicy string) error {
	policy := v.Target.StoragePolicyName
	if policy == "" || policy == defaultPolicy {
		return nil
	}
	compatible, err := reader.IsPolicyCompatible(ctx, fd, policy)
	if err != nil {
		return err
	}
	if !compatible {
		storageplan.AddBlocker(v, "StoragePolicyMissing", fmt.Sprintf("policy %s is missing or incompatible with target datastore %s on %s", policy, fd.Topology.Datastore, fd.Server))
	}
	return nil
}

// plannedNamespaces returns the plan's namespaces in sorted order.
func plannedNamespaces(plan *storageplan.Plan) []string {
	namespaceNames := make([]string, 0, len(plan.NamespaceMigrationPlanInstances))
	for ns := range plan.NamespaceMigrationPlanInstances {
		namespaceNames = append(namespaceNames, ns)
	}
	sort.Strings(namespaceNames)
	return namespaceNames
}

// datastoreIdentity identifies a datastore across vCenters. Failure domains
// that name the same datastore share an identity; datastores with the same
// name in different vCenters do not.
type datastoreIdentity struct {
	vcenter string
	id      string
}

// datastoreDemand aggregates the planned target sizes on one datastore.
type datastoreDemand struct {
	freeSpace int64
	total     resource.Quantity
	volumes   int
	locations []string
}

// datastoreDemands aggregates planned target sizes per datastore.
type datastoreDemands map[datastoreIdentity]*datastoreDemand

// add counts a volume of the given planned size on ds.
func (d datastoreDemands) add(ds vsphere.DatastoreInfo, fd *configv1.VSpherePlatformFailureDomainSpec, size *resource.Quantity) {
	key := datastoreIdentity{vcenter: ds.VCenter, id: ds.ID}
	demand := d[key]
	if demand == nil {
		demand = &datastoreDemand{freeSpace: ds.FreeSpace}
		d[key] = demand
	}
	// Failure domains sharing a datastore read it separately; keep the
	// smallest observation.
	demand.freeSpace = min(demand.freeSpace, ds.FreeSpace)
	demand.volumes++
	if size != nil {
		demand.total.Add(*size)
	}
	location := fmt.Sprintf("%s on %s", fd.Topology.Datastore, fd.Server)
	if !slices.Contains(demand.locations, location) {
		demand.locations = append(demand.locations, location)
	}
}

// blockers reports every datastore whose planned total exceeds its free space.
func (d datastoreDemands) blockers() []migrationv1alpha1.StorageWorkloadMigrationBlocker {
	var blockers []migrationv1alpha1.StorageWorkloadMigrationBlocker
	for _, demand := range d {
		free := resource.NewQuantity(demand.freeSpace, resource.BinarySI)
		if demand.total.Cmp(*free) <= 0 {
			continue
		}
		sort.Strings(demand.locations)
		total := resource.NewQuantity(demand.total.Value(), resource.BinarySI)
		message := fmt.Sprintf("target datastore %s needs %s for %d volumes but has %s free", strings.Join(demand.locations, ", "), total, demand.volumes, free)
		blockers = append(blockers, migrationv1alpha1.StorageWorkloadMigrationBlocker{
			Reason:  "InsufficientDatastoreCapacity",
			Message: util.TruncateToBytes(message, maxStorageBlockerMessageBytes),
		})
	}
	sort.Slice(blockers, func(i, j int) bool { return blockers[i].Message < blockers[j].Message })
	return blockers
}

// profileKey identifies a storage policy on a target vCenter.
type profileKey struct {
	server string
	policy string
}

// policyResultKey identifies a storage policy checked against one target datastore.
type policyResultKey struct {
	profileKey
	datacenter string
	datastore  string
}

// datastoreLocation identifies a datastore path in a target vCenter datacenter.
type datastoreLocation struct {
	server     string
	datacenter string
	datastore  string
}

// vsphereTargetReader reads target vCenters for one planning pass. It caches
// credentials, policy profile IDs, policy results, and datastores so volumes
// sharing a policy and failure domain are checked once.
type vsphereTargetReader struct {
	controller *StorageController
	creds      map[string]credentials
	profiles   map[profileKey]string
	results    map[policyResultKey]bool
	datastores map[datastoreLocation]vsphere.DatastoreInfo
}

var _ TargetReader = (*vsphereTargetReader)(nil)

// newVSphereTargetReader returns a vsphereTargetReader with empty caches.
func newVSphereTargetReader(s *StorageController) *vsphereTargetReader {
	return &vsphereTargetReader{
		controller: s,
		creds:      map[string]credentials{},
		profiles:   map[profileKey]string{},
		results:    map[policyResultKey]bool{},
		datastores: map[datastoreLocation]vsphere.DatastoreInfo{},
	}
}

// GetDatastore returns the identity, URL, and free space of fd's datastore.
func (c *vsphereTargetReader) GetDatastore(ctx context.Context, fd *configv1.VSpherePlatformFailureDomainSpec) (vsphere.DatastoreInfo, error) {
	key := datastoreLocation{server: fd.Server, datacenter: fd.Topology.Datacenter, datastore: fd.Topology.Datastore}
	if info, ok := c.datastores[key]; ok {
		return info, nil
	}
	session, err := c.session(ctx, fd)
	if err != nil {
		return vsphere.DatastoreInfo{}, err
	}
	info, err := vsphere.GetDatastoreInfo(ctx, session, fd.Topology.Datastore)
	if err != nil {
		return vsphere.DatastoreInfo{}, err
	}
	c.datastores[key] = info
	return info, nil
}

// IsPolicyCompatible reports whether policy exists in fd's vCenter and matches fd's datastore.
func (c *vsphereTargetReader) IsPolicyCompatible(ctx context.Context, fd *configv1.VSpherePlatformFailureDomainSpec, policy string) (bool, error) {
	key := policyResultKey{
		profileKey: profileKey{server: fd.Server, policy: policy},
		datacenter: fd.Topology.Datacenter,
		datastore:  fd.Topology.Datastore,
	}
	if compatible, ok := c.results[key]; ok {
		return compatible, nil
	}

	session, err := c.session(ctx, fd)
	if err != nil {
		return false, err
	}
	profile, err := c.profileID(ctx, session, key.profileKey)
	if err != nil {
		return false, err
	}
	compatible := false
	if profile != "" {
		compatible, err = vsphere.IsDatastoreCompatible(ctx, session, profile, fd.Topology.Datastore)
		if err != nil {
			return false, err
		}
	}
	c.results[key] = compatible
	return compatible, nil
}

// session returns a cached session for fd's vCenter and datacenter, resolving
// credentials once per server.
func (c *vsphereTargetReader) session(ctx context.Context, fd *configv1.VSpherePlatformFailureDomainSpec) (*vsphere.Session, error) {
	creds, ok := c.creds[fd.Server]
	if !ok {
		username, password, err := util.GetTargetCredentials(ctx, c.controller.KubeClient, c.controller.migration, fd.Server)
		if err != nil {
			return nil, err
		}
		creds = credentials{username: username, password: password}
		c.creds[fd.Server] = creds
	}
	session, err := util.GetVSphereSession(ctx, fd.Server, fd.Topology.Datacenter, creds.username, creds.password)
	if err != nil {
		return nil, fmt.Errorf("connecting to target vCenter %s for storage planning checks: %w", fd.Server, err)
	}
	return session, nil
}

// profileID returns the policy's profile ID, or "" when the policy does not exist.
func (c *vsphereTargetReader) profileID(ctx context.Context, s *vsphere.Session, key profileKey) (string, error) {
	if profile, ok := c.profiles[key]; ok {
		return profile, nil
	}
	profile, err := vsphere.GetProfileIDByName(ctx, s, key.policy)
	if err != nil {
		return "", err
	}
	c.profiles[key] = profile
	return profile, nil
}
