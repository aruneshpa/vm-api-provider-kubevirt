// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

func TestLinkageCreatesNothingUntilMutual(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()

	f.create(f.machine("lonely", false))
	f.expectCondition("lonely", "InfrastructureReady", metav1.ConditionFalse, "NotLinked")

	f.create(f.machine("orphan", true))
	f.expectCondition("orphan", "InfrastructureReady", metav1.ConditionFalse, "ParentMissing")

	other := f.vm("one-sided", func(s *vmapi.VirtualMachineSpec) { s.InfrastructureRef.Name = "elsewhere" })
	f.create(other, f.machine("one-sided", true))
	f.expectCondition("one-sided", "InfrastructureReady", metav1.ConditionFalse, "NotMutual")

	f.g.Consistently(func(g Gomega) {
		list := &kubevirtv1.VirtualMachineList{}
		g.Expect(k8s.List(ctx, list, client.InNamespace(f.ns))).To(Succeed())
		g.Expect(list.Items).To(BeEmpty())
		dvs := &cdiv1.DataVolumeList{}
		g.Expect(k8s.List(ctx, dvs, client.InNamespace(f.ns))).To(Succeed())
		g.Expect(dvs.Items).To(BeEmpty())
	}).Should(Succeed())
}

func TestCreateReadyAndMirror(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("web", nil), f.machine("web", true))

	// The kubevirt.io VM, three disks and two Secrets are created.
	kv := &kubevirtv1.VirtualMachine{}
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.Get(ctx, f.key("web"), kv)).To(Succeed())
	}).Should(Succeed())
	f.g.Expect(*kv.Spec.RunStrategy).To(Equal(kubevirtv1.RunStrategyAlways))
	f.g.Expect(kv.Spec.Template.Spec.Domain.CPU.Sockets).To(Equal(uint32(2)))
	f.g.Expect(kv.Spec.Preference.Name).To(Equal("fedora"), "preference from the DataSource label")
	f.g.Expect(kv.Spec.Template.Spec.Networks[1].Multus.NetworkName).To(Equal(f.ns + "/storage-br"))

	dvs := &cdiv1.DataVolumeList{}
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.List(ctx, dvs, client.InNamespace(f.ns))).To(Succeed())
		g.Expect(dvs.Items).To(HaveLen(3))
	}).Should(Succeed())
	for _, dv := range dvs.Items {
		retain := strings.HasSuffix(dv.Name, "-disk-data")
		f.g.Expect(dv.OwnerReferences == nil).To(Equal(retain), "only the retain-eligible disk lacks an owner reference: %s", dv.Name)
		f.g.Expect(dv.Annotations[kvmv1.AnnotationMachineUID]).ToNot(BeEmpty())
	}

	ci := &corev1.Secret{}
	f.g.Expect(k8s.Get(ctx, f.key("web-cloudinit"), ci)).To(Succeed())
	f.g.Expect(string(ci.Data["userdata"])).To(ContainSubstring("packages: [nginx]"))
	f.g.Expect(string(ci.Data["networkdata"])).To(ContainSubstring("192.168.50.10/24"))
	f.g.Expect(k8s.Get(ctx, f.key("web-ssh"), &corev1.Secret{})).To(Succeed())

	// Before the disks exist the machine is provisioning.
	f.expectCondition("web", "InfrastructureReady", metav1.ConditionFalse, "Provisioning")

	f.playCDI("web")
	f.playKubeVirt("web")
	m := f.expectCondition("web", "InfrastructureReady", metav1.ConditionTrue, "Running")
	f.g.Expect(m.Status.PowerState).To(Equal("PoweredOn"))
	f.g.Expect(m.Status.ProviderID).To(Equal("kubevirt://" + f.ns + "/web"))
	f.g.Expect(m.Status.ProviderMetadata["kubevirt.io/node"]).To(Equal("node-1"))
	f.g.Expect(m.Status.FirstBootTime).ToNot(BeNil())
	f.g.Expect(m.Status.Disks).To(HaveLen(3))
	for _, d := range m.Status.Disks {
		f.g.Expect(d.PVCUID).ToNot(BeEmpty(), "PVC UID pinned for %s", d.Name)
	}

	// The in-process core mirrors the contract onto the portable object.
	f.g.Eventually(func(g Gomega) {
		vm := &vmapi.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("web"), vm)).To(Succeed())
		g.Expect(vm.Status.PowerState).To(Equal(vmapi.PowerStateOn))
		g.Expect(vm.Status.Ready).To(BeTrue())
		g.Expect(vm.Status.Addresses).To(ConsistOf(
			vmapi.VirtualMachineAddress{Interface: "primary", Type: "InternalIP", Address: "10.244.0.7"},
			vmapi.VirtualMachineAddress{Interface: "storage", Type: "InternalIP", Address: "192.168.50.10"},
		))
	}).Should(Succeed())
}

