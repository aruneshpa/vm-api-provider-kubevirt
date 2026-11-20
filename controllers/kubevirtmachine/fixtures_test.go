// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite golden files")

// golden compares got with testdata/golden/<name>, or rewrites it with -update.
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading golden %s (run with -update): %v", path, err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs from golden; rerun with -update and review the diff\n--- got ---\n%s", name, got)
	}
}

func toYAML(t *testing.T, obj any) []byte {
	t.Helper()
	b, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ref(group, kind, name string) *vmapi.ObjectReference {
	return &vmapi.ObjectReference{APIGroup: group, Kind: kind, Name: name}
}

// completeVM is the spec's §9 "complete VM" sample.
func completeVM() *vmapi.VirtualMachine {
	mem := resource.MustParse("4Gi")
	return &vmapi.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "web-01", Namespace: "team-a"},
		Spec: vmapi.VirtualMachineSpec{
			InfrastructureRef: vmapi.ObjectReference{APIGroup: kvmv1.GroupName, Kind: "KubeVirtMachine", Name: "web-01"},
			PowerState:        vmapi.PowerStateOn,
			PowerOffMode:      vmapi.PowerOpModeTrySoft,
			InstanceType:      &vmapi.InstanceTypeSpec{Resources: &vmapi.ResourceSpec{CPUs: 2, Memory: &mem}},
			Firmware:          &vmapi.FirmwareSpec{Type: vmapi.FirmwareTypeUEFI, SecureBoot: ptr.To(true), TPM: ptr.To(true)},
			BootDisk: &vmapi.BootDiskSpec{
				Source:              vmapi.DiskSource{Image: ref(cdiGroup, dataSourceKind, "fedora")},
				SizeGiB:             ptr.To[int64](30),
				StorageClassName:    "standard",
				DeleteOnTermination: ptr.To(true),
			},
			Disks: []vmapi.DiskSpec{
				{Name: "data", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](20),
					StorageClassName: "standard", DeleteOnTermination: ptr.To(false)},
				{Name: "tools", Source: vmapi.DiskSource{Image: ref(cdiGroup, dataSourceKind, "tools-disk")},
					SizeGiB: ptr.To[int64](5)},
			},
			Network: &vmapi.NetworkSpec{
				HostName:      ptr.To("web-01.team-a.example.com"),
				Nameservers:   []string{"10.96.0.10", "1.1.1.1"},
				SearchDomains: []string{"team-a.example.com"},
				Interfaces: []vmapi.NetworkInterfaceSpec{
					{Name: "primary", DHCP4: ptr.To(true)},
					{Name: "storage", Network: ref(nadGroup, nadKind, "storage-br"),
						Addresses: []string{"192.168.50.10/24"}, Gateway4: ptr.To("192.168.50.1"), DHCP4: ptr.To(false)},
				},
			},
			Bootstrap: &vmapi.BootstrapSpec{CloudInit: &vmapi.CloudInitSpec{
				UserData: &vmapi.SecretKeySelector{Name: "web-01-userdata", Key: "user-data"},
			}},
			SSHPublicKeys: []string{"ssh-ed25519 AAAA admin@example.com"},
			FailureDomain: ptr.To("zone-a"),
			Tags:          map[string]string{"owner": "team-a", "environment": "staging"},
		},
	}
}

// minimalVM is the smallest machine: an image and nothing else.
func minimalVM() *vmapi.VirtualMachine {
	return &vmapi.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "mini", Namespace: "team-a"},
		Spec: vmapi.VirtualMachineSpec{
			InfrastructureRef: vmapi.ObjectReference{APIGroup: kvmv1.GroupName, Kind: "KubeVirtMachine", Name: "mini"},
			BootDisk:          &vmapi.BootDiskSpec{Source: vmapi.DiskSource{Image: ref(cdiGroup, dataSourceKind, "fedora")}},
		},
	}
}

func machineFor(vm *vmapi.VirtualMachine) *kvmv1.KubeVirtMachine {
	return &kvmv1.KubeVirtMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        vm.Spec.InfrastructureRef.Name,
			Namespace:   vm.Namespace,
			UID:         types.UID("11111111-2222-3333-4444-555555555555"),
			Annotations: map[string]string{kvmv1.AnnotationVirtualMachine: vm.Name},
		},
	}
}
