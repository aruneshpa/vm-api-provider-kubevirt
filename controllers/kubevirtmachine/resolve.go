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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

// DataSource labels naming an image's default instancetype and preference.
const (
	labelDefaultInstancetype     = "instancetype.kubevirt.io/default-instancetype"
	labelDefaultInstancetypeKind = "instancetype.kubevirt.io/default-instancetype-kind"
	labelDefaultPreference       = "instancetype.kubevirt.io/default-preference"
	labelDefaultPreferenceKind   = "instancetype.kubevirt.io/default-preference-kind"
)

var (
	gvkVolumeSnapshot = schema.GroupVersionKind{Group: snapshotGroup, Version: "v1", Kind: snapshotKind}
	gvkNAD            = schema.GroupVersionKind{Group: nadGroup, Version: "v1", Kind: nadKind}
)

// resolved is what reference resolution produced.
type resolved struct {
	Instancetype   *kubevirtv1.InstancetypeMatcher
	Preference     *kubevirtv1.PreferenceMatcher
	UserData       []byte
	NetworkData    []byte
	StorageClasses map[string]*storagev1.StorageClass
}

// resolver resolves the references an intent makes.
type resolver struct {
	c                     client.Reader // cached reads
	live                  client.Reader // uncached: Secrets
	imageSourceNamespaces map[string]bool
}

// lookupProblem turns a failed Get into an issue, or returns the error when
// it is not a fact about the reference.
func lookupProblem(is *issues, err error, what string) error {
	switch {
	case apierrors.IsNotFound(err):
		is.add(reasonReferenceNotFound, "%s not found", what)
	case meta.IsNoMatchError(err):
		is.add(reasonReferenceNotFound, "%s cannot be resolved: its API is not installed", what)
	case apierrors.IsForbidden(err):
		is.add(reasonUnauthorized, "reading %s is forbidden: %v", what, err)
	default:
		return fmt.Errorf("reading %s: %w", what, err)
	}
	return nil
}

func (r *resolver) resolve(ctx context.Context, in *intent, m *kvmv1.KubeVirtMachine, is *issues) (*resolved, error) {
	ns := m.Namespace
	res := &resolved{StorageClasses: map[string]*storagev1.StorageClass{}}

	for _, d := range in.Disks {
		if err := r.resolveDisk(ctx, in, ns, d, res, is); err != nil {
			return nil, err
		}
	}

	for _, ii := range in.Interfaces {
		if ii.NAD == "" {
			continue
		}
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvkNAD)
		if err := r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: ii.NAD}, u); err != nil {
			if err := lookupProblem(is, err, fmt.Sprintf("NetworkAttachmentDefinition %s", ii.NAD)); err != nil {
				return nil, err
			}
		}
	}

	if n := in.Sizing.InstancetypeName; n != "" {
		var obj client.Object = &instancetypev1beta1.VirtualMachineClusterInstancetype{}
		key := types.NamespacedName{Name: n}
		if in.Sizing.InstancetypeKind == kvmv1.InstancetypeKindNamespaced {
			obj, key.Namespace = &instancetypev1beta1.VirtualMachineInstancetype{}, ns
		}
		if err := r.c.Get(ctx, key, obj); err != nil {
			if err := lookupProblem(is, err, fmt.Sprintf("%s %s", in.Sizing.InstancetypeKind, n)); err != nil {
				return nil, err
			}
		}
	}

	if p := in.Preference; p != nil {
		var obj client.Object = &instancetypev1beta1.VirtualMachineClusterPreference{}
		key := types.NamespacedName{Name: p.Name}
		kind := p.Kind
		if kind == "" {
			kind = kvmv1.PreferenceKindCluster
		}
		if kind == kvmv1.PreferenceKindNamespaced {
			obj, key.Namespace = &instancetypev1beta1.VirtualMachinePreference{}, ns
		}
		if err := r.c.Get(ctx, key, obj); err != nil {
			if err := lookupProblem(is, err, fmt.Sprintf("%s %s", kind, p.Name)); err != nil {
				return nil, err
			}
		}
	}

	var err error
	if res.UserData, err = r.secretKey(ctx, ns, in.UserData, "bootstrap.cloudInit.userData", is); err != nil {
		return nil, err
	}
	if res.NetworkData, err = r.secretKey(ctx, ns, in.NetworkData, "bootstrap.cloudInit.networkData", is); err != nil {
		return nil, err
	}
	return res, nil
}