func TestPowerOperations(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("pw", nil), f.machine("pw", true))
	f.playCDI("pw")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("pw"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.playKubeVirt("pw")
	f.expectCondition("pw", "InfrastructureReady", metav1.ConditionTrue, "Running")

	// Suspended pauses the VMI.
	f.updateVM("pw", func(s *vmapi.VirtualMachineSpec) { s.PowerState = vmapi.PowerStateSuspended })
	f.g.Eventually(func() []string { return verbs(f.ns, "pw") }).Should(ContainElement("pause"))
	f.setVMIPaused("pw", "PausedByUser")
	m := f.expectCondition("pw", "InfrastructureReady", metav1.ConditionTrue, "Suspended")
	f.g.Expect(m.Status.PowerState).To(Equal("Suspended"))
	pauses := count(verbs(f.ns, "pw"), "pause")
	f.g.Consistently(func() int { return count(verbs(f.ns, "pw"), "pause") }).Should(Equal(pauses),
		"an already paused VMI is not paused again")

	// Hard power-off: unpause is not needed, the stop has a zero grace period.
	f.updateVM("pw", func(s *vmapi.VirtualMachineSpec) {
		s.PowerState, s.PowerOffMode = vmapi.PowerStateOff, vmapi.PowerOpModeHard
	})
	f.g.Eventually(func(g Gomega) {
		var stops int
		for _, c := range callsFor(f.ns, "pw") {
			if c.Verb == "stop" {
				g.Expect(c.GracePeriod).To(BeZero())
				stops++
			}
		}
		g.Expect(stops).To(BeNumerically(">=", 1))
		kv := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("pw"), kv)).To(Succeed())
		g.Expect(*kv.Spec.RunStrategy).To(Equal(kubevirtv1.RunStrategyHalted))
	}).Should(Succeed())

	// The VMI goes away: stopped as asked.
	f.g.Expect(k8s.Delete(ctx, &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: "pw", Namespace: f.ns}})).To(Succeed())
	m = f.expectCondition("pw", "InfrastructureReady", metav1.ConditionTrue, "Stopped")
	f.g.Expect(m.Status.PowerState).To(Equal("PoweredOff"))
	f.g.Expect(m.Status.Addresses).To(BeEmpty())
}

func TestSoftPowerOffIsWithheld(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("soft", nil), f.machine("soft", true))
	f.playCDI("soft")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("soft"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.playKubeVirt("soft")
	f.expectCondition("soft", "InfrastructureReady", metav1.ConditionTrue, "Running")

	f.updateVM("soft", func(s *vmapi.VirtualMachineSpec) {
		s.PowerState, s.PowerOffMode = vmapi.PowerStateOff, vmapi.PowerOpModeSoft
	})
	m := f.expectCondition("soft", "UpToDate", metav1.ConditionFalse, "UnsupportedByProvider")
	f.g.Expect(condition(m, "UpToDate").Message).To(ContainSubstring("powerOffMode Soft is not available"))
	f.g.Consistently(func(g Gomega) {
		kv := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("soft"), kv)).To(Succeed())
		g.Expect(*kv.Spec.RunStrategy).To(Equal(kubevirtv1.RunStrategyAlways))
	}).Should(Succeed())
	f.g.Expect(verbs(f.ns, "soft")).ToNot(ContainElement("stop"))
}

