// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"fmt"
	"net"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubevirtv1 "kubevirt.io/api/core/v1"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// Observation maps the kubevirt.io VM and its VMI onto the vm-api.io status
// contract. Decisions come from the VMI's phase and conditions, which are
// what virt-handler reports about the running guest; the VM's
// printableStatus is a summary that lags, and is used only to name a reason.
// Only the three enum values are ever written to powerState: the generic
// object's status rejects anything else.

// Paused condition reasons set by virt-handler.
const (
	pausedByUser             = "PausedByUser"
	pausedIOError            = "PausedIOError"
	pausedByMigrationMonitor = "PausedByMigrationMonitor"
)

// observeInput is what observation reads.
type observeInput struct {
	Desired     vmapi.PowerState
	SoftRefused bool
	RunStrategy kvmv1.RunStrategy
	VM          *kubevirtv1.VirtualMachine
	VMI         *kubevirtv1.VirtualMachineInstance
	// BootDiskReady reports the boot DataVolume has succeeded.
	BootDiskReady bool
	// BootDiskMessage describes boot disk progress while it is not ready.
	BootDiskMessage string
	// FirstBooted reports a VMI has run at least once (status.firstBootTime).
	FirstBooted bool
	// LastPowerState is the previously observed power state.
	LastPowerState string
	// Interfaces is the portable interfaces in order, with KubeVirt names.
	Interfaces []kvmv1.InterfaceStatus
}

// observation is the contract-facing result.
type observation struct {
	PowerState        string
	Ready             metav1.ConditionStatus
	Reason            reason
	Message           string
	Addresses         []kvmv1.Address
	Metadata          map[string]string
	Running           bool // a VMI is in phase Running
	PausedByUser      bool
	EffectiveFirmware string
}

func vmiCondition(vmi *kubevirtv1.VirtualMachineInstance, t kubevirtv1.VirtualMachineInstanceConditionType) *kubevirtv1.VirtualMachineInstanceCondition {
	if vmi == nil {
		return nil
	}
	for i := range vmi.Status.Conditions {
		if vmi.Status.Conditions[i].Type == t {
			return &vmi.Status.Conditions[i]
		}
	}
	return nil
}

func isFinal(vmi *kubevirtv1.VirtualMachineInstance) bool {
	return vmi != nil && (vmi.Status.Phase == kubevirtv1.Succeeded || vmi.Status.Phase == kubevirtv1.Failed)
}

// vmiActive reports a VMI that exists and has not finished.
func vmiActive(vmi *kubevirtv1.VirtualMachineInstance) bool {
	return vmi != nil && vmi.DeletionTimestamp == nil && !isFinal(vmi)
}

func migrating(vmi *kubevirtv1.VirtualMachineInstance) bool {
	return vmi != nil && vmi.Status.MigrationState != nil && !vmi.Status.MigrationState.Completed
}

