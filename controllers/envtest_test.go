// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package controllers_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
	"github.com/vm-api/vm-api-provider-kubevirt/controllers"
	"github.com/vm-api/vm-api-provider-kubevirt/internal/kubevirt"
)

var (
	k8s      client.Client
	recorder = &kubevirt.Recorder{}
)

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("KUBEBUILDER_ASSETS not set; run `make test`")
		os.Exit(0)
	}
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(os.Stderr)))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "config", "crd", "bases"),
			filepath.Join("..", "config", "crd", "vm-api"),
			filepath.Join("..", "test", "crds"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		panic(err)
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, vmapi.AddToScheme,
		kvmv1.AddToScheme, kubevirtv1.AddToScheme, instancetypev1beta1.AddToScheme, cdiv1.AddToScheme} {
		if err := add(scheme); err != nil {
			panic(err)
		}
	}
	if k8s, err = client.New(cfg, client.Options{Scheme: scheme}); err != nil {
		panic(err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Client:  client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		panic(err)
	}
	if err := controllers.AddToManager(mgr, controllers.Options{
		KubeVirt: recorder, DiscoveryInterval: 200 * time.Millisecond,
		ImageSourceNamespaces: []string{"golden-images"},
	}); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := mgr.Start(ctx); err != nil {
			panic(err)
		}
	}()

	code := m.Run()
	cancel()
	_ = env.Stop()
	os.Exit(code)
}

const timeout, poll = 20 * time.Second, 100 * time.Millisecond

// fixture is one namespace with the cluster-side objects a machine needs.
type fixture struct {
	t  *testing.T
	g  Gomega
	ns string
}

func newFixture(t *testing.T) *fixture {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(timeout)
	g.SetDefaultEventuallyPollingInterval(poll)
	g.SetDefaultConsistentlyDuration(time.Second)
	f := &fixture{t: t, g: g, ns: "ns-" + uuid.NewString()[:8]}
	ctx := context.Background()
	g.Expect(k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: f.ns}})).To(Succeed())

	ds := &cdiv1.DataSource{
		ObjectMeta: metav1.ObjectMeta{Name: "fedora", Namespace: f.ns, Labels: map[string]string{
			"instancetype.kubevirt.io/default-instancetype": "u1.small",
			"instancetype.kubevirt.io/default-preference":   "fedora",
		}},
		Spec: cdiv1.DataSourceSpec{Source: cdiv1.DataSourceSource{PVC: &cdiv1.DataVolumeSourcePVC{Namespace: f.ns, Name: "fedora-pvc"}}},
	}
	g.Expect(k8s.Create(ctx, ds)).To(Succeed())
	nad := &unstructured.Unstructured{}
	nad.SetAPIVersion("k8s.cni.cncf.io/v1")
	nad.SetKind("NetworkAttachmentDefinition")
	nad.SetNamespace(f.ns)
	nad.SetName("storage-br")
	g.Expect(k8s.Create(ctx, nad)).To(Succeed())
	g.Expect(k8s.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "userdata", Namespace: f.ns},
		Data:       map[string][]byte{"user-data": []byte("#cloud-config\npackages: [nginx]\n")},
	})).To(Succeed())
	return f
}

func init() {
	// Cluster-scoped prerequisites, created once.
	ensureCluster = func(g Gomega) {
		ctx := context.Background()
		for _, obj := range []client.Object{
			&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}, Provisioner: "example.com/csi",
				AllowVolumeExpansion: ptr.To(true)},
			&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fixed"}, Provisioner: "example.com/csi"},
			&instancetypev1beta1.VirtualMachineClusterInstancetype{ObjectMeta: metav1.ObjectMeta{Name: "u1.small"}},
			&instancetypev1beta1.VirtualMachineClusterPreference{ObjectMeta: metav1.ObjectMeta{Name: "fedora"}},
		} {
			if err := k8s.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
				g.Expect(err).ToNot(HaveOccurred())
			}
		}
	}
}

var ensureCluster func(Gomega)

func image(name string) *vmapi.ObjectReference {
	return &vmapi.ObjectReference{APIGroup: "cdi.kubevirt.io", Kind: "DataSource", Name: name}
}

