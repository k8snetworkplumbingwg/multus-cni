// Copyright (c) 2026 Multus Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	nriapi "github.com/containerd/nri/pkg/api"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	kapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
)

func testPodSandbox(id, ns, name, uid, netns string) *nriapi.PodSandbox {
	var namespaces []*nriapi.LinuxNamespace
	if netns != "" {
		namespaces = append(namespaces, &nriapi.LinuxNamespace{
			Type: "network",
			Path: netns,
		})
	}
	return &nriapi.PodSandbox{
		Id:        id,
		Namespace: ns,
		Name:      name,
		Uid:       uid,
		Linux: &nriapi.LinuxPodSandbox{
			Namespaces: namespaces,
		},
	}
}

func TestBuildIsolatedServerConfig(t *testing.T) {
	input := []byte(`{
		"cniVersion": "1.0.0",
		"name": "multus-cni-network",
		"clusterNetwork": "/host/etc/cni/net.d/10-cilium.conflist",
		"defaultNetworks": ["default/net"],
		"auxiliaryCNIChainName": "aux-chain",
		"binDir": "/custom/cni/bin",
		"cniDir": "/var/lib/cni/multus",
		"logLevel": "debug"
	}`)

	gotBytes, cniPath, err := buildIsolatedServerConfig(input)
	if err != nil {
		t.Fatalf("buildIsolatedServerConfig returned error: %v", err)
	}
	if cniPath != "/custom/cni/bin" {
		t.Errorf("cniPath = %q, want /custom/cni/bin", cniPath)
	}

	var got map[string]any
	if err := json.Unmarshal(gotBytes, &got); err != nil {
		t.Fatalf("failed to unmarshal output: %v", err)
	}
	for _, forbidden := range []string{"clusterNetwork", "defaultNetworks", "delegates", "auxiliaryCNIChainName"} {
		if _, exists := got[forbidden]; exists {
			t.Errorf("isolated config must strip %q, got %s", forbidden, string(gotBytes))
		}
	}
	if got["skipClusterNetwork"] != true {
		t.Errorf("skipClusterNetwork = %v, want true", got["skipClusterNetwork"])
	}
	if got["cniDir"] != "/var/lib/cni/multus" {
		t.Errorf("cniDir = %v, want /var/lib/cni/multus", got["cniDir"])
	}
	if got["logLevel"] != "debug" {
		t.Errorf("logLevel = %v, want debug", got["logLevel"])
	}
}