func TestNameConflictTakesNothingOver(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	foreign := &kubevirtv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "taken", Namespace: f.ns, Labels: map[string]string{"owner": "someone"}},
		Spec:       kubevirtv1.VirtualMachineSpec{RunStrategy: ptr.To(kubevirtv1.RunStrategyHalted)},
	}
	f.create(foreign, f.vm("taken", nil), f.machine("taken", true))

	m := f.expectCondition("taken", "InfrastructureReady", metav1.ConditionFalse, "NameConflict")
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(ContainSubstring("does not belong to this machine"))
	f.g.Consistently(func(g Gomega) {
		kv := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("taken"), kv)).To(Succeed())
		g.Expect(kv.OwnerReferences).To(BeEmpty())
		g.Expect(*kv.Spec.RunStrategy).To(Equal(kubevirtv1.RunStrategyHalted))
		g.Expect(kv.Spec.Template).To(BeNil())
	}).Should(Succeed())
}

func TestReferencesAndAllowlist(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()

	f.create(f.vm("noimage", func(s *vmapi.VirtualMachineSpec) { s.BootDisk.Source.Image = image("missing") }),
		f.machine("noimage", true))
	m := f.expectCondition("noimage", "InfrastructureReady", metav1.ConditionFalse, "ReferenceNotFound")
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(ContainSubstring("DataSource missing not found"))

	stolen := &cdiv1.DataSource{
		ObjectMeta: metav1.ObjectMeta{Name: "stolen", Namespace: f.ns},
		Spec:       cdiv1.DataSourceSpec{Source: cdiv1.DataSourceSource{PVC: &cdiv1.DataVolumeSourcePVC{Namespace: "kube-system", Name: "secret-disk"}}},
	}
	f.create(stolen, f.vm("deputy", func(s *vmapi.VirtualMachineSpec) { s.BootDisk.Source.Image = image("stolen") }),
		f.machine("deputy", true))
	m = f.expectCondition("deputy", "InfrastructureReady", metav1.ConditionFalse, "InvalidConfiguration")
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(ContainSubstring("image source namespace kube-system is not allowed"))

	f.g.Consistently(func(g Gomega) {
		list := &kubevirtv1.VirtualMachineList{}
		g.Expect(k8s.List(ctx, list, client.InNamespace(f.ns))).To(Succeed())
		g.Expect(list.Items).To(BeEmpty(), "a blocked machine creates nothing")
	}).Should(Succeed())
}

func TestDayTwoDisks(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("d2", nil), f.machine("d2", true))
	f.playCDI("d2")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("d2"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.playKubeVirt("d2")
	f.expectCondition("d2", "InfrastructureReady", metav1.ConditionTrue, "Running")

	// Growing the boot disk patches the PVC and reports Resizing until the
	// capacity catches up.
	f.updateVM("d2", func(s *vmapi.VirtualMachineSpec) { s.BootDisk.SizeGiB = ptr.To[int64](20) })
	f.expectCondition("d2", "UpToDate", metav1.ConditionFalse, "Resizing")
	pvc := &corev1.PersistentVolumeClaim{}
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.Get(ctx, f.key("d2-boot"), pvc)).To(Succeed())
		q := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		g.Expect(q.String()).To(Equal("20Gi"))
	}).Should(Succeed())
	pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}
	f.g.Expect(k8s.Status().Update(ctx, pvc)).To(Succeed())
	f.expectCondition("d2", "UpToDate", metav1.ConditionTrue, "Applied")

	// Removing a disk detaches it and retains its data, even though its
	// deleteOnTermination is the default true.
	f.updateVM("d2", func(s *vmapi.VirtualMachineSpec) { s.Disks = s.Disks[:1] })
	f.g.Eventually(func(g Gomega) {
		dv := &cdiv1.DataVolume{}
		g.Expect(k8s.Get(ctx, f.key("d2-disk-scratch"), dv)).To(Succeed())
		g.Expect(dv.OwnerReferences).To(BeEmpty())
		g.Expect(dv.Labels[kvmv1.LabelRetainedFrom]).To(Equal("d2"))
		kv := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("d2"), kv)).To(Succeed())
		for _, v := range kv.Spec.Template.Spec.Volumes {
			g.Expect(v.Name).ToNot(Equal("disk-scratch"))
		}
	}).Should(Succeed())

	// Re-adding it with the same source re-adopts it.
	f.updateVM("d2", func(s *vmapi.VirtualMachineSpec) {
		s.Disks = append(s.Disks, vmapi.DiskSpec{Name: "scratch", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](1)})
	})
	f.g.Eventually(func(g Gomega) {
		dv := &cdiv1.DataVolume{}
		g.Expect(k8s.Get(ctx, f.key("d2-disk-scratch"), dv)).To(Succeed())
		g.Expect(dv.Labels).ToNot(HaveKey(kvmv1.LabelRetainedFrom))
		g.Expect(dv.OwnerReferences).To(HaveLen(1))
	}).Should(Succeed())
}

