// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"testing"

	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"
)

func renderAll(vm *vmapi.VirtualMachine, ri renderInputs) (*intent, *kubevirtv1.VirtualMachine) {
	m := machineFor(vm)
	in := readIntent(vm, m)
	in.applyObservedPower(false, false)
	if ri.Attach == nil {
		ri.Attach = map[string]bool{}
		for _, d := range in.Disks {
			ri.Attach[d.Portable] = true
		}
	}
	ri.Firmware = in.Firmware
	ri.HasNetworkData = in.RenderNetwork || in.NetworkData != nil
	return in, renderVM(in, m, ri)
}

func TestRenderCompleteSample(t *testing.T) {
	vm := completeVM()
	in, out := renderAll(vm, renderInputs{})
	golden(t, "complete-vm.yaml", toYAML(t, out))

	m := machineFor(vm)
	for _, d := range in.Disks {
		golden(t, "complete-dv-"+d.Portable+".yaml", toYAML(t, renderDataVolume(in, m, d)))
	}
	golden(t, "complete-networkdata.yaml", []byte(renderNetworkData(in)))

	// Retain-eligible disks carry no owner reference.
	for _, d := range in.Disks {
		dv := renderDataVolume(in, m, d)
		if d.DeleteOnTermination != (len(dv.OwnerReferences) == 1) {
			t.Errorf("disk %s: deleteOnTermination %v but %d owner references", d.Portable,
				d.DeleteOnTermination, len(dv.OwnerReferences))
		}
	}
}

func TestRenderMinimal(t *testing.T) {
	_, out := renderAll(minimalVM(), renderInputs{
		Instancetype: &kubevirtv1.InstancetypeMatcher{Kind: "VirtualMachineClusterInstancetype", Name: "u1.small"},
		Preference:   &kubevirtv1.PreferenceMatcher{Kind: "VirtualMachineClusterPreference", Name: "fedora"},
	})
	golden(t, "minimal-vm.yaml", toYAML(t, out))
}

func TestRenderFirmware(t *testing.T) {
	vm := completeVM()
	vm.Spec.Firmware = &vmapi.FirmwareSpec{Type: vmapi.FirmwareTypeUEFI}
	_, out := renderAll(vm, renderInputs{})
	efi := out.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI
	if efi == nil || efi.SecureBoot == nil || *efi.SecureBoot || out.Spec.Template.Spec.Domain.Features != nil {
		t.Fatal("UEFI with secureBoot unset writes secureBoot false explicitly and no SMM")
	}

	vm.Spec.Firmware = &vmapi.FirmwareSpec{Type: vmapi.FirmwareTypeBIOS}
	_, out = renderAll(vm, renderInputs{})
	if out.Spec.Template.Spec.Domain.Firmware.Bootloader.BIOS == nil || out.Spec.Template.Spec.Domain.Devices.TPM != nil {
		t.Fatal("BIOS without a TPM")
	}

	vm.Spec.Firmware = &vmapi.FirmwareSpec{SecureBoot: ptr.To(true)}
	_, out = renderAll(vm, renderInputs{})
	if out.Spec.Template.Spec.Domain.Firmware.Bootloader.EFI == nil ||
		!*out.Spec.Template.Spec.Domain.Features.SMM.Enabled {
		t.Fatal("secureBoot with no type selects UEFI and enables SMM")
	}
}

func TestRenderPowerAndDayTwoAttach(t *testing.T) {
	vm := completeVM()
	vm.Spec.PowerState = vmapi.PowerStateOff
	in, out := renderAll(vm, renderInputs{Attach: map[string]bool{"boot": true}})
	if *out.Spec.RunStrategy != kubevirtv1.RunStrategyHalted {
		t.Fatal("PoweredOff renders Halted")
	}
	for _, v := range out.Spec.Template.Spec.Volumes {
		for _, d := range in.Disks {
			if !d.Boot && v.Name == d.Volume {
				t.Fatalf("disk %s attached before it was ready", d.Portable)
			}
		}
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	_, a := renderAll(completeVM(), renderInputs{})
	_, b := renderAll(completeVM(), renderInputs{})
	ua, _ := toApply(a)
	ub, _ := toApply(b)
	if payloadHash(ua) != payloadHash(ub) {
		t.Fatal("identical inputs render different payloads")
	}
	if _, ok := ua.Object["status"]; ok {
		t.Fatal("status is not applied")
	}
}

func TestCloudInitData(t *testing.T) {
	vm := minimalVM()
	in := readIntent(vm, machineFor(vm))
	data := cloudInitData(in, nil, nil)
	if string(data["userdata"]) != emptyCloudConfig {
		t.Fatal("userdata is always present, because KubeVirt rejects an empty cloud-init volume")
	}
	if _, ok := data["networkdata"]; ok {
		t.Fatal("no network-config when nothing needs one")
	}

	vm.Spec.Network = &vmapi.NetworkSpec{HostName: ptr.To("mini.example.com")}
	in = readIntent(vm, machineFor(vm))
	golden(t, "fqdn-userdata.yaml", cloudInitData(in, nil, nil)["userdata"])

	vm = completeVM()
	in = readIntent(vm, machineFor(vm))
	if got := cloudInitData(in, []byte("#cloud-config\nmine: true\n"), nil); string(got["userdata"]) != "#cloud-config\nmine: true\n" {
		t.Fatal("user-data is passed through verbatim")
	}
	vm.Spec.Bootstrap.CloudInit.NetworkData = &vmapi.SecretKeySelector{Name: "n", Key: "k"}
	in = readIntent(vm, machineFor(vm))
	if got := cloudInitData(in, nil, []byte("version: 2\n")); string(got["networkdata"]) != "version: 2\n" {
		t.Fatal("user network-data replaces the rendered one")
	}

	vm = completeVM()
	vm.Spec.Network.Interfaces[0].Gateway6 = nil
	vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, vmapi.NetworkInterfaceSpec{
		Name: "v6", Network: ref(nadGroup, nadKind, "v6-br"), Addresses: []string{"fd00::10/64"},
		Gateway6: ptr.To("fd00::1"), DHCP4: ptr.To(false),
	})
	in = readIntent(vm, machineFor(vm))
	golden(t, "multi-gateway-networkdata.yaml", []byte(renderNetworkData(in)))
}
