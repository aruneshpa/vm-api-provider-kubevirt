// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Finalizer holds a KubeVirtMachine until its KubeVirt objects are gone.
	Finalizer = GroupName + "/kubevirtmachine"

	// AnnotationVirtualMachine names the vm-api.io VirtualMachine this object
	// belongs to. Nothing is created until that VirtualMachine's
	// spec.infrastructureRef names this object back.
	AnnotationVirtualMachine = "vm-api.io/virtual-machine"

	// LabelMachine is set on every child object, naming its KubeVirtMachine.
	LabelMachine = GroupName + "/machine"

	// LabelVirtualMachine is set on every child object, naming the vm-api.io
	// VirtualMachine.
	LabelVirtualMachine = "vm-api.io/virtual-machine"

	// AnnotationMachineUID is set on every disk, carrying the owning
	// KubeVirtMachine's UID. A disk that must survive the machine carries no
	// owner reference, so this annotation is how the provider still knows it
	// controls the disk.
	AnnotationMachineUID = GroupName + "/machine-uid"

	// AnnotationSourceFingerprint records what a disk was created from, so a
	// retained disk is re-adopted only by a spec asking for the same thing.
	AnnotationSourceFingerprint = GroupName + "/source-fingerprint"

	// LabelRetainedFrom marks a disk kept after it left the spec or after its
	// machine was deleted.
	LabelRetainedFrom = GroupName + "/retained-from"
)

// +kubebuilder:validation:Enum=VirtualMachineClusterInstancetype;VirtualMachineInstancetype

// InstancetypeKind selects which KubeVirt instancetype kind a name resolves to.
type InstancetypeKind string

const (
	InstancetypeKindCluster    InstancetypeKind = "VirtualMachineClusterInstancetype"
	InstancetypeKindNamespaced InstancetypeKind = "VirtualMachineInstancetype"
)

// +kubebuilder:validation:Enum=VirtualMachineClusterPreference;VirtualMachinePreference

// PreferenceKind selects which KubeVirt preference kind a name resolves to.
type PreferenceKind string

const (
	PreferenceKindCluster    PreferenceKind = "VirtualMachineClusterPreference"
	PreferenceKindNamespaced PreferenceKind = "VirtualMachinePreference"
)

