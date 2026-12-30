// Copyright (c) 2018 Intel Corporation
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

package k8sclient

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"github.com/containernetworking/cni/libcni"
	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	netclient "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned"
	netlister "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/listers/k8s.cni.cncf.io/v1"
	netutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/draclient"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/kubeletclient"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
)

const (
	resourceNameAnnot      = "k8s.v1.cni.cncf.io/resourceName"
	defaultNetAnnot        = "v1.multus-cni.io/default-network"
	networkAttachmentAnnot = "k8s.v1.cni.cncf.io/networks"
)

// ErrDefaultNetworkOverride identifies an unusable override even when
// TryLoadPodDelegates also reports a secondary network error.
var ErrDefaultNetworkOverride = errors.New("failed to load the default network override")

// ErrDeviceLookup distinguishes unavailable device allocations from a missing NAD.
var ErrDeviceLookup = errors.New("getKubernetesDelegate: device discovery failed")

// NoK8sNetworkError indicates error, no network in kubernetes
type NoK8sNetworkError struct {
	message string
}

// ClientInfo contains information given from k8s client
type ClientInfo struct {
	Client           kubernetes.Interface
	NetClient        netclient.Interface
	EventBroadcaster record.EventBroadcaster
	EventRecorder    record.EventRecorder

	// multus-thick uses these informer
	PodInformer    cache.SharedIndexInformer
	NetDefInformer cache.SharedIndexInformer

	// GetResourceClient returns the client for pod device-plugin allocations.
	// If nil, resource discovery uses the local kubelet.
	GetResourceClient func() (types.ResourceClient, error)
}

func (c *ClientInfo) resourceClient() (types.ResourceClient, error) {
	if c.GetResourceClient != nil {
		return c.GetResourceClient()
	}
	return kubeletclient.GetResourceClient("")
}

// GetPodResourceMap returns the pod's complete allocation without consuming a device.
func (c *ClientInfo) GetPodResourceMap(pod *v1.Pod) (map[string]*types.ResourceInfo, error) {
	ck, err := c.resourceClient()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to get a ResourceClient instance: %w", ErrDeviceLookup, err)
	}
	resources, err := ck.GetPodResourceMap(pod)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to get resourceMap from ResourceClient: %w", ErrDeviceLookup, err)
	}
	dc := draclient.NewClient(c.Client.ResourceV1())
	if err := dc.GetPodResourceMap(context.TODO(), pod, resources); err != nil {
		return nil, fmt.Errorf("%w: failed to get resourceMap from DRA client: %w", ErrDeviceLookup, err)
	}
	return resources, nil
}

