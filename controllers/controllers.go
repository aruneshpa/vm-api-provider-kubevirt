// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package controllers wires the KubeVirt provider and the vm-api.io core
// controller into one manager.
package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"

	vmcore "github.com/vm-api/vm-api/controller/controllers/virtualmachine"

	"github.com/vm-api/vm-api-provider-kubevirt/controllers/kubevirtmachine"
	"github.com/vm-api/vm-api-provider-kubevirt/internal/kubevirt"
)

// Options configures the provider.
type Options struct {
	// ImageSourceNamespaces are namespaces images may be cloned from besides
	// the machine's own.
	ImageSourceNamespaces []string

	// MaxConcurrentReconciles bounds parallel reconciles of KubeVirtMachines.
	MaxConcurrentReconciles int

	// KubeVirt overrides the subresource client (tests).
	KubeVirt kubevirt.Client

	// DiscoveryInterval is how often missing KubeVirt APIs are polled for.
	DiscoveryInterval time.Duration

	// SkipCore leaves the vm-api.io core controller out of this manager, for
	// clusters where the core runs as its own deployment. Exactly one core
	// must run against a cluster's vm-api.io objects.
	SkipCore bool
}

// requiredAPIs must be served before the provider controller starts: its
// watches on them would otherwise fail cache sync and stop the manager.
var requiredAPIs = []schema.GroupVersionResource{
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"},
	{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"},
	{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"},
}

// AddToManager registers the vm-api.io core controller immediately, unless
// opts.SkipCore is set, and the KubeVirtMachine controller once the KubeVirt
// and CDI APIs are served. Until then the readiness probe fails with a
// message saying what is missing, rather than the manager crash-looping.
func AddToManager(mgr ctrl.Manager, opts Options) error {
	if !opts.SkipCore {
		if err := vmcore.AddToManager(mgr); err != nil {
			return fmt.Errorf("adding the vm-api.io core controller: %w", err)
		}
	}

	kv := opts.KubeVirt
	if kv == nil {
		var err error
		if kv, err = kubevirt.New(mgr.GetConfig()); err != nil {
			return err
		}
	}
	allowed := map[string]bool{}
	for _, ns := range opts.ImageSourceNamespaces {
		allowed[ns] = true
	}
	if opts.MaxConcurrentReconciles <= 0 {
		opts.MaxConcurrentReconciles = 4
	}
	if opts.DiscoveryInterval <= 0 {
		opts.DiscoveryInterval = 10 * time.Second
	}

	// The core uses the same, older events API; migrate both together.
	recorder := mgr.GetEventRecorderFor("vm-api-provider-kubevirt")
	r := &kubevirtmachine.Reconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		KubeVirt:              kv,
		Recorder:              recorder,
		ImageSourceNamespaces: allowed,
	}

	dc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	w := &waiter{mgr: mgr, dc: dc, r: r, opts: opts}
	if err := mgr.AddReadyzCheck("kubevirt-apis", w.readyz); err != nil {
		return err
	}
	return mgr.Add(w)
}

// waiter starts the provider controller once its APIs are served.
type waiter struct {
	mgr     ctrl.Manager
	dc      discovery.DiscoveryInterface
	r       *kubevirtmachine.Reconciler
	opts    Options
	started atomic.Bool
	missing atomic.Value
}

func (w *waiter) readyz(_ *http.Request) error {
	if w.started.Load() {
		return nil
	}
	if m, ok := w.missing.Load().(string); ok && m != "" {
		return errors.New("waiting for APIs: " + m)
	}
	return errors.New("waiting for the KubeVirt and CDI APIs")
}

func (w *waiter) missingAPIs() string {
	var missing string
	for _, gvr := range requiredAPIs {
		list, err := w.dc.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
		found := false
		if err == nil {
			for _, res := range list.APIResources {
				if res.Name == gvr.Resource {
					found = true
				}
			}
		}
		if !found {
			if missing != "" {
				missing += ", "
			}
			missing += gvr.Resource + "." + gvr.Group
		}
	}
	return missing
}

// NeedLeaderElection reports false: discovery and the readiness check run on
// every replica, so a standby replica becomes ready and a rolling update can
// complete. The controller it adds still runs only on the leader.
func (w *waiter) NeedLeaderElection() bool { return false }

// Start implements manager.Runnable.
func (w *waiter) Start(ctx context.Context) error {
	log := ctrl.Log.WithName("kubevirt-apis")
	lastLog := time.Time{}
	for {
		missing := w.missingAPIs()
		w.missing.Store(missing)
		if missing == "" {
			// controller-runtime's RESTMapper is dynamic and re-discovers a
			// kind on a miss, so the newly served APIs resolve without a reset.
			if err := w.r.SetupWithManager(w.mgr, w.opts.MaxConcurrentReconciles); err != nil {
				return fmt.Errorf("adding the KubeVirtMachine controller: %w", err)
			}
			w.started.Store(true)
			log.Info("KubeVirt and CDI APIs are served; KubeVirtMachine controller started")
			<-ctx.Done()
			return nil
		}
		if time.Since(lastLog) > time.Minute {
			log.Info("waiting for APIs before starting the KubeVirtMachine controller", "missing", missing)
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(w.opts.DiscoveryInterval):
		}
	}
}

// NewWaiterForTest returns an unstarted waiter, for tests.
func NewWaiterForTest() interface{ NeedLeaderElection() bool } { return &waiter{} }