// observe maps the inputs to the contract. Rows are evaluated top-down and
// the first match wins, exactly as tabulated in the spec (FR-B6.2).
func observe(in observeInput) observation {
	o := observation{Metadata: metadata(in.VM, in.VMI)}
	vmi := in.VMI
	running := vmi != nil && vmi.DeletionTimestamp == nil && vmi.Status.Phase == kubevirtv1.Running
	o.Running = running
	printable := kubevirtv1.VirtualMachinePrintableStatus("")
	if in.VM != nil {
		printable = in.VM.Status.PrintableStatus
	}
	paused := vmiCondition(vmi, kubevirtv1.VirtualMachineInstancePaused)
	isPaused := running && paused != nil && paused.Status == corev1.ConditionTrue
	desiredOff := in.Desired == vmapi.PowerStateOff ||
		(in.Desired == vmapi.PowerStateSuspended && !vmiActive(vmi))

	set := func(power string, status metav1.ConditionStatus, r reason, msg string) observation {
		o.PowerState, o.Ready, o.Reason, o.Message = power, status, r, msg
		return o
	}
	on, off, susp := string(vmapi.PowerStateOn), string(vmapi.PowerStateOff), string(vmapi.PowerStateSuspended)
	t, f := metav1.ConditionTrue, metav1.ConditionFalse

	if running {
		o.Addresses = addresses(vmi, in.Interfaces)
		o.EffectiveFirmware = effectiveFirmware(vmi)
	}

	switch {
	case in.VM != nil && in.VM.DeletionTimestamp != nil:
		return set(in.LastPowerState, f, reasonDeleting, "the KubeVirt VirtualMachine is being deleted")

	case !in.FirstBooted && !running && (in.VM == nil || !in.BootDiskReady ||
		printable == kubevirtv1.VirtualMachineStatusWaitingForVolumeBinding):
		msg := "creating the KubeVirt VirtualMachine"
		if in.VM != nil {
			msg = in.BootDiskMessage
			if msg == "" {
				msg = "waiting for the boot disk"
			}
		}
		return set("", f, reasonProvisioning, msg)

	case !running && (printable == kubevirtv1.VirtualMachineStatusPvcNotFound ||
		printable == kubevirtv1.VirtualMachineStatusDataVolumeError):
		return set(off, f, reasonStorageNotReady, fmt.Sprintf("KubeVirt reports %s", printable))

	case vmi != nil && vmi.DeletionTimestamp != nil && !isFinal(vmi):
		// The VMI is being torn down: the guest runs until it is gone.
		return set(on, f, reasonStopping, "shutting down")

	case isPaused && paused.Reason == pausedIOError:
		return set(susp, f, reasonPausedIOError, "the guest was paused by an I/O error: "+paused.Message)

	case running && (isPaused && paused.Reason == pausedByMigrationMonitor || migrating(vmi)):
		return set(on, t, reasonMigrating, "the machine is live-migrating")

	case isPaused:
		o.PausedByUser = paused.Reason == pausedByUser || paused.Reason == ""
		if in.Desired == vmapi.PowerStateSuspended {
			return set(susp, t, reasonSuspended,
				"paused: vCPUs are frozen, but the pod and its memory and node resources are held")
		}
		return set(susp, f, reasonResuming, "unpausing")

	case running && in.Desired == vmapi.PowerStateOff && in.SoftRefused:
		return set(on, t, reasonRunning, "running; a Soft power-off is not performed (see UpToDate)")

	case running && in.Desired == vmapi.PowerStateOff:
		return set(on, f, reasonStopping, "shutting down")

	case running:
		if c := vmiCondition(vmi, kubevirtv1.VirtualMachineInstanceReady); c != nil && c.Status == corev1.ConditionTrue {
			return set(on, t, reasonRunning, "running")
		}
		return set(on, f, reasonNotReady, "running, but KubeVirt does not report the VMI ready")

	case (vmi == nil || isFinal(vmi)) && desiredOff:
		return set(off, t, reasonStopped, "stopped")

	case syncFailed(vmi) != "":
		return set(off, f, reasonProviderError, "KubeVirt cannot start the machine: "+syncFailed(vmi))

	case vmi == nil && printable == kubevirtv1.VirtualMachineStatusCrashLoopBackOff:
		msg := "the machine fails to start"
		if in.VM.Status.StartFailure != nil {
			sf := in.VM.Status.StartFailure
			msg = fmt.Sprintf("the machine failed to start %d times", sf.ConsecutiveFailCount)
			if sf.RetryAfterTimestamp != nil {
				msg += "; KubeVirt retries after " + sf.RetryAfterTimestamp.UTC().Format("2006-01-02T15:04:05Z")
			}
		}
		return set(off, f, reasonProviderError, msg)

	case vmi != nil && vmi.Status.Phase == kubevirtv1.Succeeded && in.RunStrategy == kvmv1.RunStrategyRerunOnFailure:
		return set(off, f, reasonGuestShutdown, "the guest shut itself down; with runStrategy "+
			"RerunOnFailure KubeVirt does not restart it. Set powerState PoweredOff then PoweredOn, "+
			"or use runStrategy Always")

	case printable == kubevirtv1.VirtualMachineStatusUnschedulable || unschedulable(vmi):
		return set(off, f, reasonWaitingForCapacity, "no node can run the machine: "+unschedulableMessage(vmi))

	case vmi == nil || isFinal(vmi) || vmi.Status.Phase == kubevirtv1.Pending ||
		vmi.Status.Phase == kubevirtv1.Scheduling || vmi.Status.Phase == kubevirtv1.Scheduled ||
		vmi.Status.Phase == kubevirtv1.VmPhaseUnset:
		return set(off, f, reasonStarting, "starting")
	}
	return set("", metav1.ConditionUnknown, reasonUnknown, fmt.Sprintf("VMI phase %q", vmi.Status.Phase))
}

