// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package kubevirtmachine

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// Disks are standalone DataVolumes, not dataVolumeTemplates: templates are
// deleted with the kubevirt.io VM, which cannot honor deleteOnTermination
// false, and an out-of-band deletion of the VM would take the data with it.
//
// Two rules protect data. A disk that must outlive the machine carries no
// owner reference, so no garbage-collection cascade can reach it. And once a
// PVC's UID is recorded, a PVC with another UID is never accepted as that
// disk: a disk silently re-created from its image would look healthy while
// having lost everything written to it.

// controlsDisk reports whether this machine controls a DataVolume: through a
// controller owner reference, or through the UID annotation that marks a disk
// deliberately left without one.
func controlsDisk(m *kvmv1.KubeVirtMachine, obj metav1.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Controller != nil && *ref.Controller && ref.UID == m.UID {
			return true
		}
	}
	return obj.GetAnnotations()[kvmv1.AnnotationMachineUID] == string(m.UID)
}

// diskResult is what disk reconciliation found.
type diskResult struct {
	Statuses      []kvmv1.DiskStatus
	Attach        map[string]bool
	BootReady     bool
	BootMessage   string
	DiskLost      bool
	Ready         map[string]bool // DataVolume succeeded, by portable name
	ExistingNames map[string]bool // DataVolumes that exist, by portable name
	// Unusable lists disks whose DataVolume belongs to someone else, or
	// whose create was refused, by portable name. They are never attached.
	Unusable map[string]bool
}

// recordedPVC returns the PVC UID recorded for a disk, if any.
func recordedPVC(m *kvmv1.KubeVirtMachine, name string) string {
	for _, d := range m.Status.Disks {
		if d.Name == name {
			return d.PVCUID
		}
	}
	return ""
}

// reconcileDisks ensures every disk in the intent exists and matches it, and
// retains disks that left the spec. When create is false (a blocking issue is
// pending) nothing is created, but existing disks are still observed.
func (r *Reconciler) reconcileDisks(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine,
	res *resolved, create bool, is *issues) (*diskResult, error) {
	out := &diskResult{Attach: map[string]bool{}, Ready: map[string]bool{}, ExistingNames: map[string]bool{},
		Unusable: map[string]bool{}}
	wanted := map[string]bool{}

	for _, d := range in.Disks {
		wanted[d.DataVolume] = true
		st := kvmv1.DiskStatus{Name: d.Portable, DataVolume: d.DataVolume, PVCUID: recordedPVC(m, d.Portable)}
		if d.SizeGiB != nil {
			st.RequestedGiB = *d.SizeGiB
		}

		dv := &cdiv1.DataVolume{}
		err := r.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: d.DataVolume}, dv)
		switch {
		case apierrors.IsNotFound(err):
			if st.PVCUID != "" {
				out.DiskLost = true
				is.add(reasonDiskLost, "disk %s was provisioned, and its DataVolume %s is gone; it is "+
					"not re-created from its source", d.Portable, d.DataVolume)
				break
			}
			if !create {
				break
			}
			if err := r.Create(ctx, renderDataVolume(in, m, d)); err != nil && !apierrors.IsAlreadyExists(err) {
				if handled := classifyInto(is, err, "creating DataVolume "+d.DataVolume); !handled {
					return nil, err
				}
				out.Unusable[d.Portable] = true
			} else {
				r.event(m, corev1.EventTypeNormal, "ChildCreated", "created DataVolume %s", d.DataVolume)
			}
			st.Phase = string(cdiv1.Pending)
		case err != nil:
			return nil, err
		default:
			if ok, err := r.adoptOrConflict(ctx, in, m, d, dv, is); err != nil {
				return nil, err
			} else if !ok {
				out.Unusable[d.Portable] = true
				break
			}
			out.ExistingNames[d.Portable] = true
			st.Phase = string(dv.Status.Phase)
			if dv.Status.Phase == cdiv1.Succeeded {
				out.Ready[d.Portable] = true
			}
			if d.Boot {
				out.BootMessage = fmt.Sprintf("boot disk %s is %s", d.DataVolume, dv.Status.Phase)
				if dv.Status.Progress != "" && dv.Status.Progress != "N/A" {
					out.BootMessage += " (" + string(dv.Status.Progress) + ")"
				}
				// CDI explains a stuck DataVolume in its conditions, not its
				// phase; surface that rather than a bare "waiting".
				for _, c := range dv.Status.Conditions {
					if c.Status != corev1.ConditionTrue && c.Message != "" && dv.Status.Phase != cdiv1.Succeeded {
						out.BootMessage += ": " + c.Message
						break
					}
				}
			}
			if err := r.reconcilePVC(ctx, in, m, d, res, &st, out, is); err != nil {
				return nil, err
			}
		}
		if d.Boot {
			out.BootReady = out.Ready[d.Portable] && !out.DiskLost
		}
		out.Statuses = append(out.Statuses, st)
	}

	// Disks that left the spec are retained, never deleted: a list edit must
	// not destroy data.
	list := &cdiv1.DataVolumeList{}
	if err := r.List(ctx, list, client.InNamespace(m.Namespace),
		client.MatchingLabels{kvmv1.LabelMachine: m.Name}); err != nil {
		return nil, err
	}
	for i := range list.Items {
		dv := &list.Items[i]
		if wanted[dv.Name] || !controlsDisk(m, dv) {
			continue
		}
		if err := r.retain(ctx, m, dv, true); err != nil {
			return nil, err
		}
		name := dv.Name
		for _, s := range m.Status.Disks {
			if s.DataVolume == dv.Name {
				name = s.Name
			}
		}
		out.Statuses = append(out.Statuses, kvmv1.DiskStatus{
			Name: name, DataVolume: dv.Name, PVCUID: recordedPVC(m, name), Phase: string(dv.Status.Phase), Retained: true,
		})
	}
	return out, nil
}