func TestNRIPluginLifecycle(t *testing.T) {
	isolatedVal := kapi.PodNetworkIsolated
	defaultVal := kapi.PodNetworkDefault

	podsByKey := map[string]*kapi.Pod{
		"default/regular": {
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "default",
				Name:        "regular",
				Annotations: map[string]string{nettypes.NetworkAttachmentAnnot: "macvlan-net"},
			},
			Spec: kapi.PodSpec{PodNetwork: &defaultVal},
		},
		"default/isolated-plain": {
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "isolated-plain",
			},
			Spec: kapi.PodSpec{PodNetwork: &isolatedVal},
		},
		"default/isolated-secondary": {
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "default",
				Name:        "isolated-secondary",
				Annotations: map[string]string{nettypes.NetworkAttachmentAnnot: "macvlan-net"},
			},
			Spec: kapi.PodSpec{PodNetwork: &isolatedVal},
		},
	}

	newPlugin := func(t *testing.T) (*NRIPlugin, *[]*skel.CmdArgs, *[]*skel.CmdArgs) {
		t.Helper()
		s := &Server{
			serverConfig: []byte(`{"cniVersion":"1.0.0","clusterNetwork":"/etc/cni/net.d/10-calico.conflist","binDir":"/opt/cni/bin"}`),
		}
		p, err := NewNRIPlugin(s, &NRIConfig{Enabled: true})
		if err != nil {
			t.Fatalf("NewNRIPlugin failed: %v", err)
		}
		var adds, dels []*skel.CmdArgs
		p.getPodFn = func(ns, name string) (*kapi.Pod, error) {
			pod, ok := podsByKey[ns+"/"+name]
			if !ok {
				return nil, errors.New("not found")
			}
			return pod, nil
		}
		p.addFn = func(args *skel.CmdArgs, _ *types.K8sArgs) ([]byte, error) {
			adds = append(adds, args)
			return nil, nil
		}
		p.delFn = func(args *skel.CmdArgs, _ *types.K8sArgs) error {
			dels = append(dels, args)
			return nil
		}
		return p, &adds, &dels
	}

	t.Run("ignores non-isolated, hostNetwork, and annotation-less isolated pods", func(t *testing.T) {
		p, adds, dels := newPlugin(t)
		ctx := context.Background()

		for _, sb := range []*nriapi.PodSandbox{
			testPodSandbox("sb-regular", "default", "regular", "uid-1", "/var/run/netns/cni-1"),
			testPodSandbox("sb-hostnet", "default", "isolated-secondary", "uid-2", ""),
			testPodSandbox("sb-plain", "default", "isolated-plain", "uid-3", "/var/run/netns/cni-3"),
		} {
			if err := p.RunPodSandbox(ctx, sb); err != nil {
				t.Fatalf("RunPodSandbox(%s) unexpected error: %v", sb.GetId(), err)
			}
			if err := p.StopPodSandbox(ctx, sb); err != nil {
				t.Fatalf("StopPodSandbox(%s) unexpected error: %v", sb.GetId(), err)
			}
			if err := p.RemovePodSandbox(ctx, sb); err != nil {
				t.Fatalf("RemovePodSandbox(%s) unexpected error: %v", sb.GetId(), err)
			}
		}
		if len(*adds) != 0 || len(*dels) != 0 {
			t.Fatalf("expected 0 adds and 0 dels, got adds=%d dels=%d", len(*adds), len(*dels))
		}
	})

	t.Run("attaches and detaches secondary networks for isolated pod without clusterNetwork", func(t *testing.T) {
		p, adds, dels := newPlugin(t)
		ctx := context.Background()
		sb := testPodSandbox("sb-iso", "default", "isolated-secondary", "uid-iso", "/var/run/netns/cni-iso")

		if err := p.RunPodSandbox(ctx, sb); err != nil {
			t.Fatalf("RunPodSandbox failed: %v", err)
		}
		if len(*adds) != 1 {
			t.Fatalf("expected 1 ADD, got %d", len(*adds))
		}
		gotAdd := (*adds)[0]
		if gotAdd.ContainerID != "sb-iso" || gotAdd.Netns != "/var/run/netns/cni-iso" || gotAdd.IfName != "" {
			t.Errorf("unexpected ADD CmdArgs: %+v", gotAdd)
		}
		if strings.Contains(string(gotAdd.StdinData), "clusterNetwork") {
			t.Errorf("ADD StdinData must not contain clusterNetwork: %s", string(gotAdd.StdinData))
		}

		if err := p.StopPodSandbox(ctx, sb); err != nil {
			t.Fatalf("StopPodSandbox failed: %v", err)
		}
		if len(*dels) != 1 {
			t.Fatalf("expected 1 DEL on StopPodSandbox, got %d", len(*dels))
		}
		if (*dels)[0].Netns != "/var/run/netns/cni-iso" {
			t.Errorf("DEL Netns = %q, want /var/run/netns/cni-iso", (*dels)[0].Netns)
		}

		// Subsequent RemovePodSandbox must not double-DEL.
		if err := p.RemovePodSandbox(ctx, sb); err != nil {
			t.Fatalf("RemovePodSandbox failed: %v", err)
		}
		if len(*dels) != 1 {
			t.Fatalf("expected no duplicate DEL on RemovePodSandbox, got %d", len(*dels))
		}
	})

	t.Run("RunPodSandbox propagates ADD error and does not track failed sandbox", func(t *testing.T) {
		p, _, dels := newPlugin(t)
		p.addFn = func(*skel.CmdArgs, *types.K8sArgs) ([]byte, error) {
			return nil, errors.New("boom")
		}
		sb := testPodSandbox("sb-fail", "default", "isolated-secondary", "uid-fail", "/var/run/netns/cni-fail")
		if err := p.RunPodSandbox(context.Background(), sb); err == nil {
			t.Fatalf("expected RunPodSandbox to return error")
		}
		if err := p.RemovePodSandbox(context.Background(), sb); err != nil {
			t.Fatalf("RemovePodSandbox unexpected error: %v", err)
		}
		if len(*dels) != 0 {
			t.Fatalf("expected 0 DELs for untracked failed sandbox, got %d", len(*dels))
		}
	})

	t.Run("Synchronize recovers tracked isolated sandboxes for RemovePodSandbox fallback", func(t *testing.T) {
		p, _, dels := newPlugin(t)
		ctx := context.Background()
		sbIso := testPodSandbox("sb-sync-iso", "default", "isolated-secondary", "uid-s1", "/var/run/netns/cni-s1")
		sbReg := testPodSandbox("sb-sync-reg", "default", "regular", "uid-s2", "/var/run/netns/cni-s2")

		if _, err := p.Synchronize(ctx, []*nriapi.PodSandbox{sbIso, sbReg}, nil); err != nil {
			t.Fatalf("Synchronize failed: %v", err)
		}
		// Simulate sandbox removed without StopPodSandbox succeeding (netns already gone).
		sbIsoGone := testPodSandbox("sb-sync-iso", "default", "isolated-secondary", "uid-s1", "")
		if err := p.RemovePodSandbox(ctx, sbIsoGone); err != nil {
			t.Fatalf("RemovePodSandbox failed: %v", err)
		}
		if err := p.RemovePodSandbox(ctx, sbReg); err != nil {
			t.Fatalf("RemovePodSandbox(regular) failed: %v", err)
		}
		if len(*dels) != 1 || (*dels)[0].ContainerID != "sb-sync-iso" {
			t.Fatalf("expected 1 fallback DEL for sb-sync-iso, got %+v", *dels)
		}
	})
}
