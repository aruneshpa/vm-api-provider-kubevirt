// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// The intent is what a portable VirtualMachine asks for, in KubeVirt terms.
// It is read fresh on every reconcile, because the portable object is where a
// user expresses a change.
//
// Reading it does two things that look like one: it resolves the fields this
// provider consumes, and it reports every field it does not. Silently
// dropping a field somebody set is the failure this exists to prevent.

// Reference kinds this provider resolves.
const (
	cdiGroup        = "cdi.kubevirt.io"
	dataSourceKind  = "DataSource"
	snapshotGroup   = "snapshot.storage.k8s.io"
	snapshotKind    = "VolumeSnapshot"
	nadGroup        = "k8s.cni.cncf.io"
	nadKind         = "NetworkAttachmentDefinition"
	defaultTopology = "topology.kubernetes.io/zone"
	defaultGrace    = int64(180)
)

// sourceKind is where a disk's initial contents come from.
type sourceKind string

const (
	sourceImage    sourceKind = "image"
	sourceSnapshot sourceKind = "snapshot"
	sourceBlank    sourceKind = "blank"
)

// diskIntent is one disk, boot first.
type diskIntent struct {
	Portable            string // portable disk name, or "boot"
	DataVolume          string // DataVolume and PVC name
	Volume              string // volume and disk name inside the kubevirt.io VM
	Boot                bool
	Source              sourceKind
	SourceName          string
	SizeGiB             *int64
	StorageClass        string
	VolumeAttributes    string
	DeleteOnTermination bool
	Fingerprint         string
}

// ifaceIntent is one network interface.
type ifaceIntent struct {
	Portable  string
	Name      string // KubeVirt interface and network name
	Pod       bool
	NAD       string
	Binding   kvmv1.InterfaceBinding
	Model     string
	MAC       string
	Addresses []string // CIDR form
	Gateway4  string
	Gateway6  string
	DHCP4     bool
	DHCP6     bool
	BootOrder *uint
}

// sizing is how compute is sized.
type sizing struct {
	InstancetypeName string
	InstancetypeKind kvmv1.InstancetypeKind
	CPUs             int32
	Memory           *resource.Quantity
	// FromImage means the boot DataSource's default-instancetype labels decide.
	FromImage bool
}

// firmwareIntent is the requested firmware. Type is "" when the image or
// preference decides.
type firmwareIntent struct {
	Type       vmapi.FirmwareType
	SecureBoot bool
	TPM        bool
	Set        bool
}

// intent is everything a reconcile needs from the portable object and the
// provider-only spec.
type intent struct {
	VMName            string
	PowerState        vmapi.PowerState
	PowerOffMode      vmapi.PowerOpMode
	RunStrategy       kvmv1.RunStrategy
	GracePeriod       int64
	Sizing            sizing
	Firmware          firmwareIntent
	Disks             []diskIntent
	Interfaces        []ifaceIntent
	HostName          string // first DNS label
	FQDN              string // set only when hostName has more labels
	Nameservers       []string
	SearchDomains     []string
	UserData          *vmapi.SecretKeySelector
	NetworkData       *vmapi.SecretKeySelector
	RenderNetwork     bool
	RenderUserData    bool
	SSHKeys           []string
	SSHPropagation    kvmv1.SSHKeyPropagationMethod
	SSHUsers          []string
	CloudInitSource   kvmv1.CloudInitDataSource
	NodeSelector      map[string]string
	Tags              map[string]string
	Preference        *kvmv1.PreferenceReference
	SoftRefused       bool // Soft power-off requested while running: not performed
	SuspendBlocked    bool // Suspended requested while off: stays off
	Unsupported       []string
	Invalid           []string
	CloudInitSecret   string
	SSHSecret         string
	MachineUID        string
	MachineName       string
	PortableName      string
	PortableNamespace string
}

func (in *intent) unsupported(format string, args ...any) {
	in.Unsupported = append(in.Unsupported, fmt.Sprintf(format, args...))
}

func (in *intent) invalid(format string, args ...any) {
	in.Invalid = append(in.Invalid, fmt.Sprintf(format, args...))
}

