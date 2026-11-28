// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Command manager runs the KubeVirt provider and the vm-api.io core
// controller in one process.
package main

import (
	"flag"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	kubevirtv1 "kubevirt.io/api/core/v1"
	instancetypev1beta1 "kubevirt.io/api/instancetype/v1beta1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	vmapi "github.com/vm-api/vm-api/api/v1alpha1"

	kvmv1 "github.com/vm-api/vm-api-provider-kubevirt/api/v1alpha1"
	"github.com/vm-api/vm-api-provider-kubevirt/controllers"
)

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func main() {
	var (
		metricsAddr, probeAddr, watchNamespaces, imageNamespaces string
		leaderElect, enableCore                                  bool
		syncPeriod                                               time.Duration
		maxConcurrent                                            int
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", `The metrics endpoint address; "0" disables it.`)
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The health probe endpoint address.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Enable leader election.")
	flag.BoolVar(&enableCore, "enable-vm-api-core", true,
		"Run the vm-api.io core controller in this process. Set false when the core runs as its own "+
			"deployment; exactly one core must run against a cluster's vm-api.io objects.")
	flag.DurationVar(&syncPeriod, "sync-period", 10*time.Minute, "The full resync period.")
	flag.IntVar(&maxConcurrent, "max-concurrent-reconciles", 4, "Parallel KubeVirtMachine reconciles.")
	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated namespaces to manage; empty means all. Recommended on multi-tenant clusters.")
	flag.StringVar(&imageNamespaces, "image-source-namespaces", "",
		"Comma-separated namespaces images may be cloned from besides the machine's own.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(vmapi.AddToScheme(scheme))
	utilruntime.Must(kvmv1.AddToScheme(scheme))
	utilruntime.Must(kubevirtv1.AddToScheme(scheme))
	utilruntime.Must(instancetypev1beta1.AddToScheme(scheme))
	utilruntime.Must(cdiv1.AddToScheme(scheme))

	cacheOpts := cache.Options{SyncPeriod: &syncPeriod}
	if ns := splitList(watchNamespaces); len(ns) > 0 {
		cacheOpts.DefaultNamespaces = map[string]cache.Config{}
		for _, n := range ns {
			cacheOpts.DefaultNamespaces[n] = cache.Config{}
		}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cacheOpts,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "vm-api-provider-kubevirt.infrastructure.kubevirt.vm-api.io",
		// Secrets are read uncached, so RBAC needs only get on them. A cached
		// read would start a cluster-wide Secret informer needing list and
		// watch, which would never sync under a get-only role.
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
	})
	if err != nil {
		log.Error(err, "unable to create the manager")
		os.Exit(1)
	}

	if err := controllers.AddToManager(mgr, controllers.Options{
		ImageSourceNamespaces:   splitList(imageNamespaces),
		MaxConcurrentReconciles: maxConcurrent,
		SkipCore:                !enableCore,
	}); err != nil {
		log.Error(err, "unable to add controllers")
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		log.Error(err, "unable to add the health check")
		os.Exit(1)
	}

	log.Info("starting the manager", "vmAPICore", enableCore)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "the manager stopped")
		os.Exit(1)
	}
}
