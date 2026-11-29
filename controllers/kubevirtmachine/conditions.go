// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// Every condition this provider writes is built in this file. A condition is
// the only account an object gives of itself, so the reason vocabulary lives
// in one place and cannot drift between call sites.

// Condition types on the vm-api.io status contract.
const (
	condInfrastructureReady = "InfrastructureReady"
	condUpToDate            = "UpToDate"
)

// reason is a condition reason.
type reason string

// InfrastructureReady reasons.
const (
	reasonNotLinked          reason = "NotLinked"
	reasonParentMissing      reason = "ParentMissing"
	reasonNotMutual          reason = "NotMutual"
	reasonProvisioning       reason = "Provisioning"
	reasonStorageNotReady    reason = "StorageNotReady"
	reasonDeleting           reason = "Deleting"
	reasonStopped            reason = "Stopped"
	reasonStarting           reason = "Starting"
	reasonStopping           reason = "Stopping"
	reasonRunning            reason = "Running"
	reasonNotReady           reason = "NotReady"
	reasonSuspended          reason = "Suspended"
	reasonResuming           reason = "Resuming"
	reasonPausedIOError      reason = "PausedIOError"
	reasonMigrating          reason = "Migrating"
	reasonGuestShutdown      reason = "GuestShutdown"
	reasonWaitingForCapacity reason = "WaitingForCapacity"
	reasonProviderError      reason = "ProviderError"
	reasonDiskLost           reason = "DiskLost"
	reasonUnknown            reason = "Unknown"
)

// Reasons shared by both conditions, and UpToDate reasons, in precedence
// order: when several apply, UpToDate reports the first.
const (
	reasonUnauthorized           reason = "Unauthorized"
	reasonInvalidConfiguration   reason = "InvalidConfiguration"
	reasonReferenceNotFound      reason = "ReferenceNotFound"
	reasonNameConflict           reason = "NameConflict"
	reasonUnsupportedByProvider  reason = "UnsupportedByProvider"
	reasonInvalidPowerTransition reason = "InvalidPowerTransition"
	reasonRequiresPowerOff       reason = "RequiresPowerOff"
	reasonDiskProvisioning       reason = "DiskProvisioning"
	reasonResizing               reason = "Resizing"
	reasonModifying              reason = "Modifying"
	reasonPending                reason = "Pending"
	reasonApplied                reason = "Applied"
	reasonNotObserved            reason = "NotObserved"
)

// upToDatePrecedence orders UpToDate reasons, most important first.
var upToDatePrecedence = []reason{
	reasonUnauthorized,
	reasonInvalidConfiguration,
	reasonReferenceNotFound,
	reasonNameConflict,
	reasonUnsupportedByProvider,
	reasonInvalidPowerTransition,
	reasonWaitingForCapacity,
	reasonRequiresPowerOff,
	reasonDiskProvisioning,
	reasonResizing,
	reasonModifying,
	reasonPending,
}

// blocking reasons stop the provider from creating or changing the machine.
var blocking = map[reason]bool{
	reasonUnauthorized:         true,
	reasonInvalidConfiguration: true,
	reasonReferenceNotFound:    true,
	reasonNameConflict:         true,
	reasonDiskLost:             true,
}

// issue is one reason the spec is not fully applied.
type issue struct {
	Reason  reason
	Message string
}

// issues collects issues during a reconcile.
type issues []issue

func (is *issues) add(r reason, format string, args ...any) {
	*is = append(*is, issue{Reason: r, Message: fmt.Sprintf(format, args...)})
}

// has reports whether any issue has reason r.
func (is issues) has(r reason) bool {
	for _, i := range is {
		if i.Reason == r {
			return true
		}
	}
	return false
}

// blockingIssue returns the most important blocking issue, if any.
func (is issues) blockingIssue() (issue, bool) {
	for _, r := range upToDatePrecedence {
		for _, i := range is {
			if i.Reason == r && blocking[r] {
				return i, true
			}
		}
	}
	for _, i := range is {
		if blocking[i.Reason] {
			return i, true
		}
	}
	return issue{}, false
}

// maxMessage bounds a condition message.
const maxMessage = 2000

// upToDateCondition summarizes issues by precedence. The reason is the most
// important one; the message lists every issue, most important first, so no
// gap hides behind a count on the portable object.
func upToDateCondition(is issues) metav1.Condition {
	if len(is) == 0 {
		return metav1.Condition{
			Type: condUpToDate, Status: metav1.ConditionTrue,
			Reason: string(reasonApplied), Message: "everything requested has been applied",
		}
	}
	first := is[0]
	found := false
	for _, r := range upToDatePrecedence {
		for _, i := range is {
			if i.Reason == r {
				first, found = i, true
				break
			}
		}
		if found {
			break
		}
	}
	ordered := []string{first.Message}
	seen := map[string]bool{first.Message: true}
	for _, r := range append(upToDatePrecedence, reasonProviderError) {
		for _, i := range is {
			if i.Reason == r && !seen[i.Message] {
				ordered, seen[i.Message] = append(ordered, i.Message), true
			}
		}
	}
	for _, i := range is {
		if !seen[i.Message] {
			ordered, seen[i.Message] = append(ordered, i.Message), true
		}
	}
	msg := strings.Join(ordered, "; ")
	if len(msg) > maxMessage {
		msg = msg[:maxMessage-3] + "..."
	}
	return metav1.Condition{
		Type: condUpToDate, Status: metav1.ConditionFalse,
		Reason: string(first.Reason), Message: msg,
	}
}

// notObservedUpToDate is UpToDate before the machine has been compared with
// what the portable object asks for.
func notObservedUpToDate() metav1.Condition {
	return metav1.Condition{
		Type: condUpToDate, Status: metav1.ConditionUnknown,
		Reason:  string(reasonNotObserved),
		Message: "what the portable object asks for has not been compared with the machine",
	}
}

// readyCondition builds InfrastructureReady.
func readyCondition(status metav1.ConditionStatus, r reason, message string) metav1.Condition {
	return metav1.Condition{
		Type: condInfrastructureReady, Status: status, Reason: string(r), Message: message,
	}
}

// setConditions writes conditions onto the machine's status in memory.
func setConditions(m *kvmv1.KubeVirtMachine, conds ...metav1.Condition) {
	for _, c := range conds {
		c.ObservedGeneration = m.Generation
		meta.SetStatusCondition(&m.Status.Conditions, c)
	}
	m.Status.ObservedGeneration = m.Generation
}
