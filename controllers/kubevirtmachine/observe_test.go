// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubevirtv1 "kubevirt.io/api/core/v1"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

func vmWith(printable kubevirtv1.VirtualMachinePrintableStatus) *kubevirtv1.VirtualMachine {
	vm := &kubevirtv1.VirtualMachine{}
	vm.Status.PrintableStatus = printable
	return vm
}

func vmiIn(phase kubevirtv1.VirtualMachineInstancePhase, conds ...kubevirtv1.VirtualMachineInstanceCondition) *kubevirtv1.VirtualMachineInstance {
	vmi := &kubevirtv1.VirtualMachineInstance{}
	vmi.Status.Phase = phase
	vmi.Status.Conditions = conds
	return vmi
}

func cond(t kubevirtv1.VirtualMachineInstanceConditionType, s corev1.ConditionStatus, reason string) kubevirtv1.VirtualMachineInstanceCondition {
	return kubevirtv1.VirtualMachineInstanceCondition{Type: t, Status: s, Reason: reason}
}

var readyTrue = cond(kubevirtv1.VirtualMachineInstanceReady, corev1.ConditionTrue, "")

// TestObserveTable has one case per FR-B6.2 row, in order.
func TestObserveTable(t *testing.T) {
	deleting := vmWith(kubevirtv1.VirtualMachineStatusRunning)
	deleting.DeletionTimestamp = &metav1.Time{}
	migratingVMI := vmiIn(kubevirtv1.Running, readyTrue)
	migratingVMI.Status.MigrationState = &kubevirtv1.VirtualMachineInstanceMigrationState{TargetNode: "n2"}
	crashing := vmWith(kubevirtv1.VirtualMachineStatusCrashLoopBackOff)
	crashing.Status.StartFailure = &kubevirtv1.VirtualMachineStartFailure{ConsecutiveFailCount: 3}

	cases := []struct {
		name   string
		in     observeInput
		power  string
		status metav1.ConditionStatus
		reason reason
	}{
		{"deleting", observeInput{VM: deleting, LastPowerState: "PoweredOn"}, "PoweredOn", "False", reasonDeleting},
		{"provisioning: no VM", observeInput{}, "", "False", reasonProvisioning},
		{"provisioning: boot disk importing", observeInput{VM: vmWith(kubevirtv1.VirtualMachineStatusProvisioning)}, "", "False", reasonProvisioning},
		{"storage not ready", observeInput{VM: vmWith(kubevirtv1.VirtualMachineStatusDataVolumeError), BootDiskReady: true}, "PoweredOff", "False", reasonStorageNotReady},
		{"I/O-error pause", observeInput{VM: vmWith(kubevirtv1.VirtualMachineStatusPaused), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Running, cond(kubevirtv1.VirtualMachineInstancePaused, corev1.ConditionTrue, pausedIOError))},
			"Suspended", "False", reasonPausedIOError},
		{"migration-monitor pause", observeInput{VM: vmWith(kubevirtv1.VirtualMachineStatusRunning), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Running, cond(kubevirtv1.VirtualMachineInstancePaused, corev1.ConditionTrue, pausedByMigrationMonitor))},
			"PoweredOn", "True", reasonMigrating},
		{"migrating", observeInput{VM: vmWith(kubevirtv1.VirtualMachineStatusMigrating), BootDiskReady: true, VMI: migratingVMI},
			"PoweredOn", "True", reasonMigrating},
		{"suspended as asked", observeInput{Desired: vmapi.PowerStateSuspended, VM: vmWith(kubevirtv1.VirtualMachineStatusPaused), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Running, cond(kubevirtv1.VirtualMachineInstancePaused, corev1.ConditionTrue, pausedByUser))},
			"Suspended", "True", reasonSuspended},
		{"resuming", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusPaused), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Running, cond(kubevirtv1.VirtualMachineInstancePaused, corev1.ConditionTrue, pausedByUser))},
			"Suspended", "False", reasonResuming},
		{"Soft power-off withheld", observeInput{Desired: vmapi.PowerStateOff, SoftRefused: true, VM: vmWith(kubevirtv1.VirtualMachineStatusRunning),
			BootDiskReady: true, VMI: vmiIn(kubevirtv1.Running, readyTrue)}, "PoweredOn", "True", reasonRunning},
		{"VMI terminating", observeInput{Desired: vmapi.PowerStateOff, VM: vmWith(kubevirtv1.VirtualMachineStatusStopping),
			BootDiskReady: true, FirstBooted: true, VMI: terminating()}, "PoweredOn", "False", reasonStopping},
		{"stopping", observeInput{Desired: vmapi.PowerStateOff, VM: vmWith(kubevirtv1.VirtualMachineStatusStopping),
			BootDiskReady: true, VMI: vmiIn(kubevirtv1.Running, readyTrue)}, "PoweredOn", "False", reasonStopping},
		{"running", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusRunning),
			BootDiskReady: true, VMI: vmiIn(kubevirtv1.Running, readyTrue)}, "PoweredOn", "True", reasonRunning},
		{"running, not ready", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusRunning),
			BootDiskReady: true, VMI: vmiIn(kubevirtv1.Running)}, "PoweredOn", "False", reasonNotReady},
		{"stopped as asked", observeInput{Desired: vmapi.PowerStateOff, VM: vmWith(kubevirtv1.VirtualMachineStatusStopped), BootDiskReady: true},
			"PoweredOff", "True", reasonStopped},
		{"suspend asked while off", observeInput{Desired: vmapi.PowerStateSuspended, VM: vmWith(kubevirtv1.VirtualMachineStatusStopped), BootDiskReady: true},
			"PoweredOff", "True", reasonStopped},
		{"crash loop", observeInput{Desired: vmapi.PowerStateOn, VM: crashing, BootDiskReady: true, FirstBooted: true},
			"PoweredOff", "False", reasonProviderError},
		{"domain cannot start", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusStarting), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Scheduled, cond(kubevirtv1.VirtualMachineInstanceSynchronized, corev1.ConditionFalse, "Synchronizing"))},
			"PoweredOff", "False", reasonStarting},
		{"guest shutdown under RerunOnFailure", observeInput{Desired: vmapi.PowerStateOn, RunStrategy: kvmv1.RunStrategyRerunOnFailure,
			VM: vmWith(kubevirtv1.VirtualMachineStatusStopped), BootDiskReady: true, VMI: vmiIn(kubevirtv1.Succeeded)},
			"PoweredOff", "False", reasonGuestShutdown},
		{"unschedulable", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusStarting), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Scheduling, cond(kubevirtv1.VirtualMachineInstanceConditionType(corev1.PodScheduled),
				corev1.ConditionFalse, corev1.PodReasonUnschedulable))},
			"PoweredOff", "False", reasonWaitingForCapacity},
		{"starting", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusStarting), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Scheduled)}, "PoweredOff", "False", reasonStarting},
		{"unknown", observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusUnknown), BootDiskReady: true,
			VMI: vmiIn(kubevirtv1.Unknown)}, "", "Unknown", reasonUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := observe(tc.in)
			if o.PowerState != tc.power || o.Ready != tc.status || o.Reason != tc.reason {
				t.Fatalf("got %q %s/%s (%s), want %q %s/%s", o.PowerState, o.Ready, o.Reason, o.Message,
					tc.power, tc.status, tc.reason)
			}
		})
	}
}

