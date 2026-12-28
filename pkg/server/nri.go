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
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	nriapi "github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	kapi "k8s.io/api/core/v1"

	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
)

const (
	defaultIsolatedCNIVersion = "1.0.0"
	defaultCNIBinDir          = "/opt/cni/bin"
	nriReconnectInterval      = 5 * time.Second
)

// NRIPlugin hooks container runtime pod sandbox lifecycle events via NRI to
// attach and detach secondary networks for network-isolated pods (KEP-6313),
// whose sandboxes skip the default pod network CNI invocation.
type NRIPlugin struct {
	server        *Server
	cfg           NRIConfig
	isolatedConf  []byte
	cniPath       string
	addFn         func(*skel.CmdArgs, *types.K8sArgs) ([]byte, error)
	delFn         func(*skel.CmdArgs, *types.K8sArgs) error
	getPodFn      func(namespace, name string) (*kapi.Pod, error)

	mu                sync.Mutex
	isolatedSandboxes map[string]struct{}
}

// NewNRIPlugin creates an NRIPlugin backed by the given Multus CNI Server.
func NewNRIPlugin(server *Server, cfg *NRIConfig) (*NRIPlugin, error) {
	if server == nil {
		return nil, fmt.Errorf("nil CNI server")
	}
	if cfg == nil {
		return nil, fmt.Errorf("nil NRI config")
	}

	resolvedCfg := *cfg
	if resolvedCfg.SocketPath == "" {
		resolvedCfg.SocketPath = DefaultNRISocketPath
	}
	if resolvedCfg.PluginName == "" {
		resolvedCfg.PluginName = DefaultNRIPluginName
	}
	if resolvedCfg.PluginIdx == "" {
		resolvedCfg.PluginIdx = DefaultNRIPluginIdx
	}

	isolatedConf, cniPath, err := buildIsolatedServerConfig(server.serverConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build isolated multus config: %w", err)
	}

	p := &NRIPlugin{
		server:            server,
		cfg:               resolvedCfg,
		isolatedConf:      isolatedConf,
		cniPath:           cniPath,
		addFn:             server.cmdAdd,
		delFn:             server.cmdDel,
		isolatedSandboxes: make(map[string]struct{}),
	}
	if server.kubeclient != nil {
		p.getPodFn = server.kubeclient.GetPod
	}
	return p, nil
}

