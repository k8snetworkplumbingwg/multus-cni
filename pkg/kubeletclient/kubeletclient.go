// Copyright (c) 2019 Intel Corporation
// Copyright (c) 2021 Multus Authors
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

package kubeletclient

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/net/context"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/checkpoint"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	v1 "k8s.io/api/core/v1"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

const (
	defaultKubeletSocket       = "kubelet" // which is defined in k8s.io/kubernetes/pkg/kubelet/apis/podresources
	kubeletConnectionTimeout   = 10 * time.Second
	defaultPodResourcesMaxSize = 1024 * 1024 * 16 // 16 Mb
	defaultPodResourcesPath    = "/var/lib/kubelet/pod-resources"
	unixProtocol               = "unix"
	resourceCacheTTL           = 5 * time.Second
)

// resourceCache holds the last client.List() result so repeated
// GetResourceClient calls within resourceCacheTTL skip the kubelet round trip.
// socket keys the entry so a cache built for one kubelet socket is never
// served to a caller asking about a different socket.
var resourceCache struct {
	sync.Mutex
	socket    string
	resources []*podresourcesapi.PodResources
	expiry    time.Time
}

// fetchMu serializes kubelet List calls so concurrent cache misses share one
// fetch instead of each dialing kubelet independently.
var fetchMu sync.Mutex

// LocalEndpoint returns the full path to a unix socket at the given endpoint
// which is in k8s.io/kubernetes/pkg/kubelet/util
func localEndpoint(path string) *url.URL {
	return &url.URL{
		Scheme: unixProtocol,
		Path:   path + ".sock",
	}
}

// GetResourceClient returns an instance of ResourceClient interface initialized with Pod resource information.
// pod, when non-nil, is used to detect a cached snapshot taken before the
// pod's devices were allocated, so callers don't miss a pod's resources
// within the cache TTL; pass nil to skip that check.
func GetResourceClient(kubeletSocket string, pod *v1.Pod) (types.ResourceClient, error) {
	kubeletSocketURL := localEndpoint(filepath.Join(defaultPodResourcesPath, defaultKubeletSocket))

	if kubeletSocket != "" {
		kubeletSocketURL = &url.URL{
			Scheme: unixProtocol,
			Path:   kubeletSocket,
		}
	}
	// If Kubelet resource API endpoint exist use that by default
	// Or else fallback with checkpoint file
	if hasKubeletAPIEndpoint(kubeletSocketURL) {
		logging.Debugf("GetResourceClient: using Kubelet resource API endpoint")
		return getKubeletClient(kubeletSocketURL, pod)
	}

	logging.Debugf("GetResourceClient: using Kubelet device plugin checkpoint")
	return checkpoint.GetCheckpoint()
}

func dial(ctx context.Context, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, unixProtocol, addr)
}

func getKubeletResourceClient(kubeletSocketURL *url.URL, timeout time.Duration) (podresourcesapi.PodResourcesListerClient, *grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	conn, err := grpc.DialContext(ctx, kubeletSocketURL.Path, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dial),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(defaultPodResourcesMaxSize)))
	if err != nil {
		return nil, nil, fmt.Errorf("error dialing socket %s: %v", kubeletSocketURL.Path, err)
	}
	return podresourcesapi.NewPodResourcesListerClient(conn), conn, nil
}

func getKubeletClient(kubeletSocketURL *url.URL, pod *v1.Pod) (types.ResourceClient, error) {
	if resources, ok := cachedResources(kubeletSocketURL, pod); ok {
		return &kubeletClient{resources: resources}, nil
	}

	// Serialize the fetch so concurrent cache misses share one kubelet List
	// call instead of each dialing kubelet independently.
	fetchMu.Lock()
	defer fetchMu.Unlock()
	if resources, ok := cachedResources(kubeletSocketURL, pod); ok {
		return &kubeletClient{resources: resources}, nil
	}

	newClient := &kubeletClient{}

	client, conn, err := getKubeletResourceClient(kubeletSocketURL, 10*time.Second)
	if err != nil {
		return nil, logging.Errorf("getKubeletClient: error getting grpc client: %v\n", err)
	}
	defer conn.Close()

	if err := newClient.getPodResources(client); err != nil {
		return nil, logging.Errorf("getKubeletClient: error getting pod resources from client: %v\n", err)
	}

	resourceCache.Lock()
	resourceCache.socket = kubeletSocketURL.Path
	resourceCache.resources = newClient.resources
	resourceCache.expiry = time.Now().Add(resourceCacheTTL)
	resourceCache.Unlock()

	return newClient, nil
}

