// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package kubevirtmachine reconciles a KubeVirtMachine: it builds a
// kubevirt.io VirtualMachine, its DataVolumes and its cloud-init Secrets from
// a portable vm-api.io VirtualMachine, drives its power state, and reports
// what it observes on the vm-api.io status contract.
package kubevirtmachine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
	"github.com/vm-api/vm-api-provider-kubevirt/internal/kubevirt"
)

// fieldOwner is the server-side apply field manager for the kubevirt.io VM.
const fieldOwner = client.FieldOwner("vm-api-provider-kubevirt")

const (
	// rejectRetry is how long a payload the platform rejected as invalid is
	// held back. It is retried after this even unchanged, because some
	// rejections depend on cluster state rather than on the payload: a
	// feature gate, KubeVirt configuration, or a MAC pool collision.
	rejectRetry = 15 * time.Minute

	backoffBase = 30 * time.Second
	backoffMax  = 15 * time.Minute

	// convergePoll bounds how long a converging machine waits for an event.
	convergePoll = 30 * time.Second
)

// +kubebuilder:rbac:groups=infrastructure.kubevirt.vm-api.io,resources=kubevirtmachines,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.kubevirt.vm-api.io,resources=kubevirtmachines/status;kubevirtmachines/finalizers,verbs=get;update;patch
// +kubebuilder:rbac:groups=vm-api.io,resources=virtualmachines,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=vm-api.io,resources=virtualmachines/status;virtualmachines/finalizers,verbs=get;update;patch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances,verbs=get;list;watch
// +kubebuilder:rbac:groups=subresources.kubevirt.io,resources=virtualmachines/stop;virtualmachineinstances/pause;virtualmachineinstances/unpause,verbs=update
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datavolumes,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=datasources,verbs=get;list;watch
// +kubebuilder:rbac:groups=instancetype.kubevirt.io,resources=virtualmachineclusterinstancetypes;virtualmachineinstancetypes;virtualmachineclusterpreferences;virtualmachinepreferences,verbs=get;list;watch
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update

// Reconciler reconciles a KubeVirtMachine.
type Reconciler struct {
	client.Client

	// APIReader reads uncached: Secrets, and live re-reads that must not
	// trust a lagging cache.
	APIReader client.Reader

	// KubeVirt calls the stop, pause and unpause subresources.
	KubeVirt kubevirt.Client

	Recorder record.EventRecorder

	// ImageSourceNamespaces are namespaces images may be cloned from besides
	// the machine's own.
	ImageSourceNamespaces map[string]bool

	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) event(m *kvmv1.KubeVirtMachine, kind, reason, format string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(m, kind, reason, format, args...)
	}
}

// SetupWithManager registers the controller and its watches.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrent int) error {
	byMachineLabel := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetLabels()[kvmv1.LabelMachine]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}}}
	})
	byInfrastructureRef := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		vm, ok := o.(*vmapi.VirtualMachine)
		if !ok {
			return nil
		}
		ref := vm.Spec.InfrastructureRef
		if ref.APIGroup != kvmv1.GroupName || ref.Kind != "KubeVirtMachine" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: vm.Namespace, Name: ref.Name}}}
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(&kvmv1.KubeVirtMachine{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Owns(&kubevirtv1.VirtualMachine{}).
		Watches(&kubevirtv1.VirtualMachineInstance{}, byMachineLabel).
		Watches(&cdiv1.DataVolume{}, byMachineLabel).
		Watches(&corev1.PersistentVolumeClaim{}, byMachineLabel).
		Watches(&vmapi.VirtualMachine{}, byInfrastructureRef,
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrent}).
		Named("kubevirtmachine").
		Complete(r)
}

// Reconcile is the entry point.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	m := &kvmv1.KubeVirtMachine{}
	if err := r.Get(ctx, req.NamespacedName, m); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues(
		"machine", m.Name, "vm", m.Annotations[kvmv1.AnnotationVirtualMachine]))

	if !m.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, m)
	}

	if !controllerutil.ContainsFinalizer(m, kvmv1.Finalizer) {
		base := m.DeepCopy()
		controllerutil.AddFinalizer(m, kvmv1.Finalizer)
		if err := r.Patch(ctx, m, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}

	base := m.DeepCopy()
	result, err := r.reconcileNormal(ctx, m)
	if serr := r.writeStatus(ctx, base, m); serr != nil {
		return ctrl.Result{}, errors.Join(err, serr)
	}
	return result, err
}