func TestDiskLostAndChildRecreated(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("rec", nil), f.machine("rec", true))
	f.playCDI("rec")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("rec"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.playKubeVirt("rec")
	f.expectCondition("rec", "InfrastructureReady", metav1.ConditionTrue, "Running")

	// Deleting the kubevirt.io VM out of band: it is re-created against the
	// existing disks. (envtest has no garbage collector, so the test removes
	// the foreground finalizer itself.)
	kv := &kubevirtv1.VirtualMachine{}
	f.g.Expect(k8s.Get(ctx, f.key("rec"), kv)).To(Succeed())
	oldUID := kv.UID
	f.g.Expect(k8s.Delete(ctx, kv)).To(Succeed())
	f.g.Eventually(func(g Gomega) {
		fresh := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("rec"), fresh)).To(Succeed())
		g.Expect(fresh.UID).ToNot(Equal(oldUID))
	}).Should(Succeed())

	// A provisioned PVC replaced out of band is not accepted as the disk.
	pvc := &corev1.PersistentVolumeClaim{}
	f.g.Expect(k8s.Get(ctx, f.key("rec-disk-data"), pvc)).To(Succeed())
	f.g.Expect(k8s.Delete(ctx, pvc)).To(Succeed())
	f.g.Eventually(func(g Gomega) {
		cur := &corev1.PersistentVolumeClaim{}
		err := k8s.Get(ctx, f.key("rec-disk-data"), cur)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).ToNot(HaveOccurred())
		cur.Finalizers = nil // envtest has no pvc-protection controller
		g.Expect(k8s.Update(ctx, cur)).To(Succeed())
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("rec-disk-data"), cur))).To(BeTrue())
	}).Should(Succeed())
	f.g.Expect(k8s.Delete(ctx, &kubevirtv1.VirtualMachineInstance{ObjectMeta: metav1.ObjectMeta{Name: "rec", Namespace: f.ns}})).To(Succeed())
	f.playCDI("rec") // CDI re-creating the PVC from the live DataVolume
	m := f.expectCondition("rec", "InfrastructureReady", metav1.ConditionFalse, "DiskLost")
	// Caught either as soon as the PVC disappears, or when CDI re-creates it.
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(Or(
		ContainSubstring("was replaced"), ContainSubstring("is gone")))
}

func TestDeletionRetainsAndDeletes(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("bye", nil), f.machine("bye", true))
	f.playCDI("bye")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("bye"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.expectCondition("bye", "InfrastructureReady", metav1.ConditionFalse, "Starting")

	// Deleting the portable VM: the core deletes the KubeVirtMachine, which
	// deletes its kubevirt.io VM (waiting for it), then its disks.
	f.g.Expect(k8s.Delete(ctx, &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "bye", Namespace: f.ns}})).To(Succeed())
	f.g.Eventually(func(g Gomega) {
		kv := &kubevirtv1.VirtualMachine{}
		err := k8s.Get(ctx, f.key("bye"), kv)
		if apierrors.IsNotFound(err) {
			return
		}
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(kv.DeletionTimestamp).ToNot(BeNil())
		kv.Finalizers = nil // play the garbage collector
		g.Expect(k8s.Update(ctx, kv)).To(Succeed())
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("bye"), kv))).To(BeTrue())
	}).Should(Succeed())

	f.g.Eventually(func(g Gomega) {
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("bye"), &kvmv1.KubeVirtMachine{}))).To(BeTrue())
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("bye"), &vmapi.VirtualMachine{}))).To(BeTrue())
	}).Should(Succeed())

	kept := &cdiv1.DataVolume{}
	f.g.Expect(k8s.Get(ctx, f.key("bye-disk-data"), kept)).To(Succeed())
	f.g.Expect(kept.Labels[kvmv1.LabelRetainedFrom]).To(Equal("bye"))
	f.g.Expect(kept.Annotations).ToNot(HaveKey(kvmv1.AnnotationMachineUID))
	keptPVC := &corev1.PersistentVolumeClaim{}
	f.g.Expect(k8s.Get(ctx, f.key("bye-disk-data"), keptPVC)).To(Succeed())
	f.g.Expect(keptPVC.Labels[kvmv1.LabelRetainedFrom]).To(Equal("bye"))

	for _, gone := range []string{"bye-boot", "bye-disk-scratch"} {
		dv := &cdiv1.DataVolume{}
		err := k8s.Get(ctx, f.key(gone), dv)
		f.g.Expect(apierrors.IsNotFound(err) || dv.DeletionTimestamp != nil).To(BeTrue(), gone)
	}
}