// cachedResources returns the cached snapshot for kubeletSocketURL if it is
// still valid for that socket and, when pod is non-nil, already contains an
// entry for pod. A pod that has no device allocation always misses here,
// which is intentional: it forces a fresh List until the pod gets one.
func cachedResources(kubeletSocketURL *url.URL, pod *v1.Pod) ([]*podresourcesapi.PodResources, bool) {
	resourceCache.Lock()
	defer resourceCache.Unlock()

	if resourceCache.socket != kubeletSocketURL.Path || !time.Now().Before(resourceCache.expiry) {
		return nil, false
	}
	if pod != nil && pod.Name != "" && pod.Namespace != "" && !hasPodResources(resourceCache.resources, pod) {
		return nil, false
	}
	logging.Debugf("getKubeletClient: using cached pod resources")
	return resourceCache.resources, true
}

func hasPodResources(resources []*podresourcesapi.PodResources, pod *v1.Pod) bool {
	for _, pr := range resources {
		if pr.Name == pod.Name && pr.Namespace == pod.Namespace {
			return true
		}
	}
	return false
}

type kubeletClient struct {
	resources []*podresourcesapi.PodResources
}

func (rc *kubeletClient) getPodResources(client podresourcesapi.PodResourcesListerClient) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := client.List(ctx, &podresourcesapi.ListPodResourcesRequest{})
	if err != nil {
		return logging.Errorf("getPodResources: failed to list pod resources, %v.Get(_) = _, %v", client, err)
	}

	rc.resources = resp.PodResources
	return nil
}

// GetPodResourceMap returns an instance of a map of Pod ResourceInfo given a (Pod name, namespace) tuple
func (rc *kubeletClient) GetPodResourceMap(pod *v1.Pod) (map[string]*types.ResourceInfo, error) {
	resourceMap := make(map[string]*types.ResourceInfo)

	name := pod.Name
	ns := pod.Namespace

	if name == "" || ns == "" {
		return nil, logging.Errorf("GetPodResourceMap: Pod name or namespace cannot be empty")
	}

	for _, pr := range rc.resources {
		if pr.Name == name && pr.Namespace == ns {
			for _, cnt := range pr.Containers {
				rc.getDevicePluginResources(cnt.Devices, resourceMap)
			}
		}
	}
	return resourceMap, nil
}

func (rc *kubeletClient) getDevicePluginResources(devices []*podresourcesapi.ContainerDevices, resourceMap map[string]*types.ResourceInfo) {
	// One container may have several ContainerDevices rows for the same
	// ResourceName. Aggregate those IDs, sort once, then append so this
	// container contributes a single deterministic list without reordering
	// other containers already in resourceMap.
	aggregated := map[string][]string{}
	var resourceOrder []string
	seen := map[string]struct{}{}
	for _, dev := range devices {
		if _, ok := seen[dev.ResourceName]; !ok {
			seen[dev.ResourceName] = struct{}{}
			resourceOrder = append(resourceOrder, dev.ResourceName)
		}
		aggregated[dev.ResourceName] = append(aggregated[dev.ResourceName], dev.DeviceIds...)
	}
	for _, name := range resourceOrder {
		deviceIDs := types.CopyAndSortDeviceIDs(aggregated[name])
		if rInfo, ok := resourceMap[name]; ok {
			rInfo.DeviceIDs = append(rInfo.DeviceIDs, deviceIDs...)
		} else {
			resourceMap[name] = &types.ResourceInfo{DeviceIDs: deviceIDs}
		}
	}
}

func hasKubeletAPIEndpoint(url *url.URL) bool {
	// Check for kubelet resource API socket file
	if _, err := os.Stat(url.Path); err != nil {
		logging.Debugf("hasKubeletAPIEndpoint: error looking up kubelet resource api socket file: %q", err)
		return false
	}
	return true
}
