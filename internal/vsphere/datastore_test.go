package vsphere

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
)

func TestGetDatastoreInfo(t *testing.T) {
	simulator.Test(func(ctx context.Context, c *vim25.Client) {
		s := newTestSession(ctx, t, c)
		ds, err := s.Finder.DefaultDatastore(ctx)
		if err != nil {
			t.Fatalf("DefaultDatastore: %v", err)
		}
		var props mo.Datastore
		if err := ds.Properties(ctx, ds.Reference(), []string{"summary"}, &props); err != nil {
			t.Fatalf("Properties: %v", err)
		}

		got, err := GetDatastoreInfo(ctx, s, ds.InventoryPath)
		if err != nil {
			t.Fatalf("GetDatastoreInfo: %v", err)
		}
		want := DatastoreInfo{
			VCenter:   c.ServiceContent.About.InstanceUuid,
			ID:        ds.Reference().Value,
			URL:       props.Summary.Url,
			FreeSpace: props.Summary.FreeSpace,
		}
		if got != want || got.VCenter == "" || got.FreeSpace <= 0 {
			t.Fatalf("GetDatastoreInfo = %+v, want %+v", got, want)
		}

		if _, err := GetDatastoreInfo(ctx, s, "missing-datastore"); err == nil {
			t.Fatal("GetDatastoreInfo: missing datastore accepted")
		}
	})
}