func verbs(ns, name string) []string {
	calls := callsFor(ns, name)
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Verb)
	}
	return out
}

func count(list []string, v string) int {
	n := 0
	for _, s := range list {
		if s == v {
			n++
		}
	}
	return n
}

// TestPVCReplacedWhileProvisioningIsNotLost: CDI hands a cross-namespace
// clone over by re-creating the PVC, so a PVC replaced before its DataVolume
// succeeds is the normal path, not a lost disk.
func TestPVCReplacedWhileProvisioningIsNotLost(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("xfer", nil), f.machine("xfer", true))
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.Get(ctx, f.key("xfer-boot"), &cdiv1.DataVolume{})).To(Succeed())
	}).Should(Succeed())

	// A bound PVC appears while the DataVolume is still cloning ...
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "xfer-boot", Namespace: f.ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
		},
	}
	f.create(pvc)
	pvc.Status.Phase = corev1.ClaimBound
	f.g.Expect(k8s.Status().Update(ctx, pvc)).To(Succeed())
	f.g.Consistently(func(g Gomega) {
		for _, d := range f.getMachine(g, "xfer").Status.Disks {
			g.Expect(d.PVCUID).To(BeEmpty(), "not pinned before the DataVolume succeeds")
		}
	}).Should(Succeed())

	// ... and is replaced by the hand-over, then the import completes.
	f.g.Expect(k8s.Delete(ctx, pvc)).To(Succeed())
	f.g.Eventually(func(g Gomega) {
		cur := &corev1.PersistentVolumeClaim{}
		if err := k8s.Get(ctx, f.key("xfer-boot"), cur); apierrors.IsNotFound(err) {
			return
		}
		cur.Finalizers = nil
		g.Expect(k8s.Update(ctx, cur)).To(Succeed())
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("xfer-boot"), cur))).To(BeTrue())
	}).Should(Succeed())
	f.playCDI("xfer")
	f.expectCondition("xfer", "InfrastructureReady", metav1.ConditionFalse, "Starting")
}

// TestForeignDiskOrSecretBlocksTheVM: a DataVolume or Secret under a child's
// name that belongs to someone else is a NameConflict, and the VM is not
// created naming it.
func TestForeignDiskOrSecretBlocksTheVM(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()

	foreignDV := &cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "fdv-disk-data", Namespace: f.ns},
		Spec: cdiv1.DataVolumeSpec{
			Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
			Storage: &cdiv1.StorageSpec{},
		},
	}
	f.create(foreignDV, f.vm("fdv", nil), f.machine("fdv", true))
	m := f.expectCondition("fdv", "InfrastructureReady", metav1.ConditionFalse, "NameConflict")
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(ContainSubstring("DataVolume fdv-disk-data"))
	f.g.Consistently(func(g Gomega) {
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("fdv"), &kubevirtv1.VirtualMachine{}))).To(BeTrue())
	}).Should(Succeed())

	foreignSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fsec-cloudinit", Namespace: f.ns}}
	f.create(foreignSecret, f.vm("fsec", nil), f.machine("fsec", true))
	m = f.expectCondition("fsec", "InfrastructureReady", metav1.ConditionFalse, "NameConflict")
	f.g.Expect(condition(m, "InfrastructureReady").Message).To(ContainSubstring("Secret fsec-cloudinit"))
	f.g.Consistently(func(g Gomega) {
		g.Expect(apierrors.IsNotFound(k8s.Get(ctx, f.key("fsec"), &kubevirtv1.VirtualMachine{}))).To(BeTrue())
	}).Should(Succeed())
}