// syncFailed returns virt-handler's message when it could not start the
// domain, for example a device the host's QEMU does not support. Without it
// the only visible symptom is a growing restart count.
func syncFailed(vmi *kubevirtv1.VirtualMachineInstance) string {
	if vmi == nil || vmi.Status.Phase == kubevirtv1.Running {
		return ""
	}
	if c := vmiCondition(vmi, kubevirtv1.VirtualMachineInstanceSynchronized); c != nil &&
		c.Status == corev1.ConditionFalse && c.Message != "" {
		return c.Message
	}
	return ""
}

func unschedulable(vmi *kubevirtv1.VirtualMachineInstance) bool {
	c := vmiCondition(vmi, kubevirtv1.VirtualMachineInstanceConditionType(corev1.PodScheduled))
	return c != nil && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable
}

func unschedulableMessage(vmi *kubevirtv1.VirtualMachineInstance) string {
	if c := vmiCondition(vmi, kubevirtv1.VirtualMachineInstanceConditionType(corev1.PodScheduled)); c != nil {
		return c.Message
	}
	return "KubeVirt reports the machine unschedulable"
}

// addresses reports one InternalIP per address on each VMI interface,
// attributed to its portable interface, skipping IPv6 link-local addresses.
func addresses(vmi *kubevirtv1.VirtualMachineInstance, ifaces []kvmv1.InterfaceStatus) []kvmv1.Address {
	byKubeVirt := map[string]kubevirtv1.VirtualMachineInstanceNetworkInterface{}
	for _, s := range vmi.Status.Interfaces {
		byKubeVirt[s.Name] = s
	}
	var out []kvmv1.Address
	seen := map[string]bool{}
	for _, iface := range ifaces {
		s, ok := byKubeVirt[iface.KubeVirtName]
		if !ok {
			continue
		}
		ips := s.IPs
		if len(ips) == 0 && s.IP != "" {
			ips = []string{s.IP}
		}
		for _, a := range ips {
			ip := net.ParseIP(a)
			if ip == nil || ip.IsLinkLocalUnicast() || seen[iface.Name+"/"+a] {
				continue
			}
			seen[iface.Name+"/"+a] = true
			out = append(out, kvmv1.Address{Interface: iface.Name, Type: string(vmapi.VirtualMachineAddressInternalIP), Address: a})
		}
	}
	return out
}

func effectiveFirmware(vmi *kubevirtv1.VirtualMachineInstance) string {
	if fw := vmi.Spec.Domain.Firmware; fw != nil && fw.Bootloader != nil && fw.Bootloader.EFI != nil {
		return string(vmapi.FirmwareTypeUEFI)
	}
	return string(vmapi.FirmwareTypeBIOS)
}

// metadata is the providerMetadata map.
func metadata(vm *kubevirtv1.VirtualMachine, vmi *kubevirtv1.VirtualMachineInstance) map[string]string {
	md := map[string]string{}
	if vm != nil {
		if vm.Status.PrintableStatus != "" {
			md["kubevirt.io/printable-status"] = string(vm.Status.PrintableStatus)
		}
		if r := vm.Status.InstancetypeRef; r != nil && r.ControllerRevisionRef != nil && r.ControllerRevisionRef.Name != "" {
			md["kubevirt.io/instancetype-revision"] = r.ControllerRevisionRef.Name
		}
	}
	if vmi != nil {
		if vmi.Status.NodeName != "" {
			md["kubevirt.io/node"] = vmi.Status.NodeName
		}
		agent := vmiCondition(vmi, kubevirtv1.VirtualMachineInstanceAgentConnected)
		connected := agent != nil && agent.Status == corev1.ConditionTrue
		md["kubevirt.io/agent-connected"] = strconv.FormatBool(connected)
		if connected && vmi.Status.GuestOSInfo.PrettyName != "" {
			md["kubevirt.io/guest-os"] = vmi.Status.GuestOSInfo.PrettyName
		}
		if migrating(vmi) && vmi.Status.MigrationState.TargetNode != "" {
			md["kubevirt.io/migration-target-node"] = vmi.Status.MigrationState.TargetNode
		}
	}
	if len(md) == 0 {
		return nil
	}
	return md
}

// providerID is the contract's stable machine identifier.
func providerID(namespace, vmName string) string {
	return "kubevirt://" + namespace + "/" + vmName
}
