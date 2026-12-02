package vsphere

import (
	"context"
	"fmt"

	"github.com/vmware/govmomi/vim25/mo"
)

// DatastoreInfo identifies a datastore and reports its current free space.
type DatastoreInfo struct {
	// VCenter identifies the vCenter instance that owns the datastore: its
	// instance UUID, or the session's server when the UUID is unavailable.
	VCenter string
	// ID is the datastore managed object reference value, unique within VCenter.
	ID string
	// URL is the datastore URL, the value used by the vSphere CSI datastoreurl
	// StorageClass parameter.
	URL string
	// FreeSpace is the current free space in bytes.
	FreeSpace int64
}

// GetDatastoreInfo reads the identity, URL, and free space of the datastore at path.
func GetDatastoreInfo(ctx context.Context, s *Session, path string) (DatastoreInfo, error) {
	ds, err := s.Finder.Datastore(ctx, path)
	if err != nil {
		return DatastoreInfo{}, fmt.Errorf("finding datastore %s: %w", path, err)
	}
	var props mo.Datastore
	if err := ds.Properties(ctx, ds.Reference(), []string{"summary"}, &props); err != nil {
		return DatastoreInfo{}, fmt.Errorf("reading datastore %s summary: %w", path, err)
	}
	vcenter := s.Client.ServiceContent.About.InstanceUuid
	if vcenter == "" {
		vcenter = s.Client.URL().Host
	}
	return DatastoreInfo{
		VCenter:   vcenter,
		ID:        ds.Reference().Value,
		URL:       props.Summary.Url,
		FreeSpace: props.Summary.FreeSpace,
	}, nil
}
