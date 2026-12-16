package storage

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/vcf-migration-operator/internal/openshift"
	"github.com/openshift/vcf-migration-operator/internal/vsphere"
)

// CheckSourceTopology checks the source domains with the credentials CSI
// actually uses. The CSI Operator selects openshift-region and openshift-zone
// from Infrastructure once it contains multiple failure domains, even if the
// current single-vCenter configuration does not set any topology categories.
func (s *StorageController) CheckSourceTopology(ctx context.Context, infra *configv1.Infrastructure) error {
	var sources []configv1.VSpherePlatformFailureDomainSpec
	if platform := infra.Spec.PlatformSpec.VSphere; platform != nil {
		for _, fd := range platform.FailureDomains {
			if !slices.ContainsFunc(s.migration.Spec.FailureDomains, func(target configv1.VSpherePlatformFailureDomainSpec) bool {
				return target.Server == fd.Server && target.Name == fd.Name
			}) {
				sources = append(sources, fd)
			}
		}
	}
	if len(sources) == 0 {
		return fmt.Errorf("no source vSphere failure domain in Infrastructure/cluster; configure spec.platformSpec.vsphere.failureDomains before migrating")
	}
	if s.SourceTopologyCheck != nil {
		return s.SourceTopologyCheck(ctx, sources)
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	secret, err := s.KubeClient.CoreV1().Secrets(openshift.CSIDriverNamespace).Get(ctx, openshift.VSphereCSIConfigSecretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading rendered vSphere CSI credentials: %w", err)
	}
	config, err := openshift.ParseVSphereCSIConfig(secret.Data["cloud.conf"])
	if err != nil {
		return err
	}
	for _, fd := range sources {
		if fd.Topology.Datacenter == "" || fd.Topology.ComputeCluster == "" || fd.Region == "" || fd.Zone == "" {
			return fmt.Errorf("source failure domain %q on vCenter %q must declare a datacenter, compute cluster, region, and zone in Infrastructure/cluster", fd.Name, fd.Server)
		}
		vc := config.VirtualCenter[fd.Server]
		if vc == nil || vc.User == "" || vc.Password == "" {
			return fmt.Errorf("no credentials for source vCenter %q in the rendered vSphere CSI configuration", fd.Server)
		}
		params := vsphere.Params{
			Server:     fd.Server,
			Datacenter: fd.Topology.Datacenter,
			Username:   vc.User,
			Password:   vc.Password,
			Insecure:   true,
		}
		if vc.Port != "" {
			params.Server = net.JoinHostPort(strings.Trim(fd.Server, "[]"), vc.Port)
		}
		if err := checkSourceFailureDomain(ctx, params, fd); err != nil {
			return fmt.Errorf("checking source failure domain %q on vCenter %q: %w", fd.Name, fd.Server, err)
		}
	}
	return nil
}

func checkSourceFailureDomain(ctx context.Context, params vsphere.Params, fd configv1.VSpherePlatformFailureDomainSpec) error {
	session, err := vsphere.NewSession(ctx, params)
	if err != nil {
		return fmt.Errorf("opening vSphere session with CSI credentials: %w", err)
	}
	defer func() {
		logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		session.Close(logoutCtx)
	}()
	if err := session.CheckClusterTopology(ctx, fd.Topology.ComputeCluster, fd.Region, fd.Zone); err != nil {
		return fmt.Errorf("verifying CSI can read %s=%q for datacenter %q and %s=%q for compute cluster %q: %w",
			vsphere.TagCategoryRegion, fd.Region, fd.Topology.Datacenter, vsphere.TagCategoryZone, fd.Zone, fd.Topology.ComputeCluster, err)
	}
	return nil
}