// Start registers the NRI plugin with the container runtime and reconnects
// until ctx is canceled.
func (p *NRIPlugin) Start(ctx context.Context) {
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			err := p.runOnce(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				_ = logging.Errorf("multus NRI plugin stopped: %v; reconnecting in %s", err, nriReconnectInterval)
			} else {
				logging.Verbosef("multus NRI plugin disconnected; reconnecting in %s", nriReconnectInterval)
			}

			timer := time.NewTimer(nriReconnectInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func (p *NRIPlugin) runOnce(ctx context.Context) error {
	opts := []stub.Option{
		stub.WithPluginName(p.cfg.PluginName),
		stub.WithPluginIdx(p.cfg.PluginIdx),
		stub.WithSocketPath(p.cfg.SocketPath),
	}
	s, err := stub.New(p, opts...)
	if err != nil {
		return fmt.Errorf("failed to create NRI stub: %w", err)
	}

	logging.Verbosef("starting multus NRI plugin %s-%s on %s", p.cfg.PluginIdx, p.cfg.PluginName, p.cfg.SocketPath)
	return s.Run(ctx)
}

// Configure implements stub.ConfigureInterface.
func (p *NRIPlugin) Configure(_ context.Context, _, runtime, version string) (nriapi.EventMask, error) {
	logging.Verbosef("multus NRI plugin configured for runtime %s %s", runtime, version)
	return nriapi.MustParseEventMask("RunPodSandbox,StopPodSandbox,RemovePodSandbox"), nil
}

// Synchronize implements stub.SynchronizeInterface and repopulates tracked
// network-isolated sandboxes after a multus-daemon restart.
func (p *NRIPlugin) Synchronize(_ context.Context, pods []*nriapi.PodSandbox, _ []*nriapi.Container) ([]*nriapi.ContainerUpdate, error) {
	tracked := make(map[string]struct{})
	for _, pod := range pods {
		if sandboxNetNSPath(pod) == "" {
			continue
		}
		k8sPod, err := p.getPod(pod.GetNamespace(), pod.GetName())
		if err != nil {
			logging.Debugf("NRI Synchronize: skipping pod %s/%s (%s): %v", pod.GetNamespace(), pod.GetName(), pod.GetId(), err)
			continue
		}
		if isNetworkIsolatedPod(k8sPod) && hasSecondaryNetworks(k8sPod) {
			tracked[pod.GetId()] = struct{}{}
		}
	}

	p.mu.Lock()
	p.isolatedSandboxes = tracked
	p.mu.Unlock()
	return nil, nil
}

// RunPodSandbox implements stub.RunPodInterface. Regular pods are handled by
// the CNI path and ignored here. For network-isolated pods with secondary
// networks, Multus attaches only the secondary delegates without invoking the
// cluster default network.
func (p *NRIPlugin) RunPodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	netns := sandboxNetNSPath(pod)
	if netns == "" {
		return nil
	}

	k8sPod, err := p.getPod(pod.GetNamespace(), pod.GetName())
	if err != nil {
		// Do not fail non-isolated pods if the pod lookup fails; let CNI handle regular pods.
		logging.Debugf("NRI RunPodSandbox: unable to fetch pod %s/%s (%s): %v", pod.GetNamespace(), pod.GetName(), pod.GetId(), err)
		return nil
	}
	if !isNetworkIsolatedPod(k8sPod) {
		return nil
	}
	if !hasSecondaryNetworks(k8sPod) {
		return nil
	}

	cmdArgs, k8sArgs := p.buildCmdArgs(pod, netns)
	logging.Verbosef("NRI RunPodSandbox: attaching secondary networks for isolated pod %s/%s (%s)", pod.GetNamespace(), pod.GetName(), pod.GetId())
	if _, err := p.addFn(cmdArgs, k8sArgs); err != nil {
		return fmt.Errorf("multus NRI failed to attach secondary networks for isolated pod %s/%s: %w", pod.GetNamespace(), pod.GetName(), err)
	}

	p.mu.Lock()
	p.isolatedSandboxes[pod.GetId()] = struct{}{}
	p.mu.Unlock()
	return nil
}

// StopPodSandbox implements stub.StopPodInterface and tears down secondary
// networks while the sandbox network namespace is still alive.
func (p *NRIPlugin) StopPodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	if !p.shouldCleanup(pod) {
		return nil
	}

	cmdArgs, k8sArgs := p.buildCmdArgs(pod, sandboxNetNSPath(pod))
	logging.Verbosef("NRI StopPodSandbox: detaching secondary networks for isolated pod %s/%s (%s)", pod.GetNamespace(), pod.GetName(), pod.GetId())
	if err := p.delFn(cmdArgs, k8sArgs); err != nil {
		_ = logging.Errorf("multus NRI StopPodSandbox DEL failed for %s/%s (%s): %v", pod.GetNamespace(), pod.GetName(), pod.GetId(), err)
		return err
	}

	p.untrack(pod.GetId())
	return nil
}

// RemovePodSandbox implements stub.RemovePodInterface as a fallback cleanup
// when StopPodSandbox was skipped or failed before detaching secondary networks.
func (p *NRIPlugin) RemovePodSandbox(_ context.Context, pod *nriapi.PodSandbox) error {
	if !p.isTracked(pod.GetId()) {
		return nil
	}

	cmdArgs, k8sArgs := p.buildCmdArgs(pod, sandboxNetNSPath(pod))
	logging.Verbosef("NRI RemovePodSandbox: fallback detach for isolated pod %s/%s (%s)", pod.GetNamespace(), pod.GetName(), pod.GetId())
	err := p.delFn(cmdArgs, k8sArgs)
	p.untrack(pod.GetId())
	if err != nil {
		_ = logging.Errorf("multus NRI RemovePodSandbox DEL failed for %s/%s (%s): %v", pod.GetNamespace(), pod.GetName(), pod.GetId(), err)
	}
	return nil
}

func (p *NRIPlugin) getPod(namespace, name string) (*kapi.Pod, error) {
	if p.getPodFn == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	return p.getPodFn(namespace, name)
}

func (p *NRIPlugin) isTracked(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.isolatedSandboxes[id]
	return ok
}

