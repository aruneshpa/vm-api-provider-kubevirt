// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// Rendering is a pure function of the intent, the provider-only spec and a
// few resolved facts. It makes no API calls, so the same inputs always
// produce the same objects, which keeps server-side apply quiet and makes the
// output golden-testable.

// annImmediateBinding asks CDI to bind a DataVolume's PVC immediately even on
// WaitForFirstConsumer storage, so a disk can be provisioned before a VMI
// exists to consume it.
const annImmediateBinding = "cdi.kubevirt.io/storage.bind.immediate.requested"

// renderInputs are the resolved facts rendering needs.
type renderInputs struct {
	// Instancetype and Preference come from the boot DataSource's default
	// labels when the portable object does not size the machine itself.
	Instancetype *kubevirtv1.InstancetypeMatcher
	Preference   *kubevirtv1.PreferenceMatcher

	// HasNetworkData reports that the derived Secret carries networkdata.
	HasNetworkData bool

	// Attach lists the disks whose volume is attached to the VM. A disk added
	// after first boot is attached only once its DataVolume has succeeded.
	Attach map[string]bool

	// Firmware is the firmware to write. It is normally the intent's, but a
	// firmware type set after creation that disagrees with the machine is not
	// written (see firmwareToRender).
	Firmware firmwareIntent
}

// childLabels are set on every child object.
func childLabels(in *intent) map[string]string {
	return map[string]string{
		kvmv1.LabelMachine:        in.MachineName,
		kvmv1.LabelVirtualMachine: labelValue(in.PortableName),
	}
}

// controllerRef is the owner reference to the KubeVirtMachine.
func controllerRef(m *kvmv1.KubeVirtMachine) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         kvmv1.GroupVersion.String(),
		Kind:               "KubeVirtMachine",
		Name:               m.Name,
		UID:                m.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}

// renderVM renders the kubevirt.io VirtualMachine.
func renderVM(in *intent, m *kvmv1.KubeVirtMachine, ri renderInputs) *kubevirtv1.VirtualMachine {
	labels := childLabels(in)
	for k, v := range in.Tags {
		labels[k] = v
	}

	runStrategy := kubevirtv1.RunStrategyHalted
	if in.desiredOn() {
		runStrategy = kubevirtv1.VirtualMachineRunStrategy(in.RunStrategy)
	}

	spec := kubevirtv1.VirtualMachineInstanceSpec{
		Hostname:                      in.HostName,
		TerminationGracePeriodSeconds: ptr.To(in.GracePeriod),
		PriorityClassName:             m.Spec.PriorityClassName,
		Tolerations:                   m.Spec.Tolerations,
	}
	if len(in.NodeSelector) > 0 {
		spec.NodeSelector = in.NodeSelector
	}
	if m.Spec.EvictionStrategy != nil {
		es := kubevirtv1.EvictionStrategy(*m.Spec.EvictionStrategy)
		spec.EvictionStrategy = &es
	}

	vm := &kubevirtv1.VirtualMachine{
		TypeMeta: metav1.TypeMeta{APIVersion: kubevirtv1.GroupVersion.String(), Kind: "VirtualMachine"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            in.VMName,
			Namespace:       m.Namespace,
			Labels:          labels,
			OwnerReferences: []metav1.OwnerReference{controllerRef(m)},
		},
		Spec: kubevirtv1.VirtualMachineSpec{
			RunStrategy: &runStrategy,
			Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: childLabels(in), Annotations: m.Spec.TemplateAnnotations},
				Spec:       spec,
			},
		},
	}

	renderSizing(in, ri, vm)
	renderFirmware(ri.Firmware, &vm.Spec.Template.Spec.Domain)
	renderDisks(in, ri, &vm.Spec.Template.Spec)
	renderNetworks(in, &vm.Spec.Template.Spec)
	renderCloudInit(in, ri, &vm.Spec.Template.Spec)
	renderAccessCredentials(in, &vm.Spec.Template.Spec)
	return vm
}