func terminating() *kubevirtv1.VirtualMachineInstance {
	vmi := vmiIn(kubevirtv1.Running, readyTrue)
	vmi.DeletionTimestamp = &metav1.Time{}
	return vmi
}

func TestSyncFailureIsReported(t *testing.T) {
	c := cond(kubevirtv1.VirtualMachineInstanceSynchronized, corev1.ConditionFalse, "Synchronizing")
	c.Message = "unsupported configuration: QEMU does not support TPM model tpm-crb"
	o := observe(observeInput{Desired: vmapi.PowerStateOn, VM: vmWith(kubevirtv1.VirtualMachineStatusStarting),
		BootDiskReady: true, VMI: vmiIn(kubevirtv1.Scheduled, c)})
	if o.Reason != reasonProviderError || !strings.Contains(o.Message, "tpm-crb") {
		t.Fatalf("got %s %q", o.Reason, o.Message)
	}
}

func TestAddresses(t *testing.T) {
	vmi := vmiIn(kubevirtv1.Running, readyTrue)
	vmi.Status.Interfaces = []kubevirtv1.VirtualMachineInstanceNetworkInterface{
		{Name: "storage", IPs: []string{"192.168.50.10", "fe80::1", "192.168.50.10"}},
		{Name: "primary", IP: "10.244.0.7"},
		{Name: "unknown", IP: "1.2.3.4"},
	}
	got := addresses(vmi, []kvmv1.InterfaceStatus{
		{Name: "primary", KubeVirtName: "primary"}, {Name: "storage", KubeVirtName: "storage"},
	})
	want := []kvmv1.Address{
		{Interface: "primary", Type: "InternalIP", Address: "10.244.0.7"},
		{Interface: "storage", Type: "InternalIP", Address: "192.168.50.10"},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
}

func TestUpToDatePrecedence(t *testing.T) {
	is := issues{}
	is.add(reasonResizing, "growing")
	is.add(reasonUnsupportedByProvider, "spot")
	is.add(reasonRequiresPowerOff, "restart")
	c := upToDateCondition(is)
	if c.Reason != string(reasonUnsupportedByProvider) || c.Message != "spot; restart; growing" {
		t.Fatalf("got %s %q", c.Reason, c.Message)
	}
	if c := upToDateCondition(nil); c.Status != metav1.ConditionTrue || c.Reason != string(reasonApplied) {
		t.Fatal("no issues is Applied")
	}
	is.add(reasonNameConflict, "taken")
	if b, ok := is.blockingIssue(); !ok || b.Reason != reasonNameConflict {
		t.Fatal("a name conflict blocks")
	}
}

// TestConditionsAreBuiltInOneFile enforces that only conditions.go constructs
// a metav1.Condition, so the reason vocabulary cannot drift.
func TestConditionsAreBuiltInOneFile(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || n == "conditions.go" {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(node ast.Node) bool {
			if cl, ok := node.(*ast.CompositeLit); ok {
				if sel, ok := cl.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Condition" {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "metav1" {
						t.Errorf("%s constructs a metav1.Condition; build it in conditions.go", fset.Position(cl.Pos()))
					}
				}
			}
			return true
		})
	}
}