func (r *resolver) resolveDisk(ctx context.Context, in *intent, ns string, d diskIntent, res *resolved, is *issues) error {
	if d.StorageClass != "" {
		if _, ok := res.StorageClasses[d.StorageClass]; !ok {
			sc := &storagev1.StorageClass{}
			if err := r.c.Get(ctx, types.NamespacedName{Name: d.StorageClass}, sc); err != nil {
				if err := lookupProblem(is, err, "StorageClass "+d.StorageClass); err != nil {
					return err
				}
			} else {
				res.StorageClasses[d.StorageClass] = sc
			}
		}
	}

	switch d.Source {
	case sourceSnapshot:
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvkVolumeSnapshot)
		if err := r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: d.SourceName}, u); err != nil {
			return lookupProblem(is, err, "VolumeSnapshot "+d.SourceName)
		}
		if d.Boot && in.Sizing.FromImage {
			is.add(reasonInvalidConfiguration, "no sizing given and the boot disk is not an image "+
				"that names a default instancetype; set spec.instanceType")
		}
	case sourceBlank:
		if d.Boot && in.Sizing.FromImage {
			is.add(reasonInvalidConfiguration, "no sizing given and a blank boot disk names no "+
				"default instancetype; set spec.instanceType")
		}
	case sourceImage:
		ds := &cdiv1.DataSource{}
		if err := r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: d.SourceName}, ds); err != nil {
			return lookupProblem(is, err, "DataSource "+d.SourceName)
		}
		if err := r.checkImageNamespace(ctx, ns, ds, is); err != nil {
			return err
		}
		if d.Boot {
			r.defaultsFromImage(in, ds, res, is)
		}
	}
	return nil
}

// checkImageNamespace refuses an image whose data lives in a namespace that is
// neither the machine's nor allowlisted. CDI authorizes clones as the
// identity that creates the DataVolume, which is this provider, so without
// this check anyone able to create a DataSource could clone data out of any
// namespace the provider can read. CDI limits reference chains to one hop.
func (r *resolver) checkImageNamespace(ctx context.Context, ns string, ds *cdiv1.DataSource, is *issues) error {
	src := ds.Spec.Source
	if src.DataSource != nil {
		hopNS := src.DataSource.Namespace
		if hopNS == "" {
			hopNS = ns
		}
		next := &cdiv1.DataSource{}
		// Read live: with --watch-namespaces the hop's namespace (typically
		// the golden-image namespace) need not be in the cache.
		if err := r.live.Get(ctx, types.NamespacedName{Namespace: hopNS, Name: src.DataSource.Name}, next); err != nil {
			return lookupProblem(is, err, fmt.Sprintf("DataSource %s/%s", hopNS, src.DataSource.Name))
		}
		if hopNS != ns && !r.imageSourceNamespaces[hopNS] {
			is.add(reasonInvalidConfiguration, "image source namespace %s is not allowed", hopNS)
			return nil
		}
		src = next.Spec.Source
	}
	var srcNS string
	switch {
	case src.PVC != nil:
		srcNS = src.PVC.Namespace
	case src.Snapshot != nil:
		srcNS = src.Snapshot.Namespace
	}
	if srcNS != "" && srcNS != ns && !r.imageSourceNamespaces[srcNS] {
		is.add(reasonInvalidConfiguration, "image source namespace %s is not allowed", srcNS)
	}
	return nil
}

// defaultsFromImage reads the boot image's default instancetype and
// preference labels. KubeVirt's own inferFromVolume is not used: KubeVirt
// clears that field after applying it, so a server-side apply would reassert
// it on every reconcile.
func (r *resolver) defaultsFromImage(in *intent, ds *cdiv1.DataSource, res *resolved, is *issues) {
	l := ds.Labels
	if in.Sizing.FromImage {
		if name := l[labelDefaultInstancetype]; name != "" {
			kind := l[labelDefaultInstancetypeKind]
			if kind == "" {
				kind = string(kvmv1.InstancetypeKindCluster)
			}
			res.Instancetype = &kubevirtv1.InstancetypeMatcher{Kind: kind, Name: name}
		} else {
			is.add(reasonInvalidConfiguration, "no sizing given and the image names no default "+
				"instancetype; set spec.instanceType")
		}
	}
	if in.Preference == nil {
		if name := l[labelDefaultPreference]; name != "" {
			kind := l[labelDefaultPreferenceKind]
			if kind == "" {
				kind = string(kvmv1.PreferenceKindCluster)
			}
			res.Preference = &kubevirtv1.PreferenceMatcher{Kind: kind, Name: name}
		}
	}
}

// secretKey reads one key of a Secret, uncached. Secrets are not cached, so
// the provider needs only get on them, not list and watch everywhere.
func (r *resolver) secretKey(ctx context.Context, ns string, sel *vmapi.SecretKeySelector, field string, is *issues) ([]byte, error) {
	if sel == nil {
		return nil, nil
	}
	s := &corev1.Secret{}
	if err := r.live.Get(ctx, types.NamespacedName{Namespace: ns, Name: sel.Name}, s); err != nil {
		return nil, lookupProblem(is, err, fmt.Sprintf("Secret %s for %s", sel.Name, field))
	}
	v, ok := s.Data[sel.Key]
	if !ok {
		is.add(reasonReferenceNotFound, "Secret %s has no key %q for %s", sel.Name, sel.Key, field)
	}
	return v, nil
}
