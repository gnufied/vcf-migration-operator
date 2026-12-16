package openshift

import (
	"bytes"
	"fmt"

	"gopkg.in/gcfg.v1"
)

const (
	// CSIDriverNamespace is where OpenShift runs the vSphere CSI driver.
	CSIDriverNamespace = "openshift-cluster-csi-drivers"
	// VSphereCSIConfigSecretName is the rendered vSphere CSI configuration Secret.
	VSphereCSIConfigSecretName = "vsphere-csi-config-secret"
)

// VSphereCSIConfig holds the vCenter logins from the rendered CSI configuration.
type VSphereCSIConfig struct {
	VirtualCenter map[string]*struct {
		User, Password, Port string
	}
}

// ParseVSphereCSIConfig reads the vCenter logins from cloud.conf.
func ParseVSphereCSIConfig(data []byte) (VSphereCSIConfig, error) {
	var config VSphereCSIConfig
	// Ignore unrelated fields. Parser errors are unsafe to report because
	// the configuration contains credentials.
	if err := gcfg.FatalOnly(gcfg.ReadInto(&config, bytes.NewReader(data))); err != nil {
		return VSphereCSIConfig{}, fmt.Errorf("invalid rendered vSphere CSI configuration")
	}
	return config, nil
}