func TestClassify(t *testing.T) {
	cases := map[string]struct {
		err     error
		reason  reason
		invalid bool
	}{
		"webhook denial":       {forbidden(`admission webhook "virtualmachine-validator.kubevirt.io" denied the request: bad`), reasonInvalidConfiguration, true},
		"rbac":                 {forbidden(`virtualmachines.kubevirt.io is forbidden: User "x" cannot create`), reasonUnauthorized, false},
		"quota exceeded":       {forbidden(`exceeded quota: storage, requested: requests.storage=10Gi, used: requests.storage=95Gi, limited: requests.storage=100Gi`), reasonWaitingForCapacity, false},
		"quota needs requests": {forbidden(`failed quota: compute: must specify limits.memory`), reasonInvalidConfiguration, false},
	}
	for name, tc := range cases {
		r, inv := classify(tc.err)
		if r != tc.reason || inv != tc.invalid {
			t.Errorf("%s: got %s %v", name, r, inv)
		}
	}
}

func forbidden(msg string) error {
	return apierrors.NewForbidden(schema.GroupResource{Group: "kubevirt.io", Resource: "virtualmachines"}, "x", errors.New(msg))
}

// TestKubeVirtLagging pins the generation semantics found on a real cluster:
// observedGeneration is the generation the running VMI was started from, and
// it stays behind after any change that needs a restart. Reading it as "not
// yet observed" reported Pending until the next power cycle.
func TestKubeVirtLagging(t *testing.T) {
	vm := func(gen, observed, desired int64) *kubevirtv1.VirtualMachine {
		v := &kubevirtv1.VirtualMachine{}
		v.Generation = gen
		v.Status.ObservedGeneration, v.Status.DesiredGeneration = observed, desired
		return v
	}
	cases := map[string]struct {
		vm   *kubevirtv1.VirtualMachine
		vmi  bool
		want bool
	}{
		"synced, VMI started from an older generation": {vm(6, 1, 6), true, false},
		"virt-controller has not synced the latest":    {vm(6, 1, 5), true, true},
		"never synced":  {vm(1, 0, 0), true, false},
		"fully in step": {vm(3, 3, 3), true, false},
		// Observed on KubeVirt v1.10: run, stop, then edit while stopped
		// leaves generation 5 with desiredGeneration 4.
		"edited while stopped": {vm(5, 4, 4), false, false},
	}
	for name, tc := range cases {
		if got := kubevirtLagging(tc.vm, tc.vmi); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
