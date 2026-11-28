// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

// Package e2e drives a real KubeVirt guest through the portable vm-api.io
// API alone, on the cluster hack/e2e/up.sh creates. Run with `make e2e`.
package e2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"golang.org/x/crypto/ssh"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
)

const (
	ns       = "team-a"
	name     = "e2e-01"
	guestIP  = "192.168.50.10"
	userData = "#cloud-config\nruncmd:\n  - [sh, -c, 'echo vm-api > /var/lib/vm-api-e2e']\n"
)

var (
	root    = filepath.Join("..", "..")
	state   = filepath.Join(root, ".e2e")
	profile = envOr("PROFILE", "local-arm64")
	cluster = envOr("CLUSTER_NAME", "vmapi-kubevirt")
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func newClient(t *testing.T) client.Client {
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join(state, "kubeconfig"))
	if err != nil {
		t.Fatalf("no e2e cluster; run make e2e-up: %v", err)
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, vmapi.AddToScheme,
		kvmv1.AddToScheme, kubevirtv1.AddToScheme, cdiv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// sshKey writes an ed25519 key pair and returns the private key path and the
// authorized_keys line.
func sshKey(t *testing.T) (string, string) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return path, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " vm-api-e2e"
}

func run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+filepath.Join(state, "kubeconfig"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// guest runs a command in the guest over virtctl ssh.
func guest(t *testing.T, key, command string) (string, error) {
	return run(t, filepath.Join(state, "virtctl"), "ssh", "-n", ns, "--username", "fedora",
		"--identity-file", key, "--local-ssh-opts=-o StrictHostKeyChecking=no",
		"--local-ssh-opts=-o UserKnownHostsFile=/dev/null", "--local-ssh-opts=-o ConnectTimeout=20",
		"--command", command, "vmi/"+name)
}

func runtimeCLI() string {
	if os.Getenv("KIND_EXPERIMENTAL_PROVIDER") == "podman" {
		return "podman"
	}
	if exec.Command("docker", "info").Run() != nil {
		return "podman"
	}
	return "docker"
}

func portableVM(pubKey string) *vmapi.VirtualMachine {
	mem := resource.MustParse("2Gi") // the Fedora preference requires 2Gi
	// Secure Boot and the TPM are x86-only in KubeVirt: arm64 QEMU has no TPM
	// device model (findings F17).
	x86 := profile == "full"
	return &vmapi.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: vmapi.VirtualMachineSpec{
			InfrastructureRef: vmapi.ObjectReference{APIGroup: kvmv1.GroupName, Kind: "KubeVirtMachine", Name: name},
			PowerState:        vmapi.PowerStateOn,
			PowerOffMode:      vmapi.PowerOpModeTrySoft,
			InstanceType:      &vmapi.InstanceTypeSpec{Resources: &vmapi.ResourceSpec{CPUs: 2, Memory: &mem}},
			Firmware:          &vmapi.FirmwareSpec{Type: vmapi.FirmwareTypeUEFI, SecureBoot: ptr.To(x86), TPM: ptr.To(x86)},
			BootDisk: &vmapi.BootDiskSpec{
				Source:           vmapi.DiskSource{Image: &vmapi.ObjectReference{APIGroup: "cdi.kubevirt.io", Kind: "DataSource", Name: "fedora"}},
				SizeGiB:          ptr.To[int64](8),
				StorageClassName: "standard",
			},
			Disks: []vmapi.DiskSpec{{
				Name: "data", Source: vmapi.DiskSource{Blank: true}, SizeGiB: ptr.To[int64](1),
				StorageClassName: "standard", DeleteOnTermination: ptr.To(false),
			}},
			Network: &vmapi.NetworkSpec{
				HostName:      ptr.To(name + ".team-a.example.com"),
				Nameservers:   []string{"10.96.0.10"},
				SearchDomains: []string{"team-a.example.com"},
				Interfaces: []vmapi.NetworkInterfaceSpec{
					{Name: "primary", DHCP4: ptr.To(true)},
					{Name: "storage", Network: &vmapi.ObjectReference{APIGroup: "k8s.cni.cncf.io", Kind: "NetworkAttachmentDefinition", Name: "storage-br"},
						Addresses: []string{guestIP + "/24"}, Gateway4: ptr.To("192.168.50.1"), DHCP4: ptr.To(false)},
				},
			},
			Bootstrap:     &vmapi.BootstrapSpec{CloudInit: &vmapi.CloudInitSpec{UserData: &vmapi.SecretKeySelector{Name: name + "-userdata", Key: "user-data"}}},
			SSHPublicKeys: []string{pubKey},
			FailureDomain: ptr.To("zone-a"),
			Tags:          map[string]string{"owner": "team-a", "environment": "e2e"},
		},
	}
}

func getVM(g Gomega, c client.Client) *vmapi.VirtualMachine {
	vm := &vmapi.VirtualMachine{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, vm)).To(Succeed())
	return vm
}

