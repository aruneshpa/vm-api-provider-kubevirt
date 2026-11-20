// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

const deletePoll = 2 * time.Second

// reconcileDelete tears the machine down. It works whether or not the link
// to the vm-api.io VirtualMachine still holds, and it touches only objects
// this machine controls.
//
// The order matters: the kubevirt.io VM goes first and is waited for, so no
// running guest is left writing to a disk being deleted. Then each disk is
// either deleted or retained. A disk without an owner reference is one that
// must survive (deleteOnTermination false, or removed from the spec earlier):
// it is labelled as retained and released. Everything else is deleted.
func (r *Reconciler) reconcileDelete(ctx context.Context, m *kvmv1.KubeVirtMachine) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(m, kvmv1.Finalizer) {
		return ctrl.Result{}, nil
	}
	vmName := m.Status.VMName
	if vmName == "" {
		vmName = vmNameFor(m.Name, string(m.UID))
	}

	vm := &kubevirtv1.VirtualMachine{}
	err := r.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: vmName}, vm)
	switch {
	case err == nil && metav1.IsControlledBy(vm, m):
		if vm.DeletionTimestamp == nil {
			if err := r.Delete(ctx, vm, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil &&
				!apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: deletePoll}, nil
	case err != nil && !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}

	vmi := &kubevirtv1.VirtualMachineInstance{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: vmName}, vmi); err == nil &&
		vmi.Labels[kvmv1.LabelMachine] == m.Name {
		return ctrl.Result{RequeueAfter: deletePoll}, nil
	}

	list := &cdiv1.DataVolumeList{}
	if err := r.List(ctx, list, client.InNamespace(m.Namespace),
		client.MatchingLabels{kvmv1.LabelMachine: m.Name}); err != nil {
		return ctrl.Result{}, err
	}
	for i := range list.Items {
		dv := &list.Items[i]
		if !controlsDisk(m, dv) {
			continue
		}
		if metav1.IsControlledBy(dv, m) && dv.Labels[kvmv1.LabelRetainedFrom] == "" {
			if err := r.Delete(ctx, dv, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil &&
				!apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			continue
		}
		if err := r.retain(ctx, m, dv, false); err != nil {
			return ctrl.Result{}, err
		}
	}

	for _, name := range []string{cloudInitSecretName(vmName, string(m.UID)), sshSecretName(vmName, string(m.UID))} {
		s := &corev1.Secret{}
		if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, s); err == nil &&
			metav1.IsControlledBy(s, m) {
			if err := r.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
		}
	}

	base := m.DeepCopy()
	controllerutil.RemoveFinalizer(m, kvmv1.Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, m, client.MergeFrom(base)))
}
