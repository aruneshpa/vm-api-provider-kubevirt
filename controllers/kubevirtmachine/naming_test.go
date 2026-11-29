// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"math/rand"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

const uid = "11111111-2222-3333-4444-555555555555"

func TestNamesAreDNSLabelsAndStable(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := "abcXYZ019-._~é漢 "
	for i := 0; i < 2000; i++ {
		n := 1 + rng.Intn(120)
		var b strings.Builder
		for j := 0; j < n; j++ {
			b.WriteString(string([]rune(alphabet)[rng.Intn(len([]rune(alphabet)))]))
		}
		raw := b.String()
		vm := vmNameFor("m"+raw, uid)
		names := []string{vm, bootDiskName(vm, uid), dataDiskName(vm, uid, raw), cloudInitSecretName(vm, uid),
			sshSecretName(vm, uid), kubevirtIfaceName("x" + raw), kubevirtDiskVolumeName(raw)}
		for _, got := range names {
			if !isDNSLabel(got) {
				t.Fatalf("not a DNS label: %q (from %q)", got, raw)
			}
		}
		if first, again := dataDiskName(vm, uid, raw), dataDiskName(vm, uid, raw); first != again {
			t.Fatal("unstable")
		}
	}
}

func TestNamingEdgeCases(t *testing.T) {
	long := strings.Repeat("a", 63)
	vm := vmNameFor(long, uid)
	if vm != long {
		t.Fatalf("a valid 63-character name is kept: %q", vm)
	}
	boot, data := bootDiskName(vm, uid), dataDiskName(vm, uid, "data")
	if boot == data || boot == vm || data == vm {
		t.Fatalf("suffixes collide on a 63-character VM name: %q %q", boot, data)
	}
	if dataDiskName("vm", uid, "boot") == bootDiskName("vm", uid) {
		t.Fatal("a data disk named boot collides with the boot disk")
	}
	if dataDiskName("vm", uid, "Data_1") == dataDiskName("vm", uid, "data-1") {
		t.Fatal("names that sanitize alike collide")
	}
	if got := dataDiskName("vm", uid, "data"); got != "vm-disk-data" {
		t.Fatalf("a clean name is kept readable: %q", got)
	}
	if got := vmNameFor("web.01", uid); !isDNSLabel(got) || !strings.HasPrefix(got, "web-01-") {
		t.Fatalf("a dotted name is sanitized and hashed: %q", got)
	}
}

func TestDeterministicMAC(t *testing.T) {
	a, b := deterministicMAC(uid, "eth0"), deterministicMAC(uid, "eth1")
	if a == b || a != deterministicMAC(uid, "eth0") || !strings.HasPrefix(a, "02:") {
		t.Fatalf("MACs must be stable, distinct and locally administered: %s %s", a, b)
	}
}

func TestLabelValue(t *testing.T) {
	short := "web"
	if got := labelValue(short); got != short {
		t.Fatalf("a short name must pass through: got %q", got)
	}
	exact := strings.Repeat("a", 63)
	if got := labelValue(exact); got != exact {
		t.Fatalf("a 63-character name must pass through: got %q", got)
	}
	// Names that differ only after the cut must still differ, and a cut that
	// lands on '-' or '.' must not leave it at the end.
	a := strings.Repeat("a", 56) + "-.bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"
	b := strings.Repeat("a", 56) + "-.bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2"
	la, lb := labelValue(a), labelValue(b)
	for _, l := range []string{la, lb} {
		if errs := validation.IsValidLabelValue(l); len(errs) > 0 {
			t.Fatalf("%q is not a valid label value: %v", l, errs)
		}
	}
	if la == lb {
		t.Fatalf("distinct long names collided: %q", la)
	}
	if labelValue(a) != la {
		t.Fatal("labelValue must be deterministic")
	}
}