func renderSizing(in *intent, ri renderInputs, vm *kubevirtv1.VirtualMachine) {
	d := &vm.Spec.Template.Spec.Domain
	switch {
	case in.Sizing.InstancetypeName != "":
		vm.Spec.Instancetype = &kubevirtv1.InstancetypeMatcher{
			Kind: string(in.Sizing.InstancetypeKind),
			Name: in.Sizing.InstancetypeName,
		}
	case in.Sizing.CPUs > 0:
		d.CPU = &kubevirtv1.CPU{Sockets: uint32(in.Sizing.CPUs), Cores: 1, Threads: 1}
		if in.Sizing.Memory != nil {
			q := in.Sizing.Memory.DeepCopy()
			d.Memory = &kubevirtv1.Memory{Guest: &q}
		}
	default:
		vm.Spec.Instancetype = ri.Instancetype
	}

	if p := in.Preference; p != nil {
		kind := string(p.Kind)
		if kind == "" {
			kind = string(kvmv1.PreferenceKindCluster)
		}
		vm.Spec.Preference = &kubevirtv1.PreferenceMatcher{Kind: kind, Name: p.Name}
	} else {
		vm.Spec.Preference = ri.Preference
	}
}

// renderFirmware writes the bootloader, Secure Boot and TPM. Secure Boot is
// always written explicitly under UEFI, because KubeVirt defaults it to on.
func renderFirmware(fw firmwareIntent, d *kubevirtv1.DomainSpec) {
	switch fw.Type {
	case vmapi.FirmwareTypeBIOS:
		d.Firmware = &kubevirtv1.Firmware{Bootloader: &kubevirtv1.Bootloader{BIOS: &kubevirtv1.BIOS{}}}
	case vmapi.FirmwareTypeUEFI:
		d.Firmware = &kubevirtv1.Firmware{Bootloader: &kubevirtv1.Bootloader{EFI: &kubevirtv1.EFI{
			SecureBoot: ptr.To(fw.SecureBoot),
			Persistent: ptr.To(true),
		}}}
		if fw.SecureBoot {
			d.Features = &kubevirtv1.Features{SMM: &kubevirtv1.FeatureState{Enabled: ptr.To(true)}}
		}
	}
	if fw.TPM {
		d.Devices.TPM = &kubevirtv1.TPMDevice{Persistent: ptr.To(true)}
	}
}

func renderDisks(in *intent, ri renderInputs, spec *kubevirtv1.VirtualMachineInstanceSpec) {
	for _, d := range in.Disks {
		if !ri.Attach[d.Portable] {
			continue
		}
		disk := kubevirtv1.Disk{
			Name:       d.Volume,
			DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}},
		}
		if d.Boot {
			order := uint(1)
			if d.Source == sourceBlank {
				order = 2
			}
			disk.BootOrder = &order
		}
		spec.Domain.Devices.Disks = append(spec.Domain.Devices.Disks, disk)
		spec.Volumes = append(spec.Volumes, kubevirtv1.Volume{
			Name:         d.Volume,
			VolumeSource: kubevirtv1.VolumeSource{DataVolume: &kubevirtv1.DataVolumeSource{Name: d.DataVolume}},
		})
	}
}

func renderNetworks(in *intent, spec *kubevirtv1.VirtualMachineInstanceSpec) {
	for _, ii := range in.Interfaces {
		iface := kubevirtv1.Interface{
			Name:       ii.Name,
			Model:      ii.Model,
			MacAddress: ii.MAC,
			BootOrder:  ii.BootOrder,
		}
		if ii.Binding == kvmv1.InterfaceBindingMasquerade {
			iface.Masquerade = &kubevirtv1.InterfaceMasquerade{}
		} else {
			iface.Bridge = &kubevirtv1.InterfaceBridge{}
		}
		spec.Domain.Devices.Interfaces = append(spec.Domain.Devices.Interfaces, iface)

		network := kubevirtv1.Network{Name: ii.Name}
		if ii.Pod {
			network.Pod = &kubevirtv1.PodNetwork{}
		} else {
			network.Multus = &kubevirtv1.MultusNetwork{NetworkName: in.PortableNamespace + "/" + ii.NAD}
		}
		spec.Networks = append(spec.Networks, network)
	}
}