// adoptOrConflict decides whether an existing DataVolume is this disk. It is
// if this machine controls it; it is re-adopted if it was retained and was
// made from the same source; otherwise it is someone else's and nothing is
// written. It also keeps the owner reference in step with
// deleteOnTermination.
func (r *Reconciler) adoptOrConflict(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine,
	d diskIntent, dv *cdiv1.DataVolume, is *issues) (bool, error) {
	retained := dv.Labels[kvmv1.LabelRetainedFrom] != ""
	if !retained && !controlsDisk(m, dv) {
		is.add(reasonNameConflict, "DataVolume %s exists and does not belong to this machine", dv.Name)
		return false, nil
	}
	if retained && dv.Annotations[kvmv1.AnnotationSourceFingerprint] != d.Fingerprint {
		is.add(reasonNameConflict, "disk %s was previously retained with a different source; "+
			"delete or rename DataVolume %s", d.Portable, dv.Name)
		return false, nil
	}

	base := dv.DeepCopy()
	if dv.Labels == nil {
		dv.Labels = map[string]string{}
	}
	if dv.Annotations == nil {
		dv.Annotations = map[string]string{}
	}
	delete(dv.Labels, kvmv1.LabelRetainedFrom)
	dv.Labels[kvmv1.LabelMachine] = m.Name
	dv.Labels[kvmv1.LabelVirtualMachine] = labelValue(in.PortableName)
	dv.Annotations[kvmv1.AnnotationMachineUID] = string(m.UID)
	setOwnedBy(dv, m, d.DeleteOnTermination)

	if retained {
		r.event(m, corev1.EventTypeNormal, "DiskReadopted", "re-adopted retained disk %s", dv.Name)
	}
	if !objectMetaEqual(base, dv) {
		if err := r.Patch(ctx, dv, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return false, err
		}
		if retained {
			if err := r.labelPVC(ctx, m.Namespace, dv.Name, func(l map[string]string) {
				delete(l, kvmv1.LabelRetainedFrom)
				l[kvmv1.LabelMachine] = m.Name
			}); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func objectMetaEqual(a, b *cdiv1.DataVolume) bool {
	return fmt.Sprint(a.Labels, a.Annotations, a.OwnerReferences) ==
		fmt.Sprint(b.Labels, b.Annotations, b.OwnerReferences)
}

// setOwnedBy adds or removes the machine's controller reference.
func setOwnedBy(obj metav1.Object, m *kvmv1.KubeVirtMachine, owned bool) {
	var refs []metav1.OwnerReference
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID != m.UID {
			refs = append(refs, ref)
		}
	}
	if owned {
		refs = append(refs, controllerRef(m))
	}
	obj.SetOwnerReferences(refs)
}

// retain keeps a disk the machine no longer wants: no owner reference, and a
// retained-from label on the DataVolume and its PVC. keepUID leaves the UID
// annotation so the same machine can re-adopt the disk by name.
func (r *Reconciler) retain(ctx context.Context, m *kvmv1.KubeVirtMachine, dv *cdiv1.DataVolume, keepUID bool) error {
	base := dv.DeepCopy()
	setOwnedBy(dv, m, false)
	if dv.Labels == nil {
		dv.Labels = map[string]string{}
	}
	already := dv.Labels[kvmv1.LabelRetainedFrom] != ""
	dv.Labels[kvmv1.LabelRetainedFrom] = m.Name
	if !keepUID {
		delete(dv.Annotations, kvmv1.AnnotationMachineUID)
	}
	if objectMetaEqual(base, dv) {
		return nil
	}
	if err := r.Patch(ctx, dv, client.MergeFrom(base)); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !already {
		r.event(m, corev1.EventTypeNormal, "DiskRetained", "retained disk %s", dv.Name)
	}
	return r.labelPVC(ctx, m.Namespace, dv.Name, func(l map[string]string) {
		l[kvmv1.LabelRetainedFrom] = m.Name
	})
}

// labelPVC edits a PVC's labels, tolerating its absence.
func (r *Reconciler) labelPVC(ctx context.Context, ns, name string, edit func(map[string]string)) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, pvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	base := pvc.DeepCopy()
	if pvc.Labels == nil {
		pvc.Labels = map[string]string{}
	}
	edit(pvc.Labels)
	if fmt.Sprint(base.Labels) == fmt.Sprint(pvc.Labels) {
		return nil
	}
	return client.IgnoreNotFound(r.Patch(ctx, pvc, client.MergeFrom(base)))
}

// reconcilePVC pins the PVC's UID, labels it for watch mapping, and applies
// day-2 growth and quality-of-service changes.
func (r *Reconciler) reconcilePVC(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine, d diskIntent,
	res *resolved, st *kvmv1.DiskStatus, out *diskResult, is *issues) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: d.DataVolume}, pvc); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		if st.PVCUID != "" {
			out.DiskLost = true
			is.add(reasonDiskLost, "disk %s was provisioned, and its PVC %s is gone", d.Portable, d.DataVolume)
		}
		return nil
	}
	if st.PVCUID != "" && st.PVCUID != string(pvc.UID) {
		out.DiskLost = true
		is.add(reasonDiskLost, "disk %s: PVC %s was replaced (UID %s, recorded %s); the provider does "+
			"not accept a re-created disk as the original", d.Portable, d.DataVolume, pvc.UID, st.PVCUID)
		return nil
	}
	// Pin the PVC only once the DataVolume has succeeded. While it is still
	// provisioning, CDI may legitimately replace the PVC object: a
	// cross-namespace clone is finished in the source namespace and handed
	// over by re-creating the PVC (ObjectTransfer), which changes its UID.
	if pvc.Status.Phase == corev1.ClaimBound && st.PVCUID == "" && st.Phase == string(cdiv1.Succeeded) {
		st.PVCUID = string(pvc.UID)
	}
	if q, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
		st.CapacityGiB = q.Value() >> 30
	}

	if err := r.labelPVC(ctx, m.Namespace, pvc.Name, func(l map[string]string) {
		l[kvmv1.LabelMachine] = m.Name
		for k, v := range in.Tags {
			l[k] = v
		}
	}); err != nil {
		return err
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		return nil
	}

	// Growth: patch only when the request grows. CDI may inflate a request
	// for filesystem overhead, so the comparison is against the PVC's own
	// request, never a forced write of exactly sizeGiB.
	if d.SizeGiB != nil {
		want := gib(*d.SizeGiB)
		cur := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if want.Cmp(cur) > 0 {
			sc := res.StorageClasses[ptrString(pvc.Spec.StorageClassName)]
			if sc == nil && pvc.Spec.StorageClassName != nil {
				sc = r.storageClass(ctx, *pvc.Spec.StorageClassName)
			}
			if sc != nil && (sc.AllowVolumeExpansion == nil || !*sc.AllowVolumeExpansion) {
				is.add(reasonUnsupportedByProvider, "spec.disks[%s].sizeGiB is not applied: storage class "+
					"%s does not allow expansion", d.Portable, sc.Name)
			} else {
				base := pvc.DeepCopy()
				pvc.Spec.Resources.Requests[corev1.ResourceStorage] = want
				if err := r.Patch(ctx, pvc, client.MergeFrom(base)); err != nil {
					if !classifyInto(is, err, "growing PVC "+pvc.Name) {
						return err
					}
				}
				is.add(reasonResizing, "disk %s is growing to %dGi", d.Portable, *d.SizeGiB)
			}
		} else if capQ, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok && capQ.Cmp(want) < 0 {
			is.add(reasonResizing, "disk %s is growing to %dGi", d.Portable, *d.SizeGiB)
		}
	}

	// Quality of service: CDI's DataVolume has no volumeAttributesClassName,
	// so it is set on the PVC. A server without VolumeAttributesClass prunes
	// the field silently, which is detected by reading it back.
	if d.VolumeAttributes != "" {
		if ptrString(pvc.Spec.VolumeAttributesClassName) != d.VolumeAttributes {
			base := pvc.DeepCopy()
			pvc.Spec.VolumeAttributesClassName = &d.VolumeAttributes
			if err := r.Patch(ctx, pvc, client.MergeFrom(base)); err != nil {
				if !classifyInto(is, err, "setting the VolumeAttributesClass of PVC "+pvc.Name) {
					return err
				}
				return nil
			}
			live := &corev1.PersistentVolumeClaim{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(pvc), live); err == nil {
				pvc = live
			}
			if ptrString(pvc.Spec.VolumeAttributesClassName) != d.VolumeAttributes {
				is.add(reasonUnsupportedByProvider, "spec.disks[%s].volumeAttributesClassName is not "+
					"applied: the cluster does not support VolumeAttributesClass", d.Portable)
				return nil
			}
		}
		if ptrString(pvc.Status.CurrentVolumeAttributesClassName) != d.VolumeAttributes {
			is.add(reasonModifying, "disk %s is changing to VolumeAttributesClass %s", d.Portable, d.VolumeAttributes)
		}
	}
	return nil
}

func (r *Reconciler) storageClass(ctx context.Context, name string) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, sc); err != nil {
		return nil
	}
	return sc
}

func ptrString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
