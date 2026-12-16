package vsphere

import (
	"context"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
)

func TestCheckClusterTopologyWithUnreadableTags(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		s := logoutTagSession(ctx, t, c)
		cluster, err := s.Finder.DefaultClusterComputeResource(ctx)
		if err != nil {
			t.Fatal(err)
		}
		err = s.CheckClusterTopology(ctx, cluster.InventoryPath, "source-region", "source-zone")
		if err == nil || !strings.Contains(err.Error(), "reading tags on HostSystem") {
			t.Fatalf("CheckClusterTopology with unauthorized tag reads: %v", err)
		}
	})
}
