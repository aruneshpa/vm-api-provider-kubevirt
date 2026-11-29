// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// Child names are deterministic and computed only from the KubeVirtMachine's
// name and UID, so a reconcile that lost its status write finds exactly the
// objects an earlier one created. Every name is a DNS-1123 label.

const maxLabel = 63

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// hash5 is a short, stable digest used to keep shortened names unique.
func hash5(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:5]
}

// isDNSLabel reports whether s is a valid DNS-1123 label.
func isDNSLabel(s string) bool {
	return len(s) <= maxLabel && dnsLabel.MatchString(s)
}

// sanitize lowercases s and replaces anything outside [a-z0-9-] with '-',
// trimming leading and trailing dashes. It reports whether s changed.
func sanitize(s string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	return out, out != s
}

// truncate shortens s to at most n characters without leaving a trailing dash.
func truncate(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.TrimRight(s, "-")
}

// vmNameFor returns the kubevirt.io VirtualMachine name for a machine.
func vmNameFor(machineName, uid string) string {
	if isDNSLabel(machineName) {
		return machineName
	}
	s, _ := sanitize(machineName)
	return truncate(s, maxLabel-6) + "-" + hash5(uid)
}

// withSuffix appends suffix to prefix, shortening prefix (and marking the
// shortening with a hash of uid) so the result fits in a DNS label.
func withSuffix(prefix, suffix, uid string) string {
	if len(prefix)+len(suffix) <= maxLabel {
		return prefix + suffix
	}
	return truncate(prefix, maxLabel-len(suffix)-6) + "-" + hash5(uid) + suffix
}

// componentName sanitizes a portable name (a disk or interface) for use
// inside a child name. A name changed by sanitizing, or too long to keep, is
// suffixed with a hash of the original so two portable names never collide.
func componentName(name string, maxLen int) string {
	s, changed := sanitize(name)
	if s == "" || changed || len(s) > maxLen {
		return truncate(s, maxLen-6) + "-" + hash5(name)
	}
	return s
}

// bootDiskName is the DataVolume and PVC name of the boot disk.
func bootDiskName(vmName, uid string) string {
	return withSuffix(vmName, "-boot", uid)
}

// dataDiskName is the DataVolume and PVC name of a data disk. The "disk-"
// infix keeps a data disk named "boot" from colliding with the boot disk.
func dataDiskName(vmName, uid, disk string) string {
	return withSuffix(vmName, "-disk-"+componentName(disk, 40), uid)
}

// cloudInitSecretName is the derived Secret carrying userdata and networkdata.
func cloudInitSecretName(vmName, uid string) string {
	return withSuffix(vmName, "-cloudinit", uid)
}

// sshSecretName is the derived Secret carrying SSH public keys.
func sshSecretName(vmName, uid string) string {
	return withSuffix(vmName, "-ssh", uid)
}

// labelValue makes s usable as a label value. Kubernetes object names may be
// up to 253 characters, label values only 63. A longer name keeps a readable
// prefix and gains a hash of the whole name, so distinct names stay distinct.
// Nothing maps such a value back to a name: it is for selection and display.
// The KubeVirtMachine's own name needs no hashing, because its CRD limits it
// to 63 characters, which keeps the machine label usable by the watches.
func labelValue(s string) string {
	if len(s) <= maxLabel {
		return s
	}
	return strings.TrimRight(s[:maxLabel-6], "-.") + "-" + hash5(s)
}

// kubevirtIfaceName is the KubeVirt interface and network name for a portable
// interface.
func kubevirtIfaceName(portable string) string {
	return componentName(portable, maxLabel)
}

// kubevirtDiskVolumeName is the volume and disk name inside the kubevirt.io VM.
func kubevirtDiskVolumeName(portable string) string {
	return "disk-" + componentName(portable, 50)
}

// Volume names reserved inside the kubevirt.io VM.
const (
	bootVolumeName      = "boot"
	cloudInitVolumeName = "cloudinit"
)