func (p *NRIPlugin) untrack(id string) {
	p.mu.Lock()
	delete(p.isolatedSandboxes, id)
	p.mu.Unlock()
}

func (p *NRIPlugin) shouldCleanup(pod *nriapi.PodSandbox) bool {
	if p.isTracked(pod.GetId()) {
		return true
	}
	if sandboxNetNSPath(pod) == "" {
		return false
	}
	k8sPod, err := p.getPod(pod.GetNamespace(), pod.GetName())
	if err != nil {
		return false
	}
	return isNetworkIsolatedPod(k8sPod) && hasSecondaryNetworks(k8sPod)
}

func (p *NRIPlugin) buildCmdArgs(pod *nriapi.PodSandbox, netns string) (*skel.CmdArgs, *types.K8sArgs) {
	cniArgs := fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_INFRA_CONTAINER_ID=%s;K8S_POD_UID=%s",
		pod.GetName(), pod.GetNamespace(), pod.GetId(), pod.GetUid())
	cmdArgs := &skel.CmdArgs{
		ContainerID: pod.GetId(),
		Netns:       netns,
		IfName:      "",
		Args:        cniArgs,
		Path:        p.cniPath,
		StdinData:   p.isolatedConf,
	}
	k8sArgs := &types.K8sArgs{
		K8S_POD_NAME:               cnitypes.UnmarshallableString(pod.GetName()),
		K8S_POD_NAMESPACE:          cnitypes.UnmarshallableString(pod.GetNamespace()),
		K8S_POD_INFRA_CONTAINER_ID: cnitypes.UnmarshallableString(pod.GetId()),
		K8S_POD_UID:                cnitypes.UnmarshallableString(pod.GetUid()),
	}
	return cmdArgs, k8sArgs
}

func sandboxNetNSPath(pod *nriapi.PodSandbox) string {
	if pod == nil || pod.GetLinux() == nil {
		return ""
	}
	for _, ns := range pod.GetLinux().GetNamespaces() {
		if ns.GetType() == "network" && ns.GetPath() != "" {
			return ns.GetPath()
		}
	}
	return ""
}

func isNetworkIsolatedPod(pod *kapi.Pod) bool {
	return pod != nil && !pod.Spec.HostNetwork && pod.Spec.PodNetwork != nil && *pod.Spec.PodNetwork == kapi.PodNetworkIsolated
}

func hasSecondaryNetworks(pod *kapi.Pod) bool {
	if pod == nil || pod.Annotations == nil {
		return false
	}
	return strings.TrimSpace(pod.Annotations[nettypes.NetworkAttachmentAnnot]) != ""
}

// buildIsolatedServerConfig strips clusterNetwork and defaultNetworks from the
// multus daemon config so multus.CmdAdd/CmdDel operate exclusively on secondary
// NetworkAttachmentDefinitions for network-isolated pods.
func buildIsolatedServerConfig(serverConfig []byte) ([]byte, string, error) {
	raw := make(map[string]json.RawMessage)
	if len(serverConfig) > 0 {
		if err := json.Unmarshal(serverConfig, &raw); err != nil {
			return nil, "", fmt.Errorf("failed to unmarshal server config: %w", err)
		}
	}

	delete(raw, "clusterNetwork")
	delete(raw, "defaultNetworks")
	delete(raw, "delegates")
	delete(raw, "auxiliaryCNIChainName")
	raw["skipClusterNetwork"] = json.RawMessage("true")

	if _, ok := raw["cniVersion"]; !ok {
		raw["cniVersion"] = json.RawMessage(`"` + defaultIsolatedCNIVersion + `"`)
	}
	if _, ok := raw["name"]; !ok {
		raw["name"] = json.RawMessage(`"multus-cni-network"`)
	}
	if _, ok := raw["type"]; !ok {
		raw["type"] = json.RawMessage(`"multus"`)
	}

	cniPath := defaultCNIBinDir
	if binDirRaw, ok := raw["binDir"]; ok {
		var binDir string
		if err := json.Unmarshal(binDirRaw, &binDir); err == nil && binDir != "" {
			cniPath = binDir
		}
	}

	out, err := json.Marshal(raw)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal isolated server config: %w", err)
	}
	return out, cniPath, nil
}