// readIntent reads the intent. It never fails: anything that makes the
// machine impossible to build lands in Invalid, and anything this provider
// cannot honor lands in Unsupported.
func readIntent(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) *intent {
	uid := string(m.UID)
	vmName := vmNameFor(m.Name, uid)
	in := &intent{
		VMName:            vmName,
		PowerState:        vm.Spec.PowerState,
		PowerOffMode:      vm.Spec.PowerOffMode,
		RunStrategy:       m.Spec.RunStrategy,
		GracePeriod:       defaultGrace,
		CloudInitSource:   m.Spec.CloudInitDataSource,
		Preference:        m.Spec.Preference,
		CloudInitSecret:   cloudInitSecretName(vmName, uid),
		SSHSecret:         sshSecretName(vmName, uid),
		MachineUID:        uid,
		MachineName:       m.Name,
		PortableName:      vm.Name,
		PortableNamespace: vm.Namespace,
	}
	if in.PowerState == "" {
		in.PowerState = vmapi.PowerStateOn
	}
	if in.PowerOffMode == "" {
		in.PowerOffMode = vmapi.PowerOpModeTrySoft
	}
	if in.RunStrategy == "" {
		in.RunStrategy = kvmv1.RunStrategyAlways
	}
	if m.Spec.TerminationGracePeriodSeconds != nil {
		in.GracePeriod = *m.Spec.TerminationGracePeriodSeconds
	}
	if in.CloudInitSource == "" {
		in.CloudInitSource = kvmv1.CloudInitNoCloud
	}

	in.readSizing(vm, m)
	in.readFirmware(vm)
	in.readDisks(vm, m)
	in.readNetwork(vm, m)
	in.readGuest(vm, m)
	in.readPlacement(vm, m)
	in.readPowerOffMode()
	return in
}

func (in *intent) readSizing(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) {
	it := vm.Spec.InstanceType
	switch {
	case it != nil && it.Name != "":
		in.Sizing.InstancetypeName = it.Name
		in.Sizing.InstancetypeKind = m.Spec.InstancetypeKind
		if in.Sizing.InstancetypeKind == "" {
			in.Sizing.InstancetypeKind = kvmv1.InstancetypeKindCluster
		}
	case it != nil && it.Resources != nil:
		in.Sizing.CPUs = it.Resources.CPUs
		if it.Resources.Memory != nil {
			q := it.Resources.Memory.DeepCopy()
			in.Sizing.Memory = &q
		}
	default:
		in.Sizing.FromImage = true
	}
}

func (in *intent) readFirmware(vm *vmapi.VirtualMachine) {
	fw := vm.Spec.Firmware
	if fw == nil {
		return
	}
	in.Firmware.Set = true
	in.Firmware.Type = fw.Type
	in.Firmware.SecureBoot = fw.SecureBoot != nil && *fw.SecureBoot
	in.Firmware.TPM = fw.TPM != nil && *fw.TPM
	if in.Firmware.Type == "" && in.Firmware.SecureBoot {
		in.Firmware.Type = vmapi.FirmwareTypeUEFI
	}
}

// fingerprint identifies what a disk was created from, so a retained disk is
// re-adopted only by a spec asking for the same thing.
func fingerprint(src sourceKind, name, storageClass string) string {
	sum := sha256.Sum256([]byte(string(src) + "\x00" + name + "\x00" + storageClass))
	return hex.EncodeToString(sum[:])[:16]
}

func (in *intent) readDiskSource(path string, src vmapi.DiskSource, d *diskIntent) {
	switch {
	case src.Image != nil:
		d.Source = sourceImage
		d.SourceName = src.Image.Name
		if src.Image.APIGroup != cdiGroup || src.Image.Kind != dataSourceKind {
			in.invalid("%s.source.image kind %s/%s is not supported; use %s/%s",
				path, src.Image.APIGroup, src.Image.Kind, cdiGroup, dataSourceKind)
		}
	case src.Snapshot != nil:
		d.Source = sourceSnapshot
		d.SourceName = src.Snapshot.Name
		if src.Snapshot.APIGroup != snapshotGroup || src.Snapshot.Kind != snapshotKind {
			in.invalid("%s.source.snapshot kind %s/%s is not supported; use %s/%s",
				path, src.Snapshot.APIGroup, src.Snapshot.Kind, snapshotGroup, snapshotKind)
		}
	case src.Blank:
		d.Source = sourceBlank
	}
	d.Fingerprint = fingerprint(d.Source, d.SourceName, d.StorageClass)
}

