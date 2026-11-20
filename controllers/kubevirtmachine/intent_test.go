// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"strings"
	"testing"

	"k8s.io/utils/ptr"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

func contains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestUnsupportedAndInvalidRows covers every mapping row that reports a field
// as not applied or makes the machine impossible to build.
func TestUnsupportedAndInvalidRows(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*vmapi.VirtualMachine)
		unsup   string
		invalid string
	}{
		{name: "spot", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Scheduling = &vmapi.SchedulingSpec{Spot: ptr.To(true)}
		}, unsup: "spec.scheduling.spot is not applied: KubeVirt has no spot capacity"},
		{name: "public IP", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[0].PublicIP = ptr.To(true)
		}, unsup: "publicIP is not applied: KubeVirt has no external address"},
		{name: "second pod-network interface", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, vmapi.NetworkInterfaceSpec{Name: "extra"})
		}, unsup: "spec.network.interfaces[extra] is not attached: KubeVirt allows one pod network"},
		{name: "addresses on the pod network", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[0].Addresses = []string{"10.0.0.5/24"}
		}, unsup: "addresses on the pod network are assigned by KubeVirt masquerade"},
		{name: "gateway on the pod network", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[0].Gateway4 = ptr.To("10.0.0.1")
		}, unsup: "gateway is not applied: the pod network's gateway"},
		{name: "DHCPv6 on the pod network", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[0].DHCP6 = ptr.To(true)
		}, unsup: "DHCPv6 on the KubeVirt pod network is not supported"},
		{name: "FQDN with user-data", mutate: func(*vmapi.VirtualMachine) {},
			unsup: "spec.network.hostName domain is not applied: bootstrap user-data is supplied"},
		{name: "networkData supersedes rendering", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Bootstrap.CloudInit.NetworkData = &vmapi.SecretKeySelector{Name: "n", Key: "k"}
		}, unsup: "superseded by bootstrap.cloudInit.networkData"},
		{name: "invalid tag", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Tags["kubevirt.io/x"] = "y"
			vm.Spec.Tags["bad key!"] = "y"
		}, unsup: "spec.tags bad key!, kubevirt.io/x are not applied"},
		{name: "bare IP on a bridge network", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[1].Addresses = []string{"192.168.50.10"}
		}, invalid: "KubeVirt bridge networks need a prefix"},
		{name: "unsupported image kind", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.BootDisk.Source.Image = ref("vm-api.io", "VirtualMachineImage", "x")
		}, invalid: "spec.bootDisk.source.image kind vm-api.io/VirtualMachineImage is not supported"},
		{name: "unsupported snapshot kind", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Disks[0].Source = vmapi.DiskSource{Snapshot: ref("snapshot.kubevirt.io", "VirtualMachineSnapshot", "s")}
		}, invalid: "kind snapshot.kubevirt.io/VirtualMachineSnapshot is not supported"},
		{name: "unsupported network kind", mutate: func(vm *vmapi.VirtualMachine) {
			vm.Spec.Network.Interfaces[1].Network = ref("example.io", "Net", "n")
		}, invalid: "network kind example.io/Net is not supported"},
		{name: "no boot disk", mutate: func(vm *vmapi.VirtualMachine) { vm.Spec.BootDisk = nil },
			invalid: "spec.bootDisk is not set"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vm := completeVM()
			tc.mutate(vm)
			in := readIntent(vm, machineFor(vm))
			if tc.unsup != "" && !contains(in.Unsupported, tc.unsup) {
				t.Errorf("want unsupported %q, got %q", tc.unsup, in.Unsupported)
			}
			if tc.invalid != "" && !contains(in.Invalid, tc.invalid) {
				t.Errorf("want invalid %q, got %q", tc.invalid, in.Invalid)
			}
		})
	}
}

func TestCompleteSampleReportsOnlyTheFQDNNote(t *testing.T) {
	vm := completeVM()
	in := readIntent(vm, machineFor(vm))
	in.applyObservedPower(true, true)
	if len(in.Invalid) != 0 || len(in.Unsupported) != 1 || !contains(in.Unsupported, "hostName domain") {
		t.Fatalf("the §9 sample reports exactly the FQDN note; invalid=%q unsupported=%q", in.Invalid, in.Unsupported)
	}
	if in.HostName != "web-01" || in.FQDN != "web-01.team-a.example.com" {
		t.Fatalf("host name split: %q %q", in.HostName, in.FQDN)
	}
}

func TestSoftPowerOff(t *testing.T) {
	vm := completeVM()
	vm.Spec.PowerState, vm.Spec.PowerOffMode = vmapi.PowerStateOff, vmapi.PowerOpModeSoft

	in := readIntent(vm, machineFor(vm))
	in.applyObservedPower(true, true)
	if !in.SoftRefused || !in.desiredOn() || !contains(in.Unsupported, "powerOffMode Soft is not available") {
		t.Fatal("a Soft power-off of a running machine is withheld and reported")
	}

	in = readIntent(vm, machineFor(vm))
	in.applyObservedPower(false, false)
	if in.SoftRefused || in.desiredOn() || contains(in.Unsupported, "powerOffMode Soft") {
		t.Fatal("a machine already off stays off, and Soft is not reported")
	}

	vm.Spec.PowerState = vmapi.PowerStateOn
	in = readIntent(vm, machineFor(vm))
	in.applyObservedPower(true, true)
	if contains(in.Unsupported, "powerOffMode Soft") {
		t.Fatal("Soft is not reported while the machine is asked to run")
	}
}

func TestSuspendFromOffIsBlocked(t *testing.T) {
	vm := completeVM()
	vm.Spec.PowerState = vmapi.PowerStateSuspended
	in := readIntent(vm, machineFor(vm))
	in.applyObservedPower(false, false)
	if !in.SuspendBlocked || in.desiredOn() {
		t.Fatal("Suspended from off stays off")
	}
	in = readIntent(vm, machineFor(vm))
	in.applyObservedPower(true, true)
	if in.SuspendBlocked || !in.desiredOn() {
		t.Fatal("Suspended from running keeps it running, to be paused")
	}
}

func TestSSHPropagationFollowsDataSource(t *testing.T) {
	vm := completeVM()
	m := machineFor(vm)
	m.Spec.CloudInitDataSource = kvmv1.CloudInitConfigDrive
	if in := readIntent(vm, m); in.SSHPropagation != kvmv1.SSHKeyPropagationConfigDrive {
		t.Fatalf("got %s", in.SSHPropagation)
	}
}

func TestNetworkRenderRule(t *testing.T) {
	vm := minimalVM()
	if in := readIntent(vm, machineFor(vm)); in.RenderNetwork {
		t.Fatal("a single DHCP pod interface needs no rendered network-config")
	}
	vm.Spec.Network = &vmapi.NetworkSpec{SearchDomains: []string{"x.example.com"}}
	if in := readIntent(vm, machineFor(vm)); !in.RenderNetwork {
		t.Fatal("DNS settings need rendered network-config")
	}
}
