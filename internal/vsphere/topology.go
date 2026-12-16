package vsphere

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

// CheckClusterTopology verifies that each host in a compute cluster resolves
// to the expected OpenShift region and zone using CSI's inventory lookup order.
func (s *Session) CheckClusterTopology(ctx context.Context, clusterPath, region, zone string) error {
	datacenter, err := s.Finder.Datacenter(ctx, s.Datacenter)
	if err != nil {
		return fmt.Errorf("finding datacenter %q: %w", s.Datacenter, err)
	}
	cluster, err := s.Finder.ClusterComputeResource(ctx, clusterPath)
	if err != nil {
		return fmt.Errorf("finding compute cluster %q: %w", clusterPath, err)
	}
	if !strings.HasPrefix(cluster.InventoryPath, datacenter.InventoryPath+"/host/") {
		return fmt.Errorf("compute cluster %q is outside declared datacenter %q", cluster.InventoryPath, datacenter.InventoryPath)
	}
	hosts, err := cluster.Hosts(ctx)
	if err != nil {
		return fmt.Errorf("listing hosts in compute cluster %q: %w", clusterPath, err)
	}
	if len(hosts) == 0 {
		return fmt.Errorf("compute cluster %q has no visible hosts", clusterPath)
	}

	// Hosts share most of their inventory ancestors. Read each object's tags
	// once per check, and start fresh on the next reconcile.
	observed := make(map[types.ManagedObjectReference]map[string]string)
	for _, host := range hosts {
		ancestors, err := mo.Ancestors(ctx, s.Client.Client, s.Client.ServiceContent.PropertyCollector, host.Reference())
		if err != nil {
			return fmt.Errorf("reading inventory for host %q: %w", host.Name(), err)
		}
		resolved := make(map[string]string, 2)
		// CSI starts at the ESXi host, walks toward the root, and stops
		// as soon as it has both categories. A higher ancestor visited
		// during that search can replace a value found lower down.
		for _, ancestor := range slices.Backward(ancestors) {
			tags, found := observed[ancestor.Self]
			if !found {
				tags, err = s.readTopologyTags(ctx, ancestor)
				if err != nil {
					return fmt.Errorf("reading CSI topology for host %q: %w", host.Name(), err)
				}
				observed[ancestor.Self] = tags
			}
			for category, value := range tags {
				resolved[category] = value
			}
			if len(resolved) == 2 {
				break
			}
		}
		for _, expected := range []struct{ category, value string }{{TagCategoryRegion, region}, {TagCategoryZone, zone}} {
			value := resolved[expected.category]
			if value == "" {
				return fmt.Errorf("no visible tag in category %q for host %q", expected.category, host.Name())
			}
			if value != expected.value {
				return fmt.Errorf("host %q resolves category %q to %q, expected %q", host.Name(), expected.category, value, expected.value)
			}
		}
	}
	return nil
}

func (s *Session) readTopologyTags(ctx context.Context, obj mo.ManagedEntity) (map[string]string, error) {
	tags, err := s.TagManager.GetAttachedTags(ctx, obj)
	if err != nil {
		return nil, fmt.Errorf("reading tags on %s %q: %w", obj.Self.Type, obj.Name, err)
	}
	topology := make(map[string]string, 2)
	for _, tag := range tags {
		category, err := s.TagManager.GetCategory(ctx, tag.CategoryID)
		if err != nil {
			return nil, fmt.Errorf("reading category for tag %q on %s %q: %w", tag.Name, obj.Self.Type, obj.Name, err)
		}
		if category.Name != TagCategoryRegion && category.Name != TagCategoryZone {
			continue
		}
		if previous, ok := topology[category.Name]; ok && previous != tag.Name {
			return nil, fmt.Errorf("%s %q has conflicting tags %q and %q in category %q", obj.Self.Type, obj.Name, previous, tag.Name, category.Name)
		}
		topology[category.Name] = tag.Name
	}
	return topology, nil
}