func (in *intent) readDisks(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) {
	uid := string(m.UID)
	if bd := vm.Spec.BootDisk; bd != nil {
		d := diskIntent{
			Portable:            "boot",
			DataVolume:          bootDiskName(in.VMName, uid),
			Volume:              bootVolumeName,
			Boot:                true,
			SizeGiB:             bd.SizeGiB,
			StorageClass:        bd.StorageClassName,
			VolumeAttributes:    bd.VolumeAttributesClassName,
			DeleteOnTermination: bd.DeleteOnTermination == nil || *bd.DeleteOnTermination,
		}
		in.readDiskSource("spec.bootDisk", bd.Source, &d)
		in.Disks = append(in.Disks, d)
	} else {
		in.invalid("spec.bootDisk is not set, and KubeVirt needs a disk to boot from")
	}

	for _, dd := range vm.Spec.Disks {
		d := diskIntent{
			Portable:            dd.Name,
			DataVolume:          dataDiskName(in.VMName, uid, dd.Name),
			Volume:              kubevirtDiskVolumeName(dd.Name),
			SizeGiB:             dd.SizeGiB,
			StorageClass:        dd.StorageClassName,
			VolumeAttributes:    dd.VolumeAttributesClassName,
			DeleteOnTermination: dd.DeleteOnTermination == nil || *dd.DeleteOnTermination,
		}
		in.readDiskSource(fmt.Sprintf("spec.disks[%s]", dd.Name), dd.Source, &d)
		in.Disks = append(in.Disks, d)
	}
}

// overrideFor returns the provider-only settings for a portable interface.
func overrideFor(m *kvmv1.KubeVirtMachine, name string) kvmv1.InterfaceOverride {
	for _, o := range m.Spec.Interfaces {
		if o.Name == name {
			return o
		}
	}
	return kvmv1.InterfaceOverride{}
}

// deterministicMAC derives a locally administered unicast MAC from the
// machine UID and the interface name. It lets rendered network-config match
// NICs by MAC reliably.
func deterministicMAC(uid, iface string) string {
	sum := sha256.Sum256([]byte(uid + "/" + iface))
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
}