// AddPod adds pod into kubernetes
func (c *ClientInfo) AddPod(pod *v1.Pod) (*v1.Pod, error) {
	return c.Client.CoreV1().Pods(pod.ObjectMeta.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
}

// GetPod gets pod from kubernetes
func (c *ClientInfo) GetPod(namespace, name string) (*v1.Pod, error) {
	if c.PodInformer != nil {
		logging.Debugf("GetPod for [%s/%s] will use informer cache", namespace, name)
		return listers.NewPodLister(c.PodInformer.GetIndexer()).Pods(namespace).Get(name)
	}
	return c.Client.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
}

// GetPodContext gets pod from kubernetes with context
func (c *ClientInfo) GetPodContext(ctx context.Context, namespace, name string) (*v1.Pod, error) {
	if c.PodInformer != nil {
		logging.Debugf("GetPod for [%s/%s] will use informer cache", namespace, name)
		return listers.NewPodLister(c.PodInformer.GetIndexer()).Pods(namespace).Get(name)
	}
	return c.Client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

// GetPodAPILiveQuery reads the Pod directly from the API server without using informer caches.
func (c *ClientInfo) GetPodAPILiveQuery(ctx context.Context, namespace, name string) (*v1.Pod, error) {
	return c.Client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

// DeletePod deletes a pod from kubernetes
func (c *ClientInfo) DeletePod(namespace, name string) error {
	return c.Client.CoreV1().Pods(namespace).Delete(context.TODO(), name, metav1.DeleteOptions{})
}

// AddNetAttachDef adds net-attach-def into kubernetes
func (c *ClientInfo) AddNetAttachDef(netattach *nettypes.NetworkAttachmentDefinition) (*nettypes.NetworkAttachmentDefinition, error) {
	return c.NetClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(netattach.ObjectMeta.Namespace).Create(context.TODO(), netattach, metav1.CreateOptions{})
}

// GetNetAttachDef get net-attach-def from kubernetes
func (c *ClientInfo) GetNetAttachDef(namespace, name string) (*nettypes.NetworkAttachmentDefinition, error) {
	if c.NetDefInformer != nil {
		logging.Debugf("GetNetAttachDef for [%s/%s] will use informer cache", namespace, name)
		return netlister.NewNetworkAttachmentDefinitionLister(c.NetDefInformer.GetIndexer()).NetworkAttachmentDefinitions(namespace).Get(name)
	}
	return c.NetClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(namespace).Get(context.TODO(), name, metav1.GetOptions{})
}

// Eventf puts event into kubernetes events
func (c *ClientInfo) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
	if c != nil && c.EventRecorder != nil {
		c.EventRecorder.Eventf(object, eventtype, reason, messageFmt, args...)
	}
}

func (e *NoK8sNetworkError) Error() string { return e.message }

// SetNetworkStatus sets network status into Pod annotation
func SetNetworkStatus(client *ClientInfo, k8sArgs *types.K8sArgs, netStatus []nettypes.NetworkStatus, conf *types.NetConf) error {
	podName := string(k8sArgs.K8S_POD_NAME)
	podNamespace := string(k8sArgs.K8S_POD_NAMESPACE)
	podUID := string(k8sArgs.K8S_POD_UID)

	return SetPodNetworkStatusAnnotation(client, podName, podNamespace, podUID, netStatus, conf)
}

// SetPodNetworkStatusAnnotation sets network status into Pod annotation
func SetPodNetworkStatusAnnotation(client *ClientInfo, podName string, podNamespace string, podUID string, netStatus []nettypes.NetworkStatus, conf *types.NetConf) error {
	var err error
	logging.Debugf("SetPodNetworkStatusAnnotation: %v, %v, %v", client, netStatus, conf)

	client, err = GetK8sClient(conf.Kubeconfig, client)
	if err != nil {
		return logging.Errorf("SetNetworkStatus: %v", err)
	}
	if client == nil {
		if len(conf.Delegates) == 0 {
			// No available kube client and no delegates, we can't do anything
			return logging.Errorf("SetNetworkStatus: must have either Kubernetes config or delegates")
		}
		logging.Debugf("SetPodNetworkStatusAnnotation: kube client info is not defined, skip network status setup")
		return nil
	}

	pod, err := client.GetPod(podNamespace, podName)
	if err != nil {
		return logging.Errorf("SetPodNetworkStatusAnnotation: failed to query the pod %v in out of cluster comm: %v", podName, err)
	}

	if podUID != "" && string(pod.UID) != podUID && !IsStaticPod(pod) {
		return logging.Errorf("SetNetworkStatus: expected pod %s/%s UID %q but got %q from Kube API", podNamespace, podName, podUID, pod.UID)
	}

	if netStatus != nil {
		err = netutils.SetNetworkStatus(client.Client, pod, netStatus)
		if err != nil {
			return logging.Errorf("SetPodNetworkStatusAnnotation: failed to update the pod %v in out of cluster comm: %v", podName, err)
		}
	}

	return nil
}

func parsePodNetworkObjectName(podnetwork string) (string, string, string, error) {
	var netNsName string
	var netIfName string
	var networkName string

	logging.Debugf("parsePodNetworkObjectName: %s", podnetwork)
	slashItems := strings.Split(podnetwork, "/")
	if len(slashItems) == 2 {
		netNsName = strings.TrimSpace(slashItems[0])
		networkName = slashItems[1]
	} else if len(slashItems) == 1 {
		networkName = slashItems[0]
	} else {
		return "", "", "", logging.Errorf("parsePodNetworkObjectName: Invalid network object (failed at '/')")
	}

	atItems := strings.Split(networkName, "@")
	networkName = strings.TrimSpace(atItems[0])
	if len(atItems) == 2 {
		netIfName = strings.TrimSpace(atItems[1])
	} else if len(atItems) != 1 {
		return "", "", "", logging.Errorf("parsePodNetworkObjectName: Invalid network object (failed at '@')")
	}

	// Check and see if each item matches the specification for valid attachment name.
	// "Valid attachment names must be comprised of units of the DNS-1123 label format"
	// [a-z0-9]([-a-z0-9]*[a-z0-9])?
	// It must start and end alphanumerically.
	allItems := []string{netNsName, networkName}
	expr := regexp.MustCompile("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
	for i := range allItems {
		matched := expr.MatchString(allItems[i])
		if !matched && len([]rune(allItems[i])) > 0 {
			return "", "", "", logging.Errorf("parsePodNetworkObjectName: Failed to parse: one or more items did not match comma-delimited format (must consist of lower case alphanumeric characters). Must start and end with an alphanumeric character), mismatch @ '%v'", allItems[i])
		}
	}

	if len(netIfName) > 0 {
		if len(netIfName) > (syscall.IFNAMSIZ-1) || strings.ContainsAny(netIfName, " \t\n\v\f\r/") {
			return "", "", "", logging.Errorf("parsePodNetworkObjectName: Failed to parse interface name: must be less than 15 chars and not contain '/' or spaces. interface name '%s'", netIfName)
		}
	}

	logging.Debugf("parsePodNetworkObjectName: parsed: %s, %s, %s", netNsName, networkName, netIfName)
	return netNsName, networkName, netIfName, nil
}

func parsePodNetworkAnnotation(podNetworks, defaultNamespace string) ([]*types.NetworkSelectionElement, error) {
	var networks []*types.NetworkSelectionElement

	logging.Debugf("parsePodNetworkAnnotation: %s, %s", podNetworks, defaultNamespace)
	if podNetworks == "" {
		return nil, logging.Errorf("parsePodNetworkAnnotation: pod annotation does not have \"network\" as key")
	}

	if strings.ContainsAny(podNetworks, "[{\"") {
		if err := json.Unmarshal([]byte(podNetworks), &networks); err != nil {
			return nil, logging.Errorf("parsePodNetworkAnnotation: failed to parse pod Network Attachment Selection Annotation JSON format: %v", err)
		}
	} else {
		// Comma-delimited list of network attachment object names
		for _, item := range strings.Split(podNetworks, ",") {
			// Remove leading and trailing whitespace.
			item = strings.TrimSpace(item)

			// Parse network name (i.e. <namespace>/<network name>@<ifname>)
			netNsName, networkName, netIfName, err := parsePodNetworkObjectName(item)
			if err != nil {
				return nil, logging.Errorf("parsePodNetworkAnnotation: %v", err)
			}

			networks = append(networks, &types.NetworkSelectionElement{
				Name:             networkName,
				Namespace:        netNsName,
				InterfaceRequest: netIfName,
			})
		}
	}

	for _, n := range networks {
		if n == nil {
			return nil, logging.Errorf("parsePodNetworkAnnotation: null network selection")
		}
		if n.Namespace == "" {
			n.Namespace = defaultNamespace
		}
		if n.MacRequest != "" {
			// validate MAC address
			if _, err := net.ParseMAC(n.MacRequest); err != nil {
				return nil, logging.Errorf("parsePodNetworkAnnotation: failed to mac: %v", err)
			}
		}
		if n.InfinibandGUIDRequest != "" {
			// validate GUID address
			if _, err := net.ParseMAC(n.InfinibandGUIDRequest); err != nil {
				return nil, logging.Errorf("parsePodNetworkAnnotation: failed to validate infiniband GUID: %v", err)
			}
		}
		if n.IPRequest != nil {
			for _, ip := range n.IPRequest {
				// validate IP address
				if strings.Contains(ip, "/") {
					if _, _, err := net.ParseCIDR(ip); err != nil {
						return nil, logging.Errorf("failed to parse CIDR %q: %v", ip, err)
					}
				} else if net.ParseIP(ip) == nil {
					return nil, logging.Errorf("failed to parse IP address %q", ip)
				}
			}
		}
		// compatibility pre v3.2, will be removed in v4.0
		if n.DeprecatedInterfaceRequest != "" && n.InterfaceRequest == "" {
			n.InterfaceRequest = n.DeprecatedInterfaceRequest
		}
	}

	return networks, nil
}

func getKubernetesDelegate(client *ClientInfo, net *types.NetworkSelectionElement, confdir string, pod *v1.Pod, resourceMap map[string]*types.ResourceInfo) (*types.DelegateNetConf, map[string]*types.ResourceInfo, error) {

	logging.Debugf("getKubernetesDelegate: %v, %v, %s, %v, %v", client, net, confdir, pod, resourceMap)

	customResource, err := client.GetNetAttachDef(net.Namespace, net.Name)
	if err != nil {
		err = fmt.Errorf("cannot find a network-attachment-definition (%s) in namespace (%s): %w", net.Name, net.Namespace, err)
		// STATUS and GC resolve the cluster network without a pod.
		if pod != nil {
			client.Eventf(pod, v1.EventTypeWarning, "NoNetworkFound", "%s", err)
		}
		return nil, resourceMap, fmt.Errorf("getKubernetesDelegate: %w", err)
	}

	deviceID := ""
	var selectedResource *types.ResourceInfo
	resourceName, ok := customResource.GetAnnotations()[resourceNameAnnot]
	if ok && pod != nil && pod.Name != "" && pod.Namespace != "" {
		logging.Debugf("getKubernetesDelegate: found resourceName annotation : %s", resourceName)

		// Only nil triggers discovery. An empty map lets callers load a NAD without allocating a VF.
		if resourceMap == nil {
			resourceMap, err = client.GetPodResourceMap(pod)
			if err != nil {
				// A file fallback must not pass incomplete discovery to later networks.
				return nil, nil, err
			}

			logging.Debugf("getKubernetesDelegate: resourceMap instance: %+v", resourceMap)
		}

		if entry := resourceMap[resourceName]; entry != nil && len(entry.DeviceIDs) > 0 {
			if entry.Index < len(entry.DeviceIDs) {
				deviceID = entry.DeviceIDs[entry.Index]
				logging.Debugf("getKubernetesDelegate: podName: %s deviceID: %s", pod.Name, deviceID)
				selectedResource = entry
			} else {
				// The pod annotation may still supply an explicit device ID.
				logging.Warningf("getKubernetesDelegate: all allocated devices for resource %q are in use for pod %s/%s (NAD %s/%s)",
					resourceName, pod.Namespace, pod.Name, net.Namespace, net.Name)
			}
		}
	}

	configBytes, err := netutils.GetCNIConfig(customResource, confdir)
	if err != nil {
		return nil, resourceMap, err
	}

	delegate, err := types.LoadDelegateNetConf(configBytes, net, deviceID, resourceName)
	if err != nil {
		return nil, resourceMap, err
	}

	delegate.ResourceName = resourceName
	// Advance only after the NAD loads. A file fallback leaves this VF available.
	if selectedResource != nil {
		delegate.DeviceAllocated = true
		selectedResource.Index++
	}
	return delegate, resourceMap, nil
}

// GetK8sArgs gets k8s related args from CNI args
func GetK8sArgs(args *skel.CmdArgs) (*types.K8sArgs, error) {
	k8sArgs := &types.K8sArgs{}

	logging.Debugf("GetK8sArgs: %v", args)
	err := cnitypes.LoadArgs(args.Args, k8sArgs)
	if err != nil {
		return nil, err
	}

	return k8sArgs, nil
}

// TryLoadPodDelegates attempts to load Kubernetes-defined delegates and add them to the Multus config.
// Returns the number of Kubernetes-defined delegates added or an error.
func TryLoadPodDelegates(pod *v1.Pod, conf *types.NetConf, clientInfo *ClientInfo, resourceMap map[string]*types.ResourceInfo) (int, *ClientInfo, error) {
	var err error

	logging.Debugf("TryLoadPodDelegates: %v, %v, %v", pod, conf, clientInfo)
	clientInfo, err = GetK8sClient(conf.Kubeconfig, clientInfo)
	if err != nil {
		return 0, nil, err
	}

	if clientInfo == nil {
		if len(conf.Delegates) == 0 {
			// No available kube client and no delegates, we can't do anything
			return 0, nil, logging.Errorf("TryLoadPodDelegates: must have either Kubernetes config or delegates")
		}
		return 0, nil, nil
	}

	// Only inline delegates bypass GetDefaultNetworks. Loading an override
	// twice would consume a second device from the same pool.
	var overrideErr error
	if conf.ClusterNetwork == "" && len(conf.Delegates) > 0 {
		conf.Delegates[0], resourceMap, overrideErr = tryLoadK8sPodDefaultNetwork(clientInfo, pod, conf, conf.Delegates[0], resourceMap)
	}

	// DEL can still clean up secondary interfaces if the override NAD is gone.
	count, clientInfo, err := loadSecondaryDelegates(pod, conf, clientInfo, resourceMap)
	return count, clientInfo, errors.Join(overrideErr, err, checkDeviceFallbacks(conf))
}

// checkDeviceFallbacks prevents a fallback selector from reusing an allocated VF.
func checkDeviceFallbacks(conf *types.NetConf) error {
	if conf == nil {
		return errors.New("missing network configuration")
	}
	hasAllocation := false
	for i, d := range conf.Delegates {
		if d == nil {
			return fmt.Errorf("missing delegate at index %d", i)
		}
		hasAllocation = hasAllocation || d.DeviceAllocated
	}
	if !hasAllocation {
		return nil
	}

	// A fallback can precede the allocation it conflicts with.
	type request struct {
		id       string
		delegate *types.DelegateNetConf
	}
	var requests []request
	allocated := make(map[string]*types.DelegateNetConf)
	for _, d := range conf.Delegates {
		selectors, err := deviceSelectors(d)
		if err != nil {
			return fmt.Errorf("checking device selectors for %s: %w", d.Name, err)
		}
		if len(selectors.hostDevices) == 0 {
			// Preserve the pool ID for plugins whose selector we don't know.
			if d.DeviceAllocated && selectors.linkPlugin == "" {
				allocated[d.DeviceID] = d
			}
			continue
		}
		// An embedded runtimeConfig may override even the owner's allocated
		// pciBusID. Resolve both sides with the same capability merge as ADD.
		rt, _ := types.CreateCNIRuntimeConf(&skel.CmdArgs{}, &types.K8sArgs{}, "", conf.RuntimeConfig, d)
		for _, host := range selectors.hostDevices {
			id := host.deviceID(rt.CapabilityArgs)
			if id == "" {
				continue
			}
			if d.DeviceAllocated && allocated[id] == nil {
				allocated[id] = d
			}
			requests = append(requests, request{id, d})
		}
	}
	for _, r := range requests {
		if owner := allocated[r.id]; owner != nil && owner != r.delegate {
			return fmt.Errorf("%s requested device %q already allocated to %s", r.delegate.Name, r.id, owner.Name)
		}
	}
	return nil
}

type hostDevice struct {
	Capabilities  map[string]bool `json:"capabilities"`
	Device        string          `json:"device"`
	HWAddr        string          `json:"hwaddr"`
	KernelPath    string          `json:"kernelpath"`
	PCIBusID      string          `json:"pciBusID"`
	RuntimeConfig struct {
		DeviceID string `json:"deviceID"`
	} `json:"runtimeConfig"`
}

func (host hostDevice) deviceID(args map[string]interface{}) string {
	var id string
	if host.Capabilities["deviceID"] {
		id, _ = args["deviceID"].(string)
	}
	// libcni replaces the entire runtimeConfig when it injects any capability.
	for name := range args {
		if host.Capabilities[name] {
			return cmp.Or(id, host.PCIBusID)
		}
	}
	return cmp.Or(host.RuntimeConfig.DeviceID, host.PCIBusID)
}

type delegateSelectors struct {
	hostDevices []hostDevice
	linkPlugin  string
}

func deviceSelectors(d *types.DelegateNetConf) (delegateSelectors, error) {
	var selectors delegateSelectors
	if d == nil {
		return selectors, errors.New("missing delegate")
	}
	plugins := []*cnitypes.PluginConf{&d.Conf}
	raw := []json.RawMessage{d.Bytes}
	if d.ConfListPlugin {
		var list struct {
			Plugins []json.RawMessage `json:"plugins"`
		}
		if err := json.Unmarshal(d.Bytes, &list); err != nil {
			return selectors, err
		}
		plugins, raw = d.ConfList.Plugins, list.Plugins
	}
	for i, plugin := range plugins {
		if plugin == nil || i >= len(raw) {
			return selectors, fmt.Errorf("missing plugin %d in %s", i, d.Name)
		}
		// A deviceID capability alone doesn't mean the plugin selects that
		// device. Only interpret selector fields for plugins we know.
		switch plugin.Type {
		case "bridge", "macvlan", "ipvlan", "vlan":
			// These plugins delete by interface name and can still release IPAM
			// after the link disappears. Preserve any host-device in the chain.
			selectors.linkPlugin = cmp.Or(selectors.linkPlugin, plugin.Type)
		case "host-device":
			var host hostDevice
			if err := json.Unmarshal(raw[i], &host); err != nil {
				return selectors, err
			}
			// host-device selects a kernel link by name, MAC or path before PCI.
			if host.Device != "" || host.HWAddr != "" || host.KernelPath != "" {
				selectors.linkPlugin = plugin.Type
			} else {
				selectors.hostDevices = append(selectors.hostDevices, host)
			}
		}
	}
	return selectors, nil
}

// IndependentLinkPlugin returns the link plugin that can run without a pool allocation.
func IndependentLinkPlugin(d *types.DelegateNetConf) string {
	selectors, err := deviceSelectors(d)
	// Another plugin in the chain may still need the original VF.
	if err != nil || len(selectors.hostDevices) > 0 {
		return ""
	}
	return selectors.linkPlugin
}

func loadSecondaryDelegates(pod *v1.Pod, conf *types.NetConf, clientInfo *ClientInfo, resourceMap map[string]*types.ResourceInfo) (int, *ClientInfo, error) {
	networks, err := GetPodNetwork(pod)
	if networks != nil {
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, conf, resourceMap)

		if err != nil {
			if _, ok := err.(*NoK8sNetworkError); ok {
				return 0, clientInfo, nil
			}
			return 0, nil, fmt.Errorf("TryLoadPodDelegates: error in getting k8s network for pod: %w", err)
		}

		if err = conf.AddDelegates(delegates); err != nil {
			return 0, nil, err
		}

		// Check gatewayRequest is configured in delegates
		// and mark its config if gateway filter is required
		isGatewayConfigured := false
		for _, delegate := range conf.Delegates {
			if delegate.GatewayRequest != nil {
				isGatewayConfigured = true
				break
			}
		}

		if isGatewayConfigured {
			err = types.CheckGatewayConfig(conf.Delegates)
			if err != nil {
				return 0, nil, err
			}
		}

		return len(delegates), clientInfo, err
	}

	if _, ok := err.(*NoK8sNetworkError); ok {
		return 0, clientInfo, nil
	}
	return 0, clientInfo, err
}

// GetPodNetwork gets net-attach-def annotation from pod
func GetPodNetwork(pod *v1.Pod) ([]*types.NetworkSelectionElement, error) {
	logging.Debugf("GetPodNetwork: %v", pod)

	netAnnot := pod.Annotations[networkAttachmentAnnot]
	defaultNamespace := pod.ObjectMeta.Namespace

	if len(netAnnot) == 0 {
		return nil, &NoK8sNetworkError{"no kubernetes network found"}
	}

	networks, err := parsePodNetworkAnnotation(netAnnot, defaultNamespace)
	if err != nil {
		return nil, err
	}
	return networks, nil
}

// GetNetworkDelegates returns delegatenetconf from net-attach-def annotation in pod
func GetNetworkDelegates(k8sclient *ClientInfo, pod *v1.Pod, networks []*types.NetworkSelectionElement, conf *types.NetConf, resourceMap map[string]*types.ResourceInfo) ([]*types.DelegateNetConf, error) {
	logging.Debugf("GetNetworkDelegates: %v, %v, %v, %v, %v", k8sclient, pod, networks, conf, resourceMap)

	// Read all network objects referenced by 'networks'
	var delegates []*types.DelegateNetConf
	defaultNamespace := pod.ObjectMeta.Namespace

	for _, net := range networks {

		// The pods namespace (stored as defaultNamespace, does not equal the annotation's target namespace in net.Namespace)
		// In the case that this is a mismatch when namespaceisolation is enabled, this should be an error.
		if conf.NamespaceIsolation {
			if defaultNamespace != net.Namespace {
				// We allow exceptions based on the specified list of non-isolated namespaces (and/or "default" namespace, by default)
				if !isValidNamespaceReference(net.Namespace, conf.NonIsolatedNamespaces) {
					return nil, logging.Errorf("GetNetworkDelegates: namespace isolation enabled, annotation violates permission, pod is in namespace %v but refers to target namespace %v", defaultNamespace, net.Namespace)
				}
			}
		}

		delegate, updatedResourceMap, err := getKubernetesDelegate(k8sclient, net, conf.ConfDir, pod, resourceMap)
		if updatedResourceMap != nil {
			// A later missing NAD must not make DEL repeat a successful lookup.
			conf.DeviceLookupDeferred = false
		}
		if err != nil {
			return nil, fmt.Errorf("GetNetworkDelegates: failed getting the delegate: %w", err)
		}
		delegates = append(delegates, delegate)
		resourceMap = updatedResourceMap
	}

	return delegates, nil
}

func isValidNamespaceReference(targetns string, allowednamespaces []string) bool {
	for _, eachns := range allowednamespaces {
		if eachns == targetns {
			return true
		}
	}
	return false
}

// getNetDelegate loads delegate network for clusterNetwork/defaultNetworks
func getNetDelegate(client *ClientInfo, pod *v1.Pod, netname, confdir, namespace string, resourceMap map[string]*types.ResourceInfo) (*types.DelegateNetConf, map[string]*types.ResourceInfo, error) {
	logging.Debugf("getNetDelegate: %v, %v, %v, %s", client, netname, confdir, namespace)
	var configBytes []byte
	isNetnamePath := strings.Contains(netname, "/")

	// if netname is not directory or file, it must be net-attach-def name or CNI config name
	if !isNetnamePath {
		// option1) search CRD object for the network
		net := &types.NetworkSelectionElement{
			Name:      netname,
			Namespace: namespace,
		}
		delegate, resourceMap, err := getKubernetesDelegate(client, net, confdir, pod, resourceMap)
		if err == nil {
			return delegate, resourceMap, nil
		}

		// option2) search CNI json config file, which has <netname> as CNI name, from confDir

		configBytes, err = netutils.GetCNIConfigFromFile(netname, confdir)
		if err == nil {
			delegate, err := types.LoadDelegateNetConf(configBytes, nil, "", "")
			if err != nil {
				return nil, resourceMap, err
			}
			return delegate, resourceMap, nil
		}
	} else {
		fInfo, err := os.Stat(netname)
		if err != nil {
			return nil, resourceMap, err
		}

		// option3) search directory
		if fInfo.IsDir() {
			files, err := libcni.ConfFiles(netname, []string{".conf", ".conflist"})
			if err != nil {
				return nil, resourceMap, err
			}
			if len(files) > 0 {
				var configBytes []byte
				configBytes, err = netutils.GetCNIConfigFromFile("", netname)
				if err == nil {
					delegate, err := types.LoadDelegateNetConf(configBytes, nil, "", "")
					if err != nil {
						return nil, resourceMap, err
					}
					return delegate, resourceMap, nil
				}
				return nil, resourceMap, err
			}
		} else {
			// option4) if file path (absolute), then load it directly
			if strings.HasSuffix(netname, ".conflist") {
				confList, err := LoadChainedPluginsFromFile(netname)
				if err != nil {
					return nil, resourceMap, logging.Errorf("error loading CNI conflist file %s: %v", netname, err)
				}

				delegate, err := types.LoadDelegateNetConfFromConfList(confList, nil, "", "")
				if err != nil {
					return nil, resourceMap, err
				}
				return delegate, resourceMap, nil

			}

			// Or it's not a conflist...
			// after libcni v1.2.3 there's no support support this old-school method with non-conflists.
			// this method doesn't check if there's a 0 length plugins field, that is.
			conf, err := libcni.ConfFromFile(netname)
			if err != nil {
				return nil, resourceMap, logging.Errorf("error loading CNI config file %s: %v", netname, err)
			}
			if conf.Network.Type == "" {
				return nil, resourceMap, logging.Errorf("error loading CNI config file %s: no 'type'; perhaps this is supposed to be a .conflist?", netname)
			}

			delegate, err := types.LoadDelegateNetConf(conf.Bytes, nil, "", "")
			if err != nil {
				return nil, resourceMap, err
			}
			return delegate, resourceMap, nil
		}

	}
	return nil, resourceMap, logging.Errorf("getNetDelegate: cannot find network: %v", netname)
}

func loadSubdirectoryChain(bytes []byte, cniconfdir string) (*libcni.NetworkConfigList, error) {
	// Load the network configuration from the byte array
	conf, err := libcni.NetworkConfFromBytes(bytes)
	if err != nil {
		return nil, fmt.Errorf("error loading network config from bytes: %v", err)
	}

	// Check if plugins need to be loaded from files
	if !conf.LoadOnlyInlinedPlugins && cniconfdir != "" {
		// Let's validate that conf.Name
		// From the CNI spec:
		// > Must start with an alphanumeric character, optionally followed by any combination of one or more alphanumeric characters,
		// > underscore, dot (.) or hyphen (-). Must not contain characters disallowed in file paths.
		if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`).MatchString(conf.Name) {
			return nil, fmt.Errorf("invalid network config name: %s", conf.Name)
		}

		plugins, err := libcni.NetworkPluginConfsFromFiles(cniconfdir, conf.Name)
		if err != nil {
			return nil, fmt.Errorf("error loading plugin configs: %v", err)
		}
		conf.Plugins = append(conf.Plugins, plugins...)
	}

	if len(conf.Plugins) == 0 {
		return nil, fmt.Errorf("no plugin configs found")
	}

	return conf, nil
}

// LoadChainedDelegatesFromBytes loads a CNI configuration byte array and returns a DelegateNetConf with the chain added.
func LoadChainedDelegatesFromBytes(bytes []byte, cniconfdir string) *types.DelegateNetConf {
	conf, err := loadSubdirectoryChain(bytes, cniconfdir)
	if err != nil {
		logging.Errorf("LoadChainedDelegatesFromBytes: %v", err)
		return nil
	}

	// Create and return a DelegateNetConf from the configuration list
	delegate, err := types.LoadDelegateNetConfFromConfList(conf, nil, "", "")
	if err != nil {
		logging.Errorf("LoadChainedDelegatesFromBytes: error loading delegate network config: %v", err)
		return nil
	}

	return delegate
}

// LoadChainedPluginsFromFile loads a CNI configuration file and returns the NetworkConfigList
func LoadChainedPluginsFromFile(filename string) (*libcni.NetworkConfigList, error) {
	cleanPath := filepath.Clean(filename)

	// stat the file to make sure it's a normal file.
	info, err := os.Stat(cleanPath)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, errors.New("CNI configuration path is not a regular file")
	}

	bytes, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("error reading %s: %w", filename, err)
	}
	logging.Debugf("LoadChainedPluginsFromFile: %s", filename)

	conf, err := loadSubdirectoryChain(bytes, filepath.Dir(filename))
	if err != nil {
		return nil, err
	}
	logging.Debugf("Loaded SubdirectoryChain: %+v", conf)

	return conf, nil
}

// GetDefaultNetworks loads the active default network before defaultNetworks.
// Pass the returned resource map to TryLoadPodDelegates so pod attachments
// continue from the next unused device in each pool.
func GetDefaultNetworks(pod *v1.Pod, conf *types.NetConf, kubeClient *ClientInfo, resourceMap map[string]*types.ResourceInfo) (map[string]*types.ResourceInfo, error) {
	logging.Debugf("GetDefaultNetworks: %v, %v, %v, %v", pod, conf, kubeClient, resourceMap)
	var delegates []*types.DelegateNetConf

	kubeClient, err := GetK8sClient(conf.Kubeconfig, kubeClient)
	if err != nil {
		return resourceMap, err
	}
	if kubeClient == nil {
		if len(conf.Delegates) == 0 {
			// No available kube client and no delegates, we can't do anything
			return resourceMap, logging.Errorf("GetDefaultNetworks: must have either Kubernetes config or delegates")
		}
		return resourceMap, nil
	}

	clusterResourceMap := resourceMap
	overridden := false
	if pod != nil {
		_, overridden = pod.Annotations[defaultNetAnnot]
	}
	if overridden {
		// Validate the replaced cluster network without taking the override's first VF.
		clusterResourceMap = map[string]*types.ResourceInfo{}
	}
	delegate, clusterResourceMap, err := getNetDelegate(kubeClient, pod, conf.ClusterNetwork, conf.ConfDir, conf.MultusNamespace, clusterResourceMap)
	if err != nil {
		return resourceMap, logging.Errorf("GetDefaultNetworks: failed to get clusterNetwork %s in namespace %s", conf.ClusterNetwork, conf.MultusNamespace)
	}
	overrodeDeviceNetwork := overridden && delegate.ResourceName != ""
	var overrideErr error
	if overridden {
		delegate, resourceMap, overrideErr = tryLoadK8sPodDefaultNetwork(kubeClient, pod, conf, delegate, resourceMap)
	} else {
		resourceMap = clusterResourceMap
	}
	delegate.MasterPlugin = true
	delegates = append(delegates, delegate)

	// Pod in kube-system namespace does not have default network for now.
	if pod != nil && !types.CheckSystemNamespaces(pod.ObjectMeta.Namespace, conf.SystemNamespaces) {
		// A default network may initialize the map needed by later attachments.
		for _, netname := range conf.DefaultNetworks {
			delegate, resourceMap, err = getNetDelegate(kubeClient, pod, netname, conf.ConfDir, conf.MultusNamespace, resourceMap)
			if err != nil {
				return resourceMap, err
			}
			delegates = append(delegates, delegate)
		}
	}

	// The configured networks depend on the same failed discovery. Publishing
	// them without devices would let DEL report success instead of retrying.
	if errors.Is(overrideErr, ErrDeviceLookup) && slices.ContainsFunc(delegates, func(d *types.DelegateNetConf) bool {
		return d.ResourceName != ""
	}) {
		return resourceMap, overrideErr
	}
	conf.DeviceLookupDeferred = overrodeDeviceNetwork && resourceMap == nil
	if err = conf.AddDelegates(delegates); err != nil {
		return resourceMap, err
	}

	return resourceMap, overrideErr
}

// tryLoadK8sPodDefaultNetwork keeps the configured delegate available for
// best-effort DEL if the pod's override cannot be loaded. ADD rejects the error.
func tryLoadK8sPodDefaultNetwork(kubeClient *ClientInfo, pod *v1.Pod, conf *types.NetConf, configured *types.DelegateNetConf, resourceMap map[string]*types.ResourceInfo) (*types.DelegateNetConf, map[string]*types.ResourceInfo, error) {
	logging.Debugf("tryLoadK8sPodDefaultNetwork: %v, %v, %v, %v", kubeClient, pod, conf, resourceMap)

	netAnnot, ok := pod.Annotations[defaultNetAnnot]
	if !ok {
		logging.Debugf("tryLoadK8sPodDefaultNetwork: Pod default network annotation is not defined")
		return configured, resourceMap, nil
	}

	// DEL cannot tell which pool supplied the missing override's VF. Suppress
	// discovery so a sibling cannot be assigned that same device.
	noDevices := map[string]*types.ResourceInfo{}
	networks, err := parsePodNetworkAnnotation(netAnnot, conf.MultusNamespace)
	if err != nil {
		return configured, noDevices, fmt.Errorf("%w: failed to parse CRD object: %w", ErrDefaultNetworkOverride, err)
	}
	if len(networks) == 0 {
		return configured, noDevices, fmt.Errorf("%w: no default network is specified", ErrDefaultNetworkOverride)
	}
	if len(networks) > 1 {
		return configured, noDevices, fmt.Errorf("%w: more than one default network is specified: %s", ErrDefaultNetworkOverride, netAnnot)
	}

	delegate, resourceMap, err := getKubernetesDelegate(kubeClient, networks[0], conf.ConfDir, pod, resourceMap)
	if err != nil {
		// DEL must address the interface requested by the override.
		configured.IfnameRequest = networks[0].InterfaceRequest
		return configured, noDevices, fmt.Errorf("%w: %w", ErrDefaultNetworkOverride, err)
	}
	delegate.MasterPlugin = true

	return delegate, resourceMap, nil
}

// ConfigSourceAnnotationKey specifies kubernetes annotation, defined in k8s.io/kubernetes/pkg/kubelet/types
const ConfigSourceAnnotationKey = "kubernetes.io/config.source"

// IsStaticPod returns true if the pod is static pod.
func IsStaticPod(pod *v1.Pod) bool {
	if pod.Annotations != nil {
		if source, ok := pod.Annotations[ConfigSourceAnnotationKey]; ok {
			return source != "api"
		}
	}
	return false
}