// parent finds the vm-api.io VirtualMachine this machine belongs to and
// checks that both name each other. Nothing happens on a one-sided
// reference: a reference alone is not consent to be taken over.
func (r *Reconciler) parent(ctx context.Context, m *kvmv1.KubeVirtMachine) (*vmapi.VirtualMachine, reason, string, error) {
	name := m.Annotations[kvmv1.AnnotationVirtualMachine]
	if name == "" {
		return nil, reasonNotLinked, fmt.Sprintf("the %s annotation is not set; it must name the "+
			"vm-api.io VirtualMachine this object belongs to", kvmv1.AnnotationVirtualMachine), nil
	}
	vm := &vmapi.VirtualMachine{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, vm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonParentMissing, fmt.Sprintf("vm-api.io VirtualMachine %s does not exist", name), nil
		}
		return nil, "", "", err
	}
	ref := vm.Spec.InfrastructureRef
	if ref.APIGroup != kvmv1.GroupName || ref.Kind != "KubeVirtMachine" || ref.Name != m.Name {
		return nil, reasonNotMutual, fmt.Sprintf("vm-api.io VirtualMachine %s does not name this "+
			"KubeVirtMachine in spec.infrastructureRef", name), nil
	}
	return vm, "", "", nil
}

func (r *Reconciler) reconcileNormal(ctx context.Context, m *kvmv1.KubeVirtMachine) (ctrl.Result, error) {
	parent, why, msg, err := r.parent(ctx, m)
	if err != nil {
		return ctrl.Result{}, err
	}
	if parent == nil {
		setConditions(m, readyCondition(metav1.ConditionFalse, why, msg), notObservedUpToDate())
		return ctrl.Result{}, nil
	}

	in := readIntent(parent, m)
	m.Status.VMName = in.VMName

	// The existing kubevirt.io VM and its VMI.
	vm := &kubevirtv1.VirtualMachine{}
	vmKey := types.NamespacedName{Namespace: m.Namespace, Name: in.VMName}
	if err := r.Get(ctx, vmKey, vm); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		vm = nil
	}
	vmi := &kubevirtv1.VirtualMachineInstance{}
	if err := r.Get(ctx, vmKey, vmi); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		vmi = nil
	}

	is := issues{}
	for _, msg := range in.Invalid {
		is.add(reasonInvalidConfiguration, "%s", msg)
	}
	foreign := vm != nil && !metav1.IsControlledBy(vm, m)
	if foreign {
		is.add(reasonNameConflict, "kubevirt.io VirtualMachine %s exists and does not belong to this machine", in.VMName)
		vm, vmi = nil, nil
	}

	running := vmi != nil && vmi.DeletionTimestamp == nil && vmi.Status.Phase == kubevirtv1.Running
	in.applyObservedPower(running, vmiActive(vmi))
	for _, msg := range in.Unsupported {
		is.add(reasonUnsupportedByProvider, "%s", msg)
	}
	if in.SuspendBlocked {
		is.add(reasonInvalidPowerTransition, "Suspended requires a running machine; the machine is powered off")
	}

	res, err := (&resolver{c: r.Client, live: r.APIReader, imageSourceNamespaces: r.ImageSourceNamespaces}).
		resolve(ctx, in, m, &is)
	if err != nil {
		return ctrl.Result{}, err
	}

	_, blocked := is.blockingIssue()
	disks, err := r.reconcileDisks(ctx, in, m, res, !blocked, &is)
	if err != nil {
		return ctrl.Result{}, err
	}
	m.Status.Disks = disks.Statuses
	if disks.DiskLost {
		blocked = true
	}

	m.Status.Interfaces = nil
	for _, ii := range in.Interfaces {
		m.Status.Interfaces = append(m.Status.Interfaces, kvmv1.InterfaceStatus{
			Name: ii.Portable, KubeVirtName: ii.Name, MAC: ii.MAC,
		})
	}

	// Disks join the VM at creation; a disk added after first boot joins only
	// once provisioned, and an attached disk stays attached.
	firstBooted := m.Status.FirstBootTime != nil
	attached := attachedVolumes(vm)
	for _, d := range in.Disks {
		// A disk this machine cannot use (its DataVolume name belongs to
		// someone else, or creating it was refused) is never attached. If the
		// VM would have to name it, because the VM is being created or
		// already names it, nothing is applied. A day-2 disk is simply left
		// out, so a refusal there never freezes power or other changes.
		if disks.Unusable[d.Portable] {
			if !firstBooted || attached[d.Volume] {
				blocked = true
			}
			continue
		}
		if !firstBooted || disks.Ready[d.Portable] || attached[d.Volume] {
			disks.Attach[d.Portable] = true
		} else if disks.ExistingNames[d.Portable] || !blocked {
			is.add(reasonDiskProvisioning, "disk %s is being provisioned and will be attached when ready", d.Portable)
		}
	}

	if !blocked {
		before := len(is)
		if err := r.ensureSecrets(ctx, in, m, res, &is); err != nil {
			return ctrl.Result{}, err
		}
		// A derived Secret name taken by someone else blocks too: the VM
		// would otherwise reference a Secret this machine does not control.
		// Only the Secrets' own issues count here; a day-2 disk's do not. A
		// Secret refused by quota blocks too, so the VM never names a Secret
		// that does not exist.
		_, blocked = is[before:].blockingIssue()
		blocked = blocked || is[before:].has(reasonWaitingForCapacity)
	}
	if !blocked {
		fw := r.firmwareToRender(in, m, vm, &is)
		desired := renderVM(in, m, renderInputs{
			Instancetype:   res.Instancetype,
			Preference:     res.Preference,
			HasNetworkData: in.NetworkData != nil || in.RenderNetwork,
			Attach:         disks.Attach,
			Firmware:       fw,
		})
		r.powerBeforeApply(ctx, in, m, vmi)
		if err := r.applyVM(ctx, m, desired, vm == nil, &is); err != nil {
			return ctrl.Result{}, err
		}
		r.powerAfterApply(ctx, in, m, vmi)
		if vm == nil {
			// Re-read so this pass observes what was just created.
			fresh := &kubevirtv1.VirtualMachine{}
			if err := r.APIReader.Get(ctx, vmKey, fresh); err == nil {
				vm = fresh
			}
		}
	}

	// What KubeVirt has not caught up with yet.
	if vm != nil {
		if kubevirtLagging(vm, vmi != nil) {
			is.add(reasonPending, "KubeVirt has not yet observed the latest change")
		}
		for _, c := range vm.Status.Conditions {
			if c.Type == kubevirtv1.VirtualMachineRestartRequired && c.Status == corev1.ConditionTrue {
				msg := "a change applies at the next power cycle"
				if c.Message != "" {
					msg += ": " + c.Message
				}
				is.add(reasonRequiresPowerOff, "%s", msg)
			}
		}
	}
	if m.Status.ConsecutiveFailures > 0 && m.Status.LastFailure != "" {
		is.add(reasonProviderError, "%s", m.Status.LastFailure)
	}

	r.setStatus(m, in, vm, vmi, disks, is)

	if m.Status.NextAttempt != nil {
		if wait := m.Status.NextAttempt.Sub(r.now()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	if !isTrue(m, condInfrastructureReady) || !isTrue(m, condUpToDate) {
		return ctrl.Result{RequeueAfter: convergePoll}, nil
	}
	return ctrl.Result{}, nil
}

func isTrue(m *kvmv1.KubeVirtMachine, t string) bool {
	for _, c := range m.Status.Conditions {
		if c.Type == t {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

// kubevirtLagging reports that virt-controller has not yet processed the VM's
// latest generation. It reads desiredGeneration, which virt-controller sets
// when it syncs a generation. observedGeneration means something else in
// KubeVirt: the generation the running VMI was started from, or last
// live-updated to. It stays behind until a restart whenever a change needs
// one, and RestartRequired already reports that.
//
// virt-controller syncs desiredGeneration only while a VMI exists. A change
// made while the machine is stopped therefore leaves it behind until the next
// start (verified on KubeVirt v1.10), and is not lag: a stopped machine takes
// its whole spec at the next start.
func kubevirtLagging(vm *kubevirtv1.VirtualMachine, vmiExists bool) bool {
	return vmiExists && vm.Status.DesiredGeneration != 0 && vm.Status.DesiredGeneration < vm.Generation
}

func attachedVolumes(vm *kubevirtv1.VirtualMachine) map[string]bool {
	out := map[string]bool{}
	if vm == nil || vm.Spec.Template == nil {
		return out
	}
	for _, v := range vm.Spec.Template.Spec.Volumes {
		out[v.Name] = true
	}
	return out
}

// firmwareToRender guards firmware.type set after creation: it is written
// only if it matches what the machine actually runs.
func (r *Reconciler) firmwareToRender(in *intent, m *kvmv1.KubeVirtMachine, vm *kubevirtv1.VirtualMachine, is *issues) firmwareIntent {
	fw := in.Firmware
	if vm == nil || fw.Type == "" || vm.Spec.Template == nil {
		return fw
	}
	cur := vm.Spec.Template.Spec.Domain.Firmware
	if cur != nil && cur.Bootloader != nil {
		return fw // set at creation; immutability is enforced by the API
	}
	if m.Status.EffectiveFirmware == string(fw.Type) {
		return fw
	}
	if m.Status.EffectiveFirmware != "" {
		is.add(reasonUnsupportedByProvider, "spec.firmware.type is not applied: firmware.type cannot "+
			"change on an existing machine (it runs %s)", m.Status.EffectiveFirmware)
	}
	fw.Type = ""
	return fw
}

// ensureSecrets writes the derived cloud-init and SSH Secrets.
func (r *Reconciler) ensureSecrets(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine, res *resolved, is *issues) error {
	want := []*corev1.Secret{renderSecret(in, m, in.CloudInitSecret, cloudInitData(in, res.UserData, res.NetworkData))}
	if len(in.SSHKeys) > 0 {
		want = append(want, renderSecret(in, m, in.SSHSecret, sshData(in.SSHKeys)))
	}
	for _, s := range want {
		cur := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), cur)
		switch {
		case apierrors.IsNotFound(err):
			if err := r.Create(ctx, s); err != nil && !apierrors.IsAlreadyExists(err) {
				if !classifyInto(is, err, "creating Secret "+s.Name) {
					return err
				}
			}
		case err != nil:
			if !classifyInto(is, err, "reading Secret "+s.Name) {
				return err
			}
		case !metav1.IsControlledBy(cur, m):
			is.add(reasonNameConflict, "Secret %s exists and does not belong to this machine", s.Name)
		case !secretDataEqual(cur.Data, s.Data):
			cur.Data = s.Data
			if err := r.Update(ctx, cur); err != nil && !classifyInto(is, err, "updating Secret "+s.Name) {
				return err
			}
		}
	}
	return nil
}

func secretDataEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !bytes.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// toApply converts a typed object into an apply configuration, dropping status
// and the null timestamps typed marshaling emits.
func toApply(obj runtime.Object) (*unstructured.Unstructured, error) {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: raw}
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(u.Object, "spec", "template", "metadata", "creationTimestamp")
	return u, nil
}

func payloadHash(u *unstructured.Unstructured) string {
	raw, _ := json.Marshal(u.Object)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// applyVM writes the kubevirt.io VM with server-side apply. Before a first
// write it re-reads live, so a VM someone else created under this name in the
// meantime is reported as a conflict instead of being taken over: an apply
// would otherwise silently adopt it.
func (r *Reconciler) applyVM(ctx context.Context, m *kvmv1.KubeVirtMachine, desired *kubevirtv1.VirtualMachine, creating bool, is *issues) error {
	u, err := toApply(desired)
	if err != nil {
		return err
	}
	hash := payloadHash(u)
	if hash == m.Status.RejectedInputsHash && m.Status.RejectedAt != nil &&
		r.now().Sub(m.Status.RejectedAt.Time) < rejectRetry {
		is.add(reasonInvalidConfiguration, "KubeVirt rejected this configuration; it is retried when it changes "+
			"or after %s: %s", rejectRetry, m.Status.LastFailure)
		return nil
	}

	if creating {
		live := &kubevirtv1.VirtualMachine{}
		err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), live)
		if err == nil && !metav1.IsControlledBy(live, m) {
			is.add(reasonNameConflict, "kubevirt.io VirtualMachine %s exists and does not belong to this machine", desired.Name)
			return nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	//nolint:staticcheck // client.Apply with an unstructured object is the portable SSA path.
	if err := r.Patch(ctx, u, client.Apply, fieldOwner, client.ForceOwnership); err != nil {
		rsn, invalid := classify(err)
		if invalid {
			m.Status.RejectedInputsHash = hash
			m.Status.RejectedAt = &metav1.Time{Time: r.now()}
			m.Status.LastFailure = err.Error()
		}
		if rsn == "" {
			return err
		}
		is.add(rsn, "applying the KubeVirt VirtualMachine: %v", err)
		return nil
	}
	if m.Status.RejectedInputsHash != "" {
		m.Status.RejectedInputsHash, m.Status.RejectedAt = "", nil
	}
	if creating {
		r.event(m, corev1.EventTypeNormal, "ChildCreated", "created kubevirt.io VirtualMachine %s", desired.Name)
	}
	return nil
}

// classify maps an API error to a reason. An empty reason means transient:
// return the error and let controller-runtime retry with backoff. Webhook
// denials, ResourceQuota refusals and RBAC refusals all arrive as 403 with no
// structured field to tell them apart, so the message decides.
func classify(err error) (reason, bool) {
	switch {
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		return reasonInvalidConfiguration, true
	case apierrors.IsForbidden(err):
		msg := err.Error()
		switch {
		case strings.Contains(msg, `admission webhook "`):
			return reasonInvalidConfiguration, true
		// ResourceQuota admission refuses with 403 too. "exceeded quota" is
		// capacity, and may pass on retry; "failed quota" means the quota
		// needs requests or limits the object does not set.
		case strings.Contains(msg, "exceeded quota:"):
			return reasonWaitingForCapacity, false
		case strings.Contains(msg, "failed quota:"):
			return reasonInvalidConfiguration, false
		}
		return reasonUnauthorized, false
	case apierrors.IsNotFound(err):
		return reasonReferenceNotFound, false
	}
	return "", false
}

// classifyInto records a classified error as an issue, reporting whether it
// was handled.
func classifyInto(is *issues, err error, what string) bool {
	r, _ := classify(err)
	if r == "" {
		return false
	}
	is.add(r, "%s: %v", what, err)
	return true
}

// gate reports whether imperative operations are on hold after failures.
func (r *Reconciler) gate(m *kvmv1.KubeVirtMachine) bool {
	return m.Status.NextAttempt != nil && r.now().Before(m.Status.NextAttempt.Time)
}

// recordOp records the result of an imperative operation: a failure extends
// the backoff, a success clears it.
func (r *Reconciler) recordOp(m *kvmv1.KubeVirtMachine, op string, err error) {
	if err == nil {
		m.Status.ConsecutiveFailures, m.Status.LastFailure, m.Status.NextAttempt = 0, "", nil
		r.event(m, corev1.EventTypeNormal, "PowerOperation", "%s", op)
		return
	}
	m.Status.ConsecutiveFailures++
	wait := backoffBase << (m.Status.ConsecutiveFailures - 1)
	if wait > backoffMax || wait <= 0 {
		wait = backoffMax
	}
	m.Status.NextAttempt = &metav1.Time{Time: r.now().Add(wait)}
	m.Status.LastFailure = fmt.Sprintf("%s failed (%d times; next attempt %s): %v", op,
		m.Status.ConsecutiveFailures, m.Status.NextAttempt.UTC().Format(time.RFC3339), err)
	r.event(m, corev1.EventTypeWarning, "PowerOperation", "%s", m.Status.LastFailure)
}

func pausedBy(vmi *kubevirtv1.VirtualMachineInstance) (bool, string) {
	c := vmiCondition(vmi, kubevirtv1.VirtualMachineInstancePaused)
	if c == nil || c.Status != corev1.ConditionTrue {
		return false, ""
	}
	return true, c.Reason
}

// powerBeforeApply runs what must precede the apply: a hard stop, which must
// land before the apply sets runStrategy Halted (that would start a graceful
// stop first, and the guard would then skip the hard one), and unpausing a
// user-paused guest so a graceful shutdown can reach it. Every call is
// decided from observed state alone, so a lost status write never repeats it.
func (r *Reconciler) powerBeforeApply(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine, vmi *kubevirtv1.VirtualMachineInstance) {
	if vmi == nil || in.PowerState != vmapi.PowerStateOff || in.SoftRefused || r.gate(m) {
		return
	}
	if in.PowerOffMode == vmapi.PowerOpModeHard && vmiActive(vmi) &&
		(vmi.Spec.TerminationGracePeriodSeconds == nil || *vmi.Spec.TerminationGracePeriodSeconds != 0) {
		err := r.KubeVirt.Stop(ctx, m.Namespace, in.VMName, 0)
		r.recordOp(m, "hard stop", ignoreConflict(err))
		return
	}
	if paused, why := pausedBy(vmi); paused && why == pausedByUser && in.PowerOffMode != vmapi.PowerOpModeHard {
		err := r.KubeVirt.Unpause(ctx, m.Namespace, in.VMName)
		r.recordOp(m, "unpause before shutdown", ignoreConflict(err))
	}
}

// powerAfterApply pauses or unpauses. Only a user pause is ever undone: an
// I/O-error pause or a migration pause belongs to KubeVirt.
func (r *Reconciler) powerAfterApply(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine, vmi *kubevirtv1.VirtualMachineInstance) {
	if vmi == nil || vmi.DeletionTimestamp != nil || vmi.Status.Phase != kubevirtv1.Running || r.gate(m) {
		return
	}
	paused, why := pausedBy(vmi)
	switch {
	case in.PowerState == vmapi.PowerStateSuspended && !paused && !migrating(vmi):
		r.recordOp(m, "pause", ignoreConflict(r.KubeVirt.Pause(ctx, m.Namespace, in.VMName)))
	case in.PowerState == vmapi.PowerStateOn && paused && why == pausedByUser:
		r.recordOp(m, "unpause", ignoreConflict(r.KubeVirt.Unpause(ctx, m.Namespace, in.VMName)))
	}
}

// ignoreConflict treats "already in that state" answers as success.
func ignoreConflict(err error) error {
	if err == nil || apierrors.IsConflict(err) {
		return nil
	}
	if s := err.Error(); strings.Contains(s, "already paused") || strings.Contains(s, "not paused") ||
		strings.Contains(s, "not running") {
		return nil
	}
	return err
}

// setStatus writes the contract fields and both conditions.
func (r *Reconciler) setStatus(m *kvmv1.KubeVirtMachine, in *intent, vm *kubevirtv1.VirtualMachine,
	vmi *kubevirtv1.VirtualMachineInstance, disks *diskResult, is issues) {
	o := observe(observeInput{
		Desired:         in.PowerState,
		SoftRefused:     in.SoftRefused,
		RunStrategy:     in.RunStrategy,
		VM:              vm,
		VMI:             vmi,
		BootDiskReady:   disks.BootReady,
		BootDiskMessage: disks.BootMessage,
		FirstBooted:     m.Status.FirstBootTime != nil,
		LastPowerState:  m.Status.PowerState,
		Interfaces:      m.Status.Interfaces,
	})

	m.Status.PowerState = o.PowerState
	m.Status.Addresses = o.Addresses
	m.Status.ProviderMetadata = o.Metadata
	if vm != nil {
		m.Status.ProviderID = providerID(m.Namespace, in.VMName)
	}
	if o.Running && m.Status.FirstBootTime == nil {
		m.Status.FirstBootTime = &metav1.Time{Time: r.now()}
	}
	if o.EffectiveFirmware != "" {
		m.Status.EffectiveFirmware = o.EffectiveFirmware
	}

	ready := readyCondition(o.Ready, o.Reason, o.Message)
	if b, ok := is.blockingIssue(); ok && (vm == nil || b.Reason == reasonDiskLost) {
		ready = readyCondition(metav1.ConditionFalse, b.Reason, b.Message)
	}
	upToDate := upToDateCondition(is)
	if vm == nil && len(is) == 0 {
		upToDate = notObservedUpToDate()
	}
	setConditions(m, ready, upToDate)
}

// writeStatus persists status when it changed. Status is written only by this
// controller, so a merge patch without an optimistic lock cannot lose a
// concurrent writer's fields.
func (r *Reconciler) writeStatus(ctx context.Context, base, m *kvmv1.KubeVirtMachine) error {
	if apiequality.Semantic.DeepEqual(base.Status, m.Status) {
		return nil
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, m, client.MergeFrom(base)))
}