func (in *intent) readNetwork(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) {
	n := vm.Spec.Network
	var ifaces []vmapi.NetworkInterfaceSpec
	if n != nil {
		ifaces = n.Interfaces
		in.Nameservers = n.Nameservers
		in.SearchDomains = n.SearchDomains
	}
	if len(ifaces) == 0 {
		ifaces = []vmapi.NetworkInterfaceSpec{{Name: "default"}}
	}

	podTaken := false
	needsRender := len(ifaces) > 1 || len(in.Nameservers) > 0 || len(in.SearchDomains) > 0
	for i, spec := range ifaces {
		path := fmt.Sprintf("spec.network.interfaces[%s]", spec.Name)
		o := overrideFor(m, spec.Name)
		ii := ifaceIntent{
			Portable: spec.Name,
			Name:     kubevirtIfaceName(spec.Name),
			Model:    o.Model,
			MAC:      strings.ToLower(o.MACAddress),
		}
		if ii.MAC == "" {
			ii.MAC = deterministicMAC(in.MachineUID, spec.Name)
		}

		switch {
		case spec.Network == nil && !podTaken:
			ii.Pod = true
			podTaken = true
		case spec.Network == nil:
			in.unsupported("%s is not attached: KubeVirt allows one pod network; "+
				"give it a %s/%s reference", path, nadGroup, nadKind)
			continue
		case spec.Network.APIGroup == nadGroup && spec.Network.Kind == nadKind:
			ii.NAD = spec.Network.Name
		default:
			in.invalid("%s.network kind %s/%s is not supported; use %s/%s",
				path, spec.Network.APIGroup, spec.Network.Kind, nadGroup, nadKind)
			continue
		}

		ii.Binding = o.Binding
		if ii.Binding == "" {
			ii.Binding = kvmv1.InterfaceBindingBridge
			if ii.Pod {
				ii.Binding = kvmv1.InterfaceBindingMasquerade
			}
		}

		hasV4 := false
		for _, a := range spec.Addresses {
			ip := net.ParseIP(a)
			if ip == nil {
				if _, _, err := net.ParseCIDR(a); err == nil {
					ip, _, _ = net.ParseCIDR(a)
				}
			}
			if ip != nil && ip.To4() != nil {
				hasV4 = true
			}
		}
		ii.DHCP4 = spec.DHCP4 == nil && !hasV4 || spec.DHCP4 != nil && *spec.DHCP4
		ii.DHCP6 = spec.DHCP6 != nil && *spec.DHCP6

		if spec.PublicIP != nil && *spec.PublicIP {
			in.unsupported("%s.publicIP is not applied: KubeVirt has no external "+
				"address; expose the VM with a Service", path)
		}

		if ii.Pod {
			if len(spec.Addresses) > 0 {
				in.unsupported("%s.addresses is not applied: addresses on the pod "+
					"network are assigned by KubeVirt masquerade", path)
			}
			if spec.Gateway4 != nil || spec.Gateway6 != nil {
				in.unsupported("%s gateway is not applied: the pod network's gateway "+
					"is assigned by KubeVirt masquerade", path)
			}
			if ii.DHCP6 {
				in.unsupported("%s.dhcp6 is not applied: DHCPv6 on the KubeVirt pod "+
					"network is not supported by this provider", path)
				ii.DHCP6 = false
			}
			if spec.DHCP4 != nil && !*spec.DHCP4 {
				needsRender = true
			}
		} else {
			for _, a := range spec.Addresses {
				if _, _, err := net.ParseCIDR(a); err != nil {
					in.invalid("%s: KubeVirt bridge networks need a prefix; write "+
						"%s/24 (or the right prefix) instead of %s", path, a, a)
					continue
				}
				ii.Addresses = append(ii.Addresses, a)
			}
			if spec.Gateway4 != nil {
				ii.Gateway4 = *spec.Gateway4
			}
			if spec.Gateway6 != nil {
				ii.Gateway6 = *spec.Gateway6
			}
			if len(spec.Addresses) > 0 || ii.Gateway4 != "" || ii.Gateway6 != "" ||
				!ii.DHCP4 || ii.DHCP6 {
				needsRender = true
			}
		}
		if i == 0 && vm.Spec.BootDisk != nil && vm.Spec.BootDisk.Source.Blank {
			one := uint(1)
			ii.BootOrder = &one
		}
		in.Interfaces = append(in.Interfaces, ii)
	}
	in.RenderNetwork = needsRender
}

func (in *intent) readGuest(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) {
	if b := vm.Spec.Bootstrap; b != nil && b.CloudInit != nil {
		in.UserData = b.CloudInit.UserData
		in.NetworkData = b.CloudInit.NetworkData
	}

	// The VMI host name must be a DNS label, so an FQDN is split: the first
	// label becomes the VMI host name, and the full name reaches cloud-init
	// through provider-generated user-data when there is no user-data.
	host := vm.Name
	if n := vm.Spec.Network; n != nil && n.HostName != nil && *n.HostName != "" {
		host = *n.HostName
	}
	first := host
	if i := strings.Index(host, "."); i >= 0 {
		first = host[:i]
		in.FQDN = host
	}
	label, _ := sanitize(first)
	in.HostName = truncate(label, maxLabel)
	if in.FQDN != "" {
		if in.UserData != nil {
			in.unsupported("spec.network.hostName domain is not applied: bootstrap " +
				"user-data is supplied, so the provider does not write cloud-config; " +
				"set fqdn in your user-data")
		} else {
			in.RenderUserData = true
		}
	}

	if in.NetworkData != nil && in.RenderNetwork {
		in.unsupported("spec.network addresses, gateways, DHCP and DNS settings are " +
			"not applied: superseded by bootstrap.cloudInit.networkData")
		in.RenderNetwork = false
	}

	in.SSHKeys = vm.Spec.SSHPublicKeys
	in.SSHPropagation = kvmv1.SSHKeyPropagationNoCloud
	if in.CloudInitSource == kvmv1.CloudInitConfigDrive {
		in.SSHPropagation = kvmv1.SSHKeyPropagationConfigDrive
	}
	if p := m.Spec.SSHKeyPropagation; p != nil {
		if p.Method != "" {
			in.SSHPropagation = p.Method
		}
		in.SSHUsers = p.Users
	}
}