func setPower(t *testing.T, c client.Client, state vmapi.PowerState, mode vmapi.PowerOpMode) {
	t.Helper()
	Eventually(func(g Gomega) {
		vm := getVM(g, c)
		vm.Spec.PowerState, vm.Spec.PowerOffMode = state, mode
		g.Expect(c.Update(context.Background(), vm)).To(Succeed())
	}).WithTimeout(time.Minute).Should(Succeed())
}

// waitPower waits for the portable object to report a power state and a
// Ready condition, with no edit to it in between: the core reflects
// provider changes after readiness on its own.
func waitPower(t *testing.T, c client.Client, want vmapi.PowerState, reason string, timeout time.Duration) {
	t.Helper()
	start := time.Now()
	Eventually(func(g Gomega) {
		vm := getVM(g, c)
		g.Expect(vm.Status.PowerState).To(Equal(want))
		ready := meta.FindStatusCondition(vm.Status.Conditions, "Ready")
		g.Expect(ready).ToNot(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), ready.Message)
		g.Expect(ready.Reason).To(Equal(reason))
	}).WithTimeout(timeout).WithPolling(5 * time.Second).Should(Succeed())
	t.Logf("%s/%s after %s", want, reason, time.Since(start).Round(time.Second))
}

func TestCompleteVirtualMachine(t *testing.T) {
	RegisterTestingT(t)
	c := newClient(t)
	ctx := context.Background()
	key, pub := sshKey(t)

	// Start clean.
	_ = c.Delete(ctx, &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})
	Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &vmapi.VirtualMachine{}))
	}).WithTimeout(5 * time.Minute).Should(BeTrue())
	_ = c.Delete(ctx, &cdiv1.DataVolume{ObjectMeta: metav1.ObjectMeta{Name: name + "-disk-data", Namespace: ns}})
	_ = c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-userdata", Namespace: ns}})

	t.Log("create the portable VirtualMachine and its KubeVirtMachine")
	Expect(c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-userdata", Namespace: ns},
		StringData: map[string]string{"user-data": userData},
	})).To(Succeed())
	Expect(c.Create(ctx, portableVM(pub))).To(Succeed())
	machine := &kvmv1.KubeVirtMachine{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: ns, Annotations: map[string]string{kvmv1.AnnotationVirtualMachine: name},
	}}
	if profile == "local-arm64" {
		// Emulated arm64: replace host-passthrough (hack/e2e/manifests/tcg-cpu-hook.yaml).
		machine.Spec.TemplateAnnotations = map[string]string{"hooks.kubevirt.io/hookSidecars": `[{"args":["--version","v1alpha2"],` +
			`"configMap":{"name":"tcg-cpu-hook","key":"hook.sh","hookPath":"/usr/bin/onDefineDomain"}}]`}
	}
	Expect(c.Create(ctx, machine)).To(Succeed())

	t.Run("reaches Ready with addresses", func(t *testing.T) {
		RegisterTestingT(t)
		waitPower(t, c, vmapi.PowerStateOn, "Running", 40*time.Minute)
		Eventually(func(g Gomega) {
			vm := getVM(g, c)
			g.Expect(vm.Status.ProviderID).To(Equal("kubevirt://" + ns + "/" + name))
			g.Expect(vm.Status.Addresses).To(ContainElement(HaveField("Interface", "primary")))
			up := meta.FindStatusCondition(vm.Status.Conditions, "UpToDate")
			g.Expect(up).ToNot(BeNil())
			// Exactly the one honest gap of this sample: user-data is
			// supplied, so the FQDN's domain is not written for the user.
			g.Expect(up.Reason).To(Equal("UnsupportedByProvider"), up.Message)
			g.Expect(up.Message).To(Equal("spec.network.hostName domain is not applied: bootstrap user-data "+
				"is supplied, so the provider does not write cloud-config; set fqdn in your user-data"), "exactly one gap")
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	t.Run("direct edits to the kubevirt.io VM spec are refused", func(t *testing.T) {
		RegisterTestingT(t)
		// config/policy: the VM's spec is derived from the portable object.
		kv := &kubevirtv1.VirtualMachine{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, kv)).To(Succeed())
		kv.Spec.Template.Spec.Domain.Devices.AutoattachSerialConsole = ptr.To(false)
		err := c.Update(ctx, kv)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "%v", err)
		Expect(err.Error()).To(ContainSubstring("change the vm-api.io VirtualMachine " + name))
	})

	t.Run("guest is configured as asked", func(t *testing.T) {
		RegisterTestingT(t)
		var out string
		Eventually(func() error {
			var err error
			out, err = guest(t, key, "hostname; cat /var/lib/vm-api-e2e; ip -4 -o addr; ip route; "+
				"cat /etc/resolv.conf /run/systemd/resolve/resolv.conf 2>/dev/null; lsblk -b -d -n -o NAME,SIZE; "+
				"test -d /sys/firmware/efi && echo UEFI; test -e /dev/tpm0 && echo TPM; "+
				"mokutil --sb-state 2>/dev/null || true")
			return err
		}).WithTimeout(15*time.Minute).WithPolling(20*time.Second).Should(Succeed(), "ssh into the guest")
		t.Logf("guest:\n%s", out)
		Expect(out).To(ContainSubstring(name + "\n"))                           // host name, first label
		Expect(out).To(ContainSubstring("vm-api"))                              // user-data ran
		Expect(out).To(ContainSubstring(guestIP + "/24"))                       // static address
		Expect(out).To(MatchRegexp(`default via 192\.168\.50\.1 .*metric 101`)) // gateway route
		Expect(out).To(ContainSubstring("team-a.example.com"))                  // search domain
		Expect(out).To(MatchRegexp(`(?m)^\S+\s+1073741824$`))                   // the 1Gi data disk
		Expect(out).To(ContainSubstring("UEFI"))
		if profile == "full" {
			Expect(out).To(ContainSubstring("TPM"))
			Expect(out).To(ContainSubstring("SecureBoot enabled"))
		}
	})

	t.Run("static address is reachable on the bridge network", func(t *testing.T) {
		RegisterTestingT(t)
		// A TCP connection from the kind node, which holds the bridge's
		// gateway address, to the guest's SSH port on its static address:
		// L2 over the Multus bridge and the guest's own network-config.
		Eventually(func() (string, error) {
			return run(t, runtimeCLI(), "exec", cluster+"-control-plane", "bash", "-c",
				"timeout 5 bash -c '</dev/tcp/"+guestIP+"/22' && echo reachable")
		}).WithTimeout(2 * time.Minute).WithPolling(10 * time.Second).Should(ContainSubstring("reachable"))
	})

	t.Run("suspend and resume", func(t *testing.T) {
		RegisterTestingT(t)
		setPower(t, c, vmapi.PowerStateSuspended, vmapi.PowerOpModeTrySoft)
		waitPower(t, c, vmapi.PowerStateSuspended, "Suspended", 5*time.Minute)
		setPower(t, c, vmapi.PowerStateOn, vmapi.PowerOpModeTrySoft)
		waitPower(t, c, vmapi.PowerStateOn, "Running", 5*time.Minute)
	})

	t.Run("graceful power off and on", func(t *testing.T) {
		RegisterTestingT(t)
		setPower(t, c, vmapi.PowerStateOff, vmapi.PowerOpModeTrySoft)
		waitPower(t, c, vmapi.PowerStateOff, "Stopped", 10*time.Minute)
		Eventually(func(g Gomega) { g.Expect(getVM(g, c).Status.Addresses).To(BeEmpty()) }).
			WithTimeout(time.Minute).Should(Succeed())
		setPower(t, c, vmapi.PowerStateOn, vmapi.PowerOpModeTrySoft)
		waitPower(t, c, vmapi.PowerStateOn, "Running", 30*time.Minute)
	})

	t.Run("growth the storage class cannot do is reported, not ignored", func(t *testing.T) {
		RegisterTestingT(t)
		Eventually(func(g Gomega) {
			vm := getVM(g, c)
			vm.Spec.BootDisk.SizeGiB = ptr.To[int64](9)
			g.Expect(c.Update(ctx, vm)).To(Succeed())
		}).WithTimeout(time.Minute).Should(Succeed())
		Eventually(func(g Gomega) {
			up := meta.FindStatusCondition(getVM(g, c).Status.Conditions, "UpToDate")
			g.Expect(up).ToNot(BeNil())
			g.Expect(up.Message).To(Or(ContainSubstring("does not allow expansion"), ContainSubstring("growing")))
		}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	t.Run("hard power off", func(t *testing.T) {
		RegisterTestingT(t)
		setPower(t, c, vmapi.PowerStateOff, vmapi.PowerOpModeHard)
		start := time.Now()
		waitPower(t, c, vmapi.PowerStateOff, "Stopped", 3*time.Minute)
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Minute), "a hard stop does not wait for the guest")
	})

	t.Run("delete retains the disk marked to survive", func(t *testing.T) {
		RegisterTestingT(t)
		Expect(c.Delete(ctx, &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &vmapi.VirtualMachine{}))).To(BeTrue())
			g.Expect(apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &kubevirtv1.VirtualMachine{}))).To(BeTrue())
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		dv := &cdiv1.DataVolume{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-disk-data"}, dv)).To(Succeed())
		Expect(dv.Labels[kvmv1.LabelRetainedFrom]).To(Equal(name))
		Eventually(func() bool {
			err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-boot"}, &cdiv1.DataVolume{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(2*time.Minute).Should(BeTrue(), "the boot disk is deleted")
		fmt.Println("retained:", dv.Name)
	})
}
