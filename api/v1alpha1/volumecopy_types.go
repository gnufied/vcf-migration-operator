/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// VolumeCopySpec identifies the source volume and planned target. It is immutable.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type VolumeCopySpec struct {
	// StorageWorkloadMigrationRef identifies the namespace plan in the same namespace.
	// +required
	StorageWorkloadMigrationRef MigrationObjectReference `json:"storageWorkloadMigrationRef"`

	// SourcePVC identifies the planned source PVC in the same namespace.
	// +required
	SourcePVC MigrationObjectReference `json:"sourcePVC"`

	// SourcePV identifies the planned source PV and its backend volume.
	// +required
	// +kubebuilder:validation:XValidation:rule="has(self.volumeHandle)",message="sourcePV must have a volume handle"
	SourcePV StorageWorkloadMigrationSourcePV `json:"sourcePV"`

	// TargetFailureDomain is the target failure domain resolved by planning.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	TargetFailureDomain string `json:"targetFailureDomain"`

	// TargetStorageClassName is the target StorageClass resolved by planning.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	TargetStorageClassName string `json:"targetStorageClassName"`

	// Method is the concrete mover resolved by planning.
	// +required
	Method StorageDataMigrationMethod `json:"method"`
}

const (
	// VolumeCopyConditionTargetReady reports whether the bound target and its placement have been verified.
	VolumeCopyConditionTargetReady = "TargetReady"
	// VolumeCopyConditionPreCopySucceeded reports the result of the online seed copy.
	VolumeCopyConditionPreCopySucceeded = "PreCopySucceeded"
)

// VolumeCopyTarget records the verified target binding and its observed placement.
type VolumeCopyTarget struct {
	// PVC identifies the target claim in the same namespace as the copy.
	// +required
	PVC MigrationObjectReference `json:"pvc"`

	// PV identifies the bound target volume.
	// +required
	PV MigrationObjectReference `json:"pv"`

	// VolumeHandle is the verified CSI handle of the bound target volume.
	// +required
	// +kubebuilder:validation:MinLength=1
	VolumeHandle string `json:"volumeHandle"`

	// Placement records where the target was verified.
	// +required
	Placement VolumeCopyTargetPlacement `json:"placement"`
}

// VolumeCopyTargetPlacement describes the verified location of the target.
type VolumeCopyTargetPlacement struct {
	// FailureDomain is the observed target failure domain.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	FailureDomain string `json:"failureDomain"`

	// Server is the vCenter where the target volume was verified.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Server string `json:"server"`

	// Datastore is the datastore where the target volume was verified.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Datastore string `json:"datastore"`
}

// VolumeCopyRsyncExecState identifies the recorded disposition of an rsync pass.
// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Skipped;Failed
type VolumeCopyRsyncExecState string

const (
	// VolumeCopyRsyncExecPending indicates pass intent is recorded before the transfer starts.
	VolumeCopyRsyncExecPending VolumeCopyRsyncExecState = "Pending"
	// VolumeCopyRsyncExecRunning indicates the transfer is in progress.
	VolumeCopyRsyncExecRunning VolumeCopyRsyncExecState = "Running"
	// VolumeCopyRsyncExecSucceeded indicates the recorded transfer completed successfully.
	VolumeCopyRsyncExecSucceeded VolumeCopyRsyncExecState = "Succeeded"
	// VolumeCopyRsyncExecSkipped indicates the seed copy was intentionally omitted.
	VolumeCopyRsyncExecSkipped VolumeCopyRsyncExecState = "Skipped"
	// VolumeCopyRsyncExecFailed indicates the pass did not complete successfully.
	VolumeCopyRsyncExecFailed VolumeCopyRsyncExecState = "Failed"
)

// VolumeCopyRsyncExec is a checkpoint for one rsync pass against the immutable source in spec.
type VolumeCopyRsyncExec struct {
	// ID identifies this pass within the VolumeCopy.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ID string `json:"id"`

	// State is the recorded disposition. Conditions explain failures and skips.
	// +required
	State VolumeCopyRsyncExecState `json:"state"`

	// Target is the verified target recorded for this pass.
	// +required
	Target VolumeCopyTarget `json:"target"`

	// SenderPod identifies the sender Pod created for this pass.
	// +optional
	SenderPod *MigrationObjectReference `json:"senderPod,omitempty"`

	// ReceiverPod identifies the receiver Pod created for this pass.
	// +optional
	ReceiverPod *MigrationObjectReference `json:"receiverPod,omitempty"`

	// Service identifies the transfer Service created for this pass.
	// +optional
	Service *MigrationObjectReference `json:"service,omitempty"`

	// AuthSecret identifies the Secret created for this pass without storing credentials in status.
	// +optional
	AuthSecret *MigrationObjectReference `json:"authSecret,omitempty"`
}

// VolumeCopyRsyncStatus contains the rsync checkpoints.
type VolumeCopyRsyncStatus struct {
	// RsyncExec records the current or most recent rsync pass, including an intentional skip.
	// +optional
	RsyncExec *VolumeCopyRsyncExec `json:"rsyncExec,omitempty"`

	// LastSuccessfulExec preserves the most recent successful rsync execution across retries.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self.state == 'Succeeded'",message="lastSuccessfulExec must have succeeded"
	LastSuccessfulExec *VolumeCopyRsyncExec `json:"lastSuccessfulExec,omitempty"`
}

// VolumeCopyStatus contains operator-owned target and copy progress.
type VolumeCopyStatus struct {
	// Target records the verified target volume once its binding and placement have been checked.
	// +optional
	Target *VolumeCopyTarget `json:"target,omitempty"`

	// Rsync contains progress for the Rsync mover.
	// +optional
	Rsync *VolumeCopyRsyncStatus `json:"rsync,omitempty"`

	// Conditions reports target readiness and the seed copy result.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=volumecopies,scope=Namespaced,categories=migration
// +kubebuilder:printcolumn:name="Source PVC",type=string,JSONPath=`.spec.sourcePVC.name`
// +kubebuilder:printcolumn:name="Method",type=string,JSONPath=`.spec.method`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// VolumeCopy tracks the target and copy progress for one PVC.
type VolumeCopy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec identifies the source volume and planned target.
	// +required
	Spec VolumeCopySpec `json:"spec"`

	// Status contains operator-owned target and copy progress.
	// +optional
	Status VolumeCopyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VolumeCopyList contains VolumeCopy objects.
type VolumeCopyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items contains the VolumeCopy objects.
	// +required
	Items []VolumeCopy `json:"items"`
}