// vm returns a vm-api.io VirtualMachine pointing at a KubeVirtMachine of the
// same name.
func (f *fixture) vm(name string, mutate func(*vmapi.VirtualMachineSpec)) *vmapi.VirtualMachine {
	mem := resource.MustParse("2Gi")
	vm := &vmapi.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns},
		Spec: vmapi.VirtualMachineSpec{
			InfrastructureRef: vmapi.ObjectReference{APIGroup: kvmv1.GroupName, Kind: "KubeVirtMachine", Name: name},
			InstanceType:      &vmapi.InstanceTypeSpec{Resources: &vmapi.ResourceSpec{CPUs: 2, Memory: &mem}},
			BootDisk:          &vmapi.BootDiskSpec{Source: vmapi.DiskSource{Image: image("fedora")}, SizeGiB: ptr.To[int64](10), StorageClassName: "standard"},
			Disks: []vmapi.DiskSpec{
				{Name: "data", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](5), DeleteOnTermination: ptr.To(false)},
				{Name: "scratch", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](1)},
			},
			Network: &vmapi.NetworkSpec{Interfaces: []vmapi.NetworkInterfaceSpec{
				{Name: "primary"},
				{Name: "storage", Network: &vmapi.ObjectReference{APIGroup: "k8s.cni.cncf.io", Kind: "NetworkAttachmentDefinition", Name: "storage-br"},
					Addresses: []string{"192.168.50.10/24"}, Gateway4: ptr.To("192.168.50.1"), DHCP4: ptr.To(false)},
			}},
			Bootstrap:     &vmapi.BootstrapSpec{CloudInit: &vmapi.CloudInitSpec{UserData: &vmapi.SecretKeySelector{Name: "userdata", Key: "user-data"}}},
			SSHPublicKeys: []string{"ssh-ed25519 AAAA test"},
		},
	}
	if mutate != nil {
		mutate(&vm.Spec)
	}
	return vm
}

func (f *fixture) machine(name string, annotate bool) *kvmv1.KubeVirtMachine {
	m := &kvmv1.KubeVirtMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns}}
	if annotate {
		m.Annotations = map[string]string{kvmv1.AnnotationVirtualMachine: name}
	}
	return m
}

func (f *fixture) create(objs ...client.Object) {
	f.t.Helper()
	for _, o := range objs {
		f.g.Expect(k8s.Create(context.Background(), o)).To(Succeed())
	}
}

func (f *fixture) key(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: f.ns, Name: name}
}

func (f *fixture) getMachine(g Gomega, name string) *kvmv1.KubeVirtMachine {
	m := &kvmv1.KubeVirtMachine{}
	g.Expect(k8s.Get(context.Background(), f.key(name), m)).To(Succeed())
	return m
}

func condition(m *kvmv1.KubeVirtMachine, t string) *metav1.Condition {
	return meta.FindStatusCondition(m.Status.Conditions, t)
}

// expectCondition waits for a machine condition's status and reason.
func (f *fixture) expectCondition(name, t string, status metav1.ConditionStatus, reason string) *kvmv1.KubeVirtMachine {
	f.t.Helper()
	var m *kvmv1.KubeVirtMachine
	f.g.Eventually(func(g Gomega) {
		m = f.getMachine(g, name)
		c := condition(m, t)
		g.Expect(c).ToNot(BeNil())
		g.Expect(c.Status).To(Equal(status), c.Message)
		g.Expect(c.Reason).To(Equal(reason), c.Message)
	}).Should(Succeed())
	return m
}