func renderCloudInit(in *intent, ri renderInputs, spec *kubevirtv1.VirtualMachineInstanceSpec) {
	ref := &corev1.LocalObjectReference{Name: in.CloudInitSecret}
	var netRef *corev1.LocalObjectReference
	if ri.HasNetworkData {
		netRef = &corev1.LocalObjectReference{Name: in.CloudInitSecret}
	}
	vol := kubevirtv1.Volume{Name: cloudInitVolumeName}
	if in.CloudInitSource == kvmv1.CloudInitConfigDrive {
		vol.CloudInitConfigDrive = &kubevirtv1.CloudInitConfigDriveSource{
			UserDataSecretRef: ref, NetworkDataSecretRef: netRef,
		}
	} else {
		vol.CloudInitNoCloud = &kubevirtv1.CloudInitNoCloudSource{
			UserDataSecretRef: ref, NetworkDataSecretRef: netRef,
		}
	}
	spec.Volumes = append(spec.Volumes, vol)
	spec.Domain.Devices.Disks = append(spec.Domain.Devices.Disks, kubevirtv1.Disk{
		Name:       cloudInitVolumeName,
		DiskDevice: kubevirtv1.DiskDevice{Disk: &kubevirtv1.DiskTarget{}},
	})
}

func renderAccessCredentials(in *intent, spec *kubevirtv1.VirtualMachineInstanceSpec) {
	if len(in.SSHKeys) == 0 {
		return
	}
	pm := kubevirtv1.SSHPublicKeyAccessCredentialPropagationMethod{}
	switch in.SSHPropagation {
	case kvmv1.SSHKeyPropagationConfigDrive:
		pm.ConfigDrive = &kubevirtv1.ConfigDriveSSHPublicKeyAccessCredentialPropagation{}
	case kvmv1.SSHKeyPropagationQemuGuestAgent:
		users := append([]string(nil), in.SSHUsers...)
		sort.Strings(users)
		pm.QemuGuestAgent = &kubevirtv1.QemuGuestAgentSSHPublicKeyAccessCredentialPropagation{Users: users}
	default:
		pm.NoCloud = &kubevirtv1.NoCloudSSHPublicKeyAccessCredentialPropagation{}
	}
	spec.AccessCredentials = []kubevirtv1.AccessCredential{{
		SSHPublicKey: &kubevirtv1.SSHPublicKeyAccessCredential{
			Source: kubevirtv1.SSHPublicKeyAccessCredentialSource{
				Secret: &kubevirtv1.AccessCredentialSecretSource{SecretName: in.SSHSecret},
			},
			PropagationMethod: pm,
		},
	}}
}

// renderDataVolume renders one disk's DataVolume. A disk that must survive
// the machine gets no owner reference, so that a foreground cascade on the
// KubeVirtMachine cannot garbage-collect it; the UID annotation still marks it
// as this machine's.
func renderDataVolume(in *intent, m *kvmv1.KubeVirtMachine, d diskIntent) *cdiv1.DataVolume {
	labels := childLabels(in)
	for k, v := range in.Tags {
		labels[k] = v
	}
	dv := &cdiv1.DataVolume{
		TypeMeta: metav1.TypeMeta{APIVersion: cdiv1.SchemeGroupVersion.String(), Kind: "DataVolume"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      d.DataVolume,
			Namespace: m.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				kvmv1.AnnotationMachineUID:        string(m.UID),
				kvmv1.AnnotationSourceFingerprint: d.Fingerprint,
				annImmediateBinding:               "true",
			},
		},
		Spec: cdiv1.DataVolumeSpec{Storage: &cdiv1.StorageSpec{}},
	}
	if d.DeleteOnTermination {
		dv.OwnerReferences = []metav1.OwnerReference{controllerRef(m)}
	}
	if d.StorageClass != "" {
		dv.Spec.Storage.StorageClassName = ptr.To(d.StorageClass)
	}
	if d.SizeGiB != nil {
		dv.Spec.Storage.Resources.Requests = corev1.ResourceList{
			corev1.ResourceStorage: gib(*d.SizeGiB),
		}
	}
	switch d.Source {
	case sourceImage:
		dv.Spec.SourceRef = &cdiv1.DataVolumeSourceRef{Kind: dataSourceKind, Name: d.SourceName}
	case sourceSnapshot:
		dv.Spec.Source = &cdiv1.DataVolumeSource{Snapshot: &cdiv1.DataVolumeSourceSnapshot{
			Namespace: m.Namespace, Name: d.SourceName,
		}}
	case sourceBlank:
		dv.Spec.Source = &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}}
	}
	return dv
}

// gib is a whole number of GiB as a quantity.
func gib(n int64) resource.Quantity {
	return resource.MustParse(fmt.Sprintf("%dGi", n))
}

// renderSecret renders a derived Secret owned by the machine.
func renderSecret(in *intent, m *kvmv1.KubeVirtMachine, name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       m.Namespace,
			Labels:          childLabels(in),
			OwnerReferences: []metav1.OwnerReference{controllerRef(m)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}