// PreferenceReference names a KubeVirt preference.
type PreferenceReference struct {
	// +optional

	// Kind defaults to VirtualMachineClusterPreference.
	Kind PreferenceKind `json:"kind,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +required

	// Name of the preference.
	Name string `json:"name"`
}

// +kubebuilder:validation:Enum=Always;RerunOnFailure

// RunStrategy is the KubeVirt run strategy used while the machine is on.
type RunStrategy string

const (
	RunStrategyAlways         RunStrategy = "Always"
	RunStrategyRerunOnFailure RunStrategy = "RerunOnFailure"
)

// +kubebuilder:validation:Enum=Masquerade;Bridge

// InterfaceBinding is how a NIC is bound to its network.
type InterfaceBinding string

const (
	InterfaceBindingMasquerade InterfaceBinding = "Masquerade"
	InterfaceBindingBridge     InterfaceBinding = "Bridge"
)

// InterfaceOverride carries KubeVirt-only settings for one portable interface.
type InterfaceOverride struct {
	// +kubebuilder:validation:MinLength=1
	// +required

	// Name is the portable interface name in the VirtualMachine's
	// spec.network.interfaces.
	Name string `json:"name"`

	// +optional

	// Binding overrides the default: Masquerade on the pod network, Bridge on
	// a NetworkAttachmentDefinition.
	Binding InterfaceBinding `json:"binding,omitempty"`

	// +optional

	// Model is the emulated NIC model, for example virtio or e1000e.
	Model string `json:"model,omitempty"`

	// +kubebuilder:validation:Pattern=`^([0-9a-fA-F]{2}[:-]){5}[0-9a-fA-F]{2}$`
	// +optional

	// MACAddress overrides the deterministic MAC the provider generates.
	MACAddress string `json:"macAddress,omitempty"`
}

// +kubebuilder:validation:Enum=NoCloud;ConfigDrive

// CloudInitDataSource is the cloud-init datasource the guest reads.
type CloudInitDataSource string

const (
	CloudInitNoCloud     CloudInitDataSource = "NoCloud"
	CloudInitConfigDrive CloudInitDataSource = "ConfigDrive"
)

// +kubebuilder:validation:Enum=NoCloud;ConfigDrive;QemuGuestAgent

// SSHKeyPropagationMethod is how SSH public keys reach the guest.
type SSHKeyPropagationMethod string

const (
	SSHKeyPropagationNoCloud        SSHKeyPropagationMethod = "NoCloud"
	SSHKeyPropagationConfigDrive    SSHKeyPropagationMethod = "ConfigDrive"
	SSHKeyPropagationQemuGuestAgent SSHKeyPropagationMethod = "QemuGuestAgent"
)

// SSHKeyPropagation selects how sshPublicKeys are injected.
//
// +kubebuilder:validation:XValidation:rule="!has(self.method) || self.method != 'QemuGuestAgent' || (has(self.users) && size(self.users) > 0)",message="QemuGuestAgent propagation requires at least one user"
type SSHKeyPropagation struct {
	// +optional

	// Method defaults to the one matching spec.cloudInitDataSource.
	Method SSHKeyPropagationMethod `json:"method,omitempty"`

	// +optional
	// +listType=set

	// Users receive the keys when Method is QemuGuestAgent.
	Users []string `json:"users,omitempty"`
}

// KubeVirtMachineSpec holds settings that only KubeVirt has. Every field is
// optional, and the controller never writes any of them: the resolved desired
// state is the kubevirt.io VirtualMachine this object owns, which is fully
// inspectable. Portable settings live on the vm-api.io VirtualMachine.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sshKeyPropagation) || !has(self.sshKeyPropagation.method) || self.sshKeyPropagation.method == 'QemuGuestAgent' || self.sshKeyPropagation.method == (has(self.cloudInitDataSource) ? self.cloudInitDataSource : 'NoCloud')",message="sshKeyPropagation.method must match cloudInitDataSource"
type KubeVirtMachineSpec struct {
	// +optional

	// InstancetypeKind is the kind spec.instanceType.name resolves to.
	// Defaults to VirtualMachineClusterInstancetype.
	InstancetypeKind InstancetypeKind `json:"instancetypeKind,omitempty"`

	// +optional

	// Preference names a KubeVirt preference. When omitted, the boot image's
	// DataSource default-preference labels are used, if any.
	Preference *PreferenceReference `json:"preference,omitempty"`

	// +optional

	// RunStrategy is used while the machine is powered on. Defaults to Always.
	RunStrategy RunStrategy `json:"runStrategy,omitempty"`

	// +kubebuilder:validation:Minimum=0
	// +optional

	// TerminationGracePeriodSeconds bounds a TrySoft shutdown before KubeVirt
	// forces it. Defaults to 180.
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// +kubebuilder:validation:Enum=None;LiveMigrate;LiveMigrateIfPossible;External
	// +optional

	// EvictionStrategy is passed through to KubeVirt.
	EvictionStrategy *string `json:"evictionStrategy,omitempty"`

	// +optional

	// FailureDomainTopologyKey is the node label spec.failureDomain selects
	// on. Defaults to topology.kubernetes.io/zone.
	FailureDomainTopologyKey string `json:"failureDomainTopologyKey,omitempty"`

	// +optional

	// NodeSelector adds node selection beyond failureDomain.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// +optional
	// +listType=atomic

	// Tolerations are passed through to the virt-launcher pod.
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// +optional

	// PriorityClassName is passed through to the virt-launcher pod.
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// +kubebuilder:validation:MaxItems=10
	// +optional
	// +listType=map
	// +listMapKey=name

	// Interfaces overrides KubeVirt settings per portable interface.
	Interfaces []InterfaceOverride `json:"interfaces,omitempty"`

	// +optional

	// SSHKeyPropagation selects how sshPublicKeys reach the guest.
	SSHKeyPropagation *SSHKeyPropagation `json:"sshKeyPropagation,omitempty"`

	// +optional

	// CloudInitDataSource is the cloud-init datasource. Defaults to NoCloud.
	CloudInitDataSource CloudInitDataSource `json:"cloudInitDataSource,omitempty"`

	// +optional

	// TemplateAnnotations are added to the VirtualMachineInstance template,
	// for KubeVirt features driven by VMI annotations, such as hook sidecars.
	// Changing them takes effect at the next start.
	TemplateAnnotations map[string]string `json:"templateAnnotations,omitempty"`
}

// Address is an observed network address, on the contract path
// status.addresses.
type Address struct {
	// +optional
	Interface string `json:"interface,omitempty"`

	Type string `json:"type"`

	Address string `json:"address"`
}

// DiskStatus records one disk the provider manages.
type DiskStatus struct {
	// Name is the portable disk name, or "boot".
	Name string `json:"name"`

	// DataVolume is the CDI DataVolume (and PVC) name.
	DataVolume string `json:"dataVolume"`

	// +optional

	// PVCUID is the UID of the provisioned PVC. Once recorded, a PVC with a
	// different UID is never accepted as this disk.
	PVCUID string `json:"pvcUID,omitempty"`

	// +optional

	// Phase is the DataVolume phase.
	Phase string `json:"phase,omitempty"`

	// +optional
	RequestedGiB int64 `json:"requestedGiB,omitempty"`

	// +optional
	CapacityGiB int64 `json:"capacityGiB,omitempty"`

	// +optional

	// Retained marks a disk removed from the spec and kept.
	Retained bool `json:"retained,omitempty"`
}

// InterfaceStatus maps a portable interface to its KubeVirt counterpart.
type InterfaceStatus struct {
	Name string `json:"name"`

	KubeVirtName string `json:"kubevirtName"`

	// +optional
	MAC string `json:"mac,omitempty"`
}

// KubeVirtMachineStatus is the observed state. The fields addresses,
// powerState, providerID, providerMetadata and conditions are the vm-api.io
// status contract, read by the core controller.
type KubeVirtMachineStatus struct {
	// +optional
	// +listType=atomic
	Addresses []Address `json:"addresses,omitempty"`

	// +optional
	PowerState string `json:"powerState,omitempty"`

	// +optional
	ProviderID string `json:"providerID,omitempty"`

	// +optional
	ProviderMetadata map[string]string `json:"providerMetadata,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional

	// VMName is the kubevirt.io VirtualMachine this object owns.
	VMName string `json:"vmName,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=name
	Disks []DiskStatus `json:"disks,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=name
	Interfaces []InterfaceStatus `json:"interfaces,omitempty"`

	// +optional

	// FirstBootTime is when a VMI first reached Running.
	FirstBootTime *metav1.Time `json:"firstBootTime,omitempty"`

	// +optional

	// EffectiveFirmware is BIOS or UEFI as last observed on a running VMI.
	EffectiveFirmware string `json:"effectiveFirmware,omitempty"`

	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`

	// +optional
	LastFailure string `json:"lastFailure,omitempty"`

	// +optional
	NextAttempt *metav1.Time `json:"nextAttempt,omitempty"`

	// +optional

	// RejectedInputsHash is the hash of the last payload the platform
	// rejected as invalid. It is not re-sent until it changes or RejectedAt
	// is old enough.
	RejectedInputsHash string `json:"rejectedInputsHash,omitempty"`

	// +optional
	RejectedAt *metav1.Time `json:"rejectedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=kvm,categories=vm-api
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="a KubeVirtMachine name must be at most 63 characters: it is written as a label value on every child object"
// +kubebuilder:metadata:labels="vm-api.io/v1alpha1=v1alpha1"
// +kubebuilder:printcolumn:name="VM",type=string,JSONPath=`.metadata.annotations.vm-api\.io/virtual-machine`
// +kubebuilder:printcolumn:name="Power",type=string,JSONPath=`.status.powerState`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="InfrastructureReady")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="InfrastructureReady")].reason`
// +kubebuilder:printcolumn:name="Node",type=string,priority=1,JSONPath=`.status.providerMetadata.kubevirt\.io/node`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// KubeVirtMachine backs a vm-api.io VirtualMachine with a KubeVirt
// VirtualMachine in the same namespace.
type KubeVirtMachine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec KubeVirtMachineSpec `json:"spec,omitempty"`

	// +optional
	Status KubeVirtMachineStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// KubeVirtMachineList is a list of KubeVirtMachine objects.
type KubeVirtMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KubeVirtMachine `json:"items"`
}