// TestDayTwoRefusalsDoNotFreezePower: a refused day-2 disk is reported, but
// the machine stays controllable. A foreign DataVolume under a day-2 disk's
// name is a NameConflict, a blocking reason, yet it is only left out of the
// VM: power changes and other disks still apply. Only a disk the VM would
// have to name blocks the apply.
func TestDayTwoRefusalsDoNotFreezePower(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()
	f.create(f.vm("frz", nil), f.machine("frz", true))
	f.playCDI("frz")
	f.g.Eventually(func(g Gomega) { g.Expect(k8s.Get(ctx, f.key("frz"), &kubevirtv1.VirtualMachine{})).To(Succeed()) }).Should(Succeed())
	f.playKubeVirt("frz")
	f.expectCondition("frz", "InfrastructureReady", metav1.ConditionTrue, "Running")

	// A day-2 disk whose name is taken.
	f.create(&cdiv1.DataVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "frz-disk-extra", Namespace: f.ns},
		Spec: cdiv1.DataVolumeSpec{
			Source:  &cdiv1.DataVolumeSource{Blank: &cdiv1.DataVolumeBlankImage{}},
			Storage: &cdiv1.StorageSpec{},
		},
	})
	f.updateVM("frz", func(s *vmapi.VirtualMachineSpec) {
		s.BootDisk.SizeGiB = ptr.To[int64](30)
		s.Disks = append(s.Disks, vmapi.DiskSpec{Name: "extra", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](1)})
	})
	m := f.expectCondition("frz", "UpToDate", metav1.ConditionFalse, "NameConflict")
	f.g.Expect(condition(m, "UpToDate").Message).To(ContainSubstring("disk boot is growing to 30Gi"))
	f.g.Expect(condition(m, "UpToDate").Message).To(ContainSubstring("DataVolume frz-disk-extra exists and does not belong"))

	// Power still works, and the foreign disk is not in the VM.
	f.updateVM("frz", func(s *vmapi.VirtualMachineSpec) { s.PowerState = vmapi.PowerStateOff })
	f.g.Eventually(func(g Gomega) {
		kv := &kubevirtv1.VirtualMachine{}
		g.Expect(k8s.Get(ctx, f.key("frz"), kv)).To(Succeed())
		g.Expect(*kv.Spec.RunStrategy).To(Equal(kubevirtv1.RunStrategyHalted))
		for _, v := range kv.Spec.Template.Spec.Volumes {
			g.Expect(v.Name).ToNot(Equal("disk-extra"))
		}
	}).Should(Succeed())
}

// TestLongNames covers names longer than a label value may be (R9): the
// KubeVirtMachine's own name is refused at admission, and a long portable VM
// name is hashed into its label, so its children are still created.
func TestLongNames(t *testing.T) {
	f := newFixture(t)
	ensureCluster(f.g)
	ctx := context.Background()

	long := f.machine(strings.Repeat("m", 64), true)
	err := k8s.Create(ctx, long)
	f.g.Expect(err).To(HaveOccurred())
	f.g.Expect(err.Error()).To(ContainSubstring("at most 63 characters"))

	portable := "web-" + strings.Repeat("x", 120)
	vm := f.vm(portable, func(s *vmapi.VirtualMachineSpec) { s.InfrastructureRef.Name = "lm" })
	m := f.machine("lm", false)
	m.Annotations = map[string]string{kvmv1.AnnotationVirtualMachine: portable}
	f.create(vm, m)

	kv := &kubevirtv1.VirtualMachine{}
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.Get(ctx, f.key("lm"), kv)).To(Succeed())
	}).Should(Succeed())
	got := kv.Labels[kvmv1.LabelVirtualMachine]
	f.g.Expect(len(got)).To(BeNumerically("<=", 63))
	f.g.Expect(got).To(HavePrefix("web-xxx"))
	f.g.Expect(kv.Labels[kvmv1.LabelMachine]).To(Equal("lm"))

	dvs := &cdiv1.DataVolumeList{}
	f.g.Eventually(func(g Gomega) {
		g.Expect(k8s.List(ctx, dvs, client.InNamespace(f.ns), client.MatchingLabels{kvmv1.LabelMachine: "lm"})).To(Succeed())
		g.Expect(dvs.Items).To(HaveLen(3))
	}).Should(Succeed())
	for _, dv := range dvs.Items {
		f.g.Expect(dv.Labels[kvmv1.LabelVirtualMachine]).To(Equal(got))
	}
}