// playCDI marks every DataVolume of a machine Succeeded with a bound PVC.
func (f *fixture) playCDI(machine string) {
	f.t.Helper()
	ctx := context.Background()
	f.g.Eventually(func(g Gomega) {
		list := &cdiv1.DataVolumeList{}
		g.Expect(k8s.List(ctx, list, client.InNamespace(f.ns), client.MatchingLabels{kvmv1.LabelMachine: machine})).To(Succeed())
		g.Expect(list.Items).To(HaveLen(3), "every disk of the fixture VM")
		for i := range list.Items {
			dv := &list.Items[i]
			size := resource.MustParse("1Gi")
			if q, ok := dv.Spec.Storage.Resources.Requests[corev1.ResourceStorage]; ok {
				size = q
			}
			pvc := &corev1.PersistentVolumeClaim{}
			if err := k8s.Get(ctx, f.key(dv.Name), pvc); apierrors.IsNotFound(err) {
				pvc = &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: dv.Name, Namespace: f.ns, OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "cdi.kubevirt.io/v1beta1", Kind: "DataVolume", Name: dv.Name, UID: dv.UID, Controller: ptr.To(true)}}},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						StorageClassName: dv.Spec.Storage.StorageClassName,
						Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
					},
				}
				g.Expect(k8s.Create(ctx, pvc)).To(Succeed())
			}
			if pvc.Status.Phase != corev1.ClaimBound {
				pvc.Status.Phase = corev1.ClaimBound
				pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: pvc.Spec.Resources.Requests[corev1.ResourceStorage]}
				g.Expect(k8s.Status().Update(ctx, pvc)).To(Succeed())
			}
			if dv.Status.Phase != cdiv1.Succeeded {
				dv.Status.Phase = cdiv1.Succeeded
				g.Expect(k8s.Status().Update(ctx, dv)).To(Succeed())
			}
		}
	}).Should(Succeed())
}

// playKubeVirt runs a VMI for the machine's kubevirt.io VM.
func (f *fixture) playKubeVirt(name string) {
	f.t.Helper()
	ctx := context.Background()
	vmi := &kubevirtv1.VirtualMachineInstance{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.ns, Labels: map[string]string{kvmv1.LabelMachine: name}},
	}
	f.g.Expect(k8s.Create(ctx, vmi)).To(Succeed())
	vmi.Status.Phase = kubevirtv1.Running
	vmi.Status.NodeName = "node-1"
	vmi.Status.Conditions = []kubevirtv1.VirtualMachineInstanceCondition{{Type: kubevirtv1.VirtualMachineInstanceReady, Status: corev1.ConditionTrue}}
	vmi.Status.Interfaces = []kubevirtv1.VirtualMachineInstanceNetworkInterface{
		{Name: "primary", IP: "10.244.0.7"}, {Name: "storage", IPs: []string{"192.168.50.10", "fe80::1"}},
	}
	f.g.Expect(k8s.Status().Update(ctx, vmi)).To(Succeed())
}

func (f *fixture) setVMIPaused(name, reason string) {
	f.t.Helper()
	ctx := context.Background()
	f.g.Eventually(func(g Gomega) {
		vmi := &kubevirtv1.VirtualMachineInstance{}
		g.Expect(k8s.Get(ctx, f.key(name), vmi)).To(Succeed())
		vmi.Status.Conditions = append(vmi.Status.Conditions, kubevirtv1.VirtualMachineInstanceCondition{
			Type: kubevirtv1.VirtualMachineInstancePaused, Status: corev1.ConditionTrue, Reason: reason})
		g.Expect(k8s.Status().Update(ctx, vmi)).To(Succeed())
	}).Should(Succeed())
}

func (f *fixture) updateVM(name string, mutate func(*vmapi.VirtualMachineSpec)) {
	f.t.Helper()
	f.g.Eventually(func(g Gomega) {
		vm := &vmapi.VirtualMachine{}
		g.Expect(k8s.Get(context.Background(), f.key(name), vm)).To(Succeed())
		mutate(&vm.Spec)
		g.Expect(k8s.Update(context.Background(), vm)).To(Succeed())
	}).Should(Succeed())
}

// callsFor returns the recorded subresource calls for one VM.
func callsFor(ns, name string) []kubevirt.Call {
	var out []kubevirt.Call
	for _, c := range recorder.Snapshot() {
		if c.Namespace == ns && c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

// TestDiscoveryRunsWithoutLeadership guards a rolling update: a standby
// replica must report ready, so the API waiter must not need leadership.
func TestDiscoveryRunsWithoutLeadership(t *testing.T) {
	var w interface{ NeedLeaderElection() bool } = controllers.NewWaiterForTest()
	if w.NeedLeaderElection() {
		t.Fatal("the API waiter must run on every replica")
	}
}
