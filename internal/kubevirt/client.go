// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package kubevirt calls the KubeVirt subresources the provider needs: a hard
// stop of a VirtualMachine, and pausing and unpausing a
// VirtualMachineInstance. Ordinary objects go through the controller-runtime
// client; these are imperative endpoints on the subresources.kubevirt.io API.
package kubevirt

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
)

// Client is the subresource surface the controller uses. Tests substitute a
// recording fake.
type Client interface {
	// Stop stops a VirtualMachine with the given grace period.
	Stop(ctx context.Context, namespace, name string, gracePeriod int64) error
	// Pause pauses a VirtualMachineInstance.
	Pause(ctx context.Context, namespace, name string) error
	// Unpause unpauses a VirtualMachineInstance.
	Unpause(ctx context.Context, namespace, name string) error
}

type restClient struct {
	rc rest.Interface
}

// New returns a Client for the cluster described by cfg.
func New(cfg *rest.Config) (Client, error) {
	c := rest.CopyConfig(cfg)
	c.GroupVersion = &schema.GroupVersion{Group: "subresources.kubevirt.io", Version: "v1"}
	c.APIPath = "/apis"
	c.ContentType = runtime.ContentTypeJSON
	c.NegotiatedSerializer = serializer.NewCodecFactory(runtime.NewScheme()).WithoutConversion()
	rc, err := rest.RESTClientFor(c)
	if err != nil {
		return nil, fmt.Errorf("building the KubeVirt subresource client: %w", err)
	}
	return &restClient{rc: rc}, nil
}

func (c *restClient) put(ctx context.Context, namespace, resource, name, sub string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.rc.Put().Namespace(namespace).Resource(resource).Name(name).SubResource(sub).
		Body(raw).Do(ctx).Error()
}

func (c *restClient) Stop(ctx context.Context, namespace, name string, gracePeriod int64) error {
	return c.put(ctx, namespace, "virtualmachines", name, "stop", map[string]any{"gracePeriod": gracePeriod})
}

func (c *restClient) Pause(ctx context.Context, namespace, name string) error {
	return c.put(ctx, namespace, "virtualmachineinstances", name, "pause", map[string]any{})
}

func (c *restClient) Unpause(ctx context.Context, namespace, name string) error {
	return c.put(ctx, namespace, "virtualmachineinstances", name, "unpause", map[string]any{})
}

// Call is one recorded subresource call.
type Call struct {
	Verb, Namespace, Name string
	GracePeriod           int64
}

// Recorder is a Client that records calls and returns Err, for tests.
type Recorder struct {
	mu    sync.Mutex
	Calls []Call
	Err   error
}

var _ Client = &Recorder{}

func (r *Recorder) record(c Call) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Calls = append(r.Calls, c)
	return r.Err
}

// Snapshot returns a copy of the recorded calls.
func (r *Recorder) Snapshot() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.Calls...)
}

func (r *Recorder) Stop(_ context.Context, ns, name string, gp int64) error {
	return r.record(Call{Verb: "stop", Namespace: ns, Name: name, GracePeriod: gp})
}

func (r *Recorder) Pause(_ context.Context, ns, name string) error {
	return r.record(Call{Verb: "pause", Namespace: ns, Name: name})
}

func (r *Recorder) Unpause(_ context.Context, ns, name string) error {
	return r.record(Call{Verb: "unpause", Namespace: ns, Name: name})
}