// reservedTagPrefixes may not be set through tags.
var reservedTagPrefixes = []string{"kubevirt.io/", "vm-api.io/"}

func (in *intent) readPlacement(vm *vmapi.VirtualMachine, m *kvmv1.KubeVirtMachine) {
	in.NodeSelector = map[string]string{}
	for k, v := range m.Spec.NodeSelector {
		in.NodeSelector[k] = v
	}
	if fd := vm.Spec.FailureDomain; fd != nil && *fd != "" {
		key := m.Spec.FailureDomainTopologyKey
		if key == "" {
			key = defaultTopology
		}
		if existing, ok := in.NodeSelector[key]; ok && existing != *fd {
			in.invalid("spec.failureDomain %q conflicts with nodeSelector %s=%s on "+
				"the KubeVirtMachine", *fd, key, existing)
		}
		in.NodeSelector[key] = *fd
	}

	if s := vm.Spec.Scheduling; s != nil && s.Spot != nil && *s.Spot {
		in.unsupported("spec.scheduling.spot is not applied: KubeVirt has no spot capacity")
	}

	in.Tags = map[string]string{}
	var bad []string
	for k, v := range vm.Spec.Tags {
		reserved := strings.Contains(k, ".kubevirt.vm-api.io/")
		for _, p := range reservedTagPrefixes {
			reserved = reserved || strings.HasPrefix(k, p)
		}
		if reserved || len(validation.IsQualifiedName(k)) > 0 || len(validation.IsValidLabelValue(v)) > 0 {
			bad = append(bad, k)
			continue
		}
		in.Tags[k] = v
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		in.unsupported("spec.tags %s are not applied: they are not valid Kubernetes "+
			"labels or use a reserved prefix", strings.Join(bad, ", "))
	}
}

// readPowerOffMode is a no-op placeholder kept for symmetry; whether a Soft
// power-off is withheld depends on observed state, see applyObservedPower.
func (in *intent) readPowerOffMode() {}

// applyObservedPower settles the decisions that depend on whether a VMI is
// running. A Soft power-off is withheld only while the machine runs: KubeVirt
// cannot refuse to force a stop, and a hard kill the user ruled out is worse
// than not powering off. A machine already off simply stays off.
//
// Suspending needs a running guest. From a machine that is off, the provider
// does not start it only to freeze it: it stays off, and the request is
// reported as an invalid transition.
func (in *intent) applyObservedPower(running, active bool) {
	in.SoftRefused = running && in.PowerOffMode == vmapi.PowerOpModeSoft &&
		in.PowerState == vmapi.PowerStateOff
	if in.SoftRefused {
		in.Unsupported = append(in.Unsupported, softRefusedMessage)
	}
	in.SuspendBlocked = in.PowerState == vmapi.PowerStateSuspended && !active
}

// softRefusedMessage is reported while a Soft power-off is withheld.
const softRefusedMessage = "spec.powerOffMode Soft is not available: KubeVirt always " +
	"forces a stop after the grace period; the machine was left running"

// desiredOn reports whether the kubevirt.io VM should have a running
// strategy. Call applyObservedPower first.
func (in *intent) desiredOn() bool {
	if in.SuspendBlocked {
		return false
	}
	return in.PowerState != vmapi.PowerStateOff || in.SoftRefused
}
