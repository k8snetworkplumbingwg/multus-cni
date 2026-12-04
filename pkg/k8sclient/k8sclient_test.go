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

// disable dot-imports only for testing
//revive:disable:dot-imports
import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	types020 "github.com/containernetworking/cni/pkg/types/020"
	testutils "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/testing"

	"github.com/containernetworking/cni/pkg/skel"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"

	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	netfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	netutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"

	v1 "k8s.io/api/core/v1"
	resourcev1api "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestK8sClient(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "k8sclient")
}

// NewFakeClientInfo returns fake client (just for testing)
func NewFakeClientInfo() *ClientInfo {
	return &ClientInfo{
		Client:    fake.NewSimpleClientset(),
		NetClient: netfake.NewSimpleClientset(),
	}
}

// fakeEmptyResourceClient implements types.ResourceClient with no device allocations (stubs kubelet in tests).
type fakeEmptyResourceClient struct{}

func (*fakeEmptyResourceClient) GetPodResourceMap(*v1.Pod) (map[string]*types.ResourceInfo, error) {
	return make(map[string]*types.ResourceInfo), nil
}

// fakeResourceClient implements types.ResourceClient with a pre-seeded device-plugin resource map,
// simulating what the kubelet returns for device-plugin (non-DRA) allocations.
type fakeResourceClient struct {
	resourceMap map[string]*types.ResourceInfo
	err         error
}

func (f *fakeResourceClient) GetPodResourceMap(*v1.Pod) (map[string]*types.ResourceInfo, error) {
	result := make(map[string]*types.ResourceInfo)
	for k, v := range f.resourceMap {
		cp := &types.ResourceInfo{DeviceIDs: append([]string(nil), v.DeviceIDs...)}
		result[k] = cp
	}
	return result, f.err
}

var _ = Describe("k8sclient operations", func() {
	var tmpDir string
	var err error
	var genericConf string
	var args *skel.CmdArgs

	const fakePodName string = "testPod"

	BeforeEach(func() {
		tmpDir, err = os.MkdirTemp("", "multus_tmp")
		Expect(err).NotTo(HaveOccurred())
		genericConf = `{
			"name":"node-cni-network",
			"type":"multus",
			"delegates": [{
			"name": "weave1",
				"cniVersion": "0.2.0",
				"type": "weave-net"
			}],
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`

		args = &skel.CmdArgs{
			// Values come from NewFakePod()
			Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", fakePodName, "test", "testUID"),
		}
	})

	AfterEach(func() {
		err := os.RemoveAll(tmpDir)
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("reads Pods directly from the API independently of the informer", func(podExistsInAPI bool) {
		cachedPod := testutils.NewFakePod(fakePodName, "old-network", "")
		livePod := testutils.NewFakePod(fakePodName, "new-network", "")
		clientInfo := NewFakeClientInfo()
		if podExistsInAPI {
			_, err := clientInfo.AddPod(livePod)
			Expect(err).NotTo(HaveOccurred())
		}
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &v1.Pod{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		Expect(informer.GetStore().Add(cachedPod)).To(Succeed())
		clientInfo.PodInformer = informer

		pod, err := clientInfo.GetPodContext(context.Background(), cachedPod.Namespace, cachedPod.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(pod).To(BeIdenticalTo(cachedPod))

		pod, err = clientInfo.GetPodAPILiveQuery(context.Background(), cachedPod.Namespace, cachedPod.Name)
		if podExistsInAPI {
			Expect(err).NotTo(HaveOccurred())
			Expect(pod).To(Equal(livePod))
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
		Expect(clientInfo.PodInformer).To(BeIdenticalTo(informer))
		pod, err = clientInfo.GetPodContext(context.Background(), cachedPod.Namespace, cachedPod.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Annotations).To(Equal(testutils.NewFakePod(fakePodName, "old-network", "").Annotations))
	},
		Entry("returns fresh annotations even when the informer is stale", true),
		Entry("propagates API errors without falling back to a cached Pod", false),
	)

	It("retrieves delegates from kubernetes using simple format annotation", func() {
		fakePod := testutils.NewFakePod(fakePodName, "net1,net2", "")
		net1 := `{
	"name": "net1",
	"type": "mynet",
	"cniVersion": "0.2.0"
}`
		net2 := `{
	"name": "net2",
	"type": "mynet2",
	"cniVersion": "0.2.0"
}`
		net3 := `{
	"name": "net3",
	"type": "mynet3",
	"cniVersion": "0.2.0"
}`

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net2", net2))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net3", net3))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		Expect(err).NotTo(HaveOccurred())
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(len(delegates)).To(Equal(2))
		Expect(delegates[0].Conf.Name).To(Equal("net1"))
		Expect(delegates[0].Conf.Type).To(Equal("mynet"))
		Expect(delegates[0].MasterPlugin).To(BeFalse())
		Expect(delegates[1].Conf.Name).To(Equal("net2"))
		Expect(delegates[1].Conf.Type).To(Equal("mynet2"))
		Expect(delegates[1].MasterPlugin).To(BeFalse())
	})

	It("fails when the network does not exist", func() {
		fakePod := testutils.NewFakePod(fakePodName, "net1,net2", "")
		net3 := `{
	"name": "net3",
	"type": "mynet3",
	"cniVersion": "0.2.0"
}`

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net3", net3))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		Expect(err).NotTo(HaveOccurred())
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(len(delegates)).To(Equal(0))
		Expect(err).To(MatchError("GetNetworkDelegates: failed getting the delegate: getKubernetesDelegate: cannot find a network-attachment-definition (net1) in namespace (test): network-attachment-definitions.k8s.cni.cncf.io \"net1\" not found"))
	})

	It("retrieves delegates from kubernetes using JSON format annotation", func() {
		fakePod := testutils.NewFakePod(fakePodName, `[
{"name":"net1"},
{
  "name":"net2",
  "ipRequest": "1.2.3.4",
  "macRequest": "aa:bb:cc:dd:ee:ff"
},
{
  "name":"net3",
  "namespace":"other-ns"
}
]`, "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net2", `{
			"name": "net2",
			"type": "mynet2",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("other-ns", "net3", `{
			"name": "net3",
			"type": "mynet3",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(len(delegates)).To(Equal(3))
		Expect(delegates[0].Conf.Name).To(Equal("net1"))
		Expect(delegates[0].Conf.Type).To(Equal("mynet"))
		Expect(delegates[1].Conf.Name).To(Equal("net2"))
		Expect(delegates[1].Conf.Type).To(Equal("mynet2"))
		Expect(delegates[2].Conf.Name).To(Equal("net3"))
		Expect(delegates[2].Conf.Type).To(Equal("mynet3"))
	})

	It("fails when the JSON format annotation is invalid", func() {
		fakePod := testutils.NewFakePod(fakePodName, "[adsfasdfasdfasf]", "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(len(networks)).To(Equal(0))
		Expect(err).To(MatchError("parsePodNetworkAnnotation: failed to parse pod Network Attachment Selection Annotation JSON format: invalid character 'a' looking for beginning of value"))
	})

	It("can set the default-gateway on an additional interface", func() {
		fakePod := testutils.NewFakePod(fakePodName, `[
{"name":"net1"},
{
  "name":"net2",
  "default-route": ["192.168.2.2"]
},
{
  "name":"net3",
  "namespace":"other-ns"
}
]`, "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net2", `{
			"name": "net2",
			"type": "mynet2",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("other-ns", "net3", `{
			"name": "net3",
			"type": "mynet3",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(len(delegates)).To(Equal(3))
		Expect(delegates[0].Conf.Name).To(Equal("net1"))
		Expect(delegates[0].Conf.Type).To(Equal("mynet"))
		Expect(delegates[1].Conf.Name).To(Equal("net2"))
		Expect(delegates[1].Conf.Type).To(Equal("mynet2"))
		Expect(delegates[2].Conf.Name).To(Equal("net3"))
		Expect(delegates[2].Conf.Type).To(Equal("mynet3"))
	})

	It("retrieves delegates from kubernetes using on-disk config files", func() {
		fakePod := testutils.NewFakePod(fakePodName, "net1,net2", "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		net1Name := filepath.Join(tmpDir, "10-net1.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "net1", net1Name, `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())

		net2Name := filepath.Join(tmpDir, "20-net2.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "net2", net2Name, `{
			"name": "net2",
			"type": "mynet2",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(len(delegates)).To(Equal(2))
		Expect(delegates[0].Conf.Name).To(Equal("net1"))
		Expect(delegates[0].Conf.Type).To(Equal("mynet"))
		Expect(delegates[1].Conf.Name).To(Equal("net2"))
		Expect(delegates[1].Conf.Type).To(Equal("mynet2"))
	})

	It("injects network name into minimal thick plugin CNI config", func() {
		fakePod := testutils.NewFakePod(fakePodName, "net1", "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", "{\"type\": \"mynet\"}"))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(len(delegates)).To(Equal(1))
		Expect(delegates[0].Conf.Name).To(Equal("net1"))
		Expect(delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("fails when on-disk config file is not valid", func() {
		fakePod := testutils.NewFakePod(fakePodName, "net1,net2", "")

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		net1Name := filepath.Join(tmpDir, "10-net1.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "net1", net1Name, `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`))
		Expect(err).NotTo(HaveOccurred())
		net2Name := filepath.Join(tmpDir, "20-net2.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "net2", net2Name, "asdfasdfasfdasfd"))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())
		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())
		netConf, err := types.LoadNetConf([]byte(genericConf))
		netConf.ConfDir = tmpDir
		delegates, err := GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)
		Expect(len(delegates)).To(Equal(0))
		Expect(err).To(MatchError(fmt.Sprintf("GetNetworkDelegates: failed getting the delegate: GetCNIConfig: err in GetCNIConfigFromFile: Error loading CNI config file %s: error parsing configuration: invalid character 'a' looking for beginning of value", net2Name)))
	})

	It("retrieves cluster network from CRD", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "myCRD1",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "myCRD1", "{\"type\": \"mynet\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("myCRD1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("retrieves default networks from CRD", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "myCRD1",
			"defaultNetworks": ["myCRD2"],
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "myCRD1", "{\"type\": \"mynet\"}"))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "myCRD2", "{\"type\": \"mynet2\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(2))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("myCRD1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
		Expect(netConf.Delegates[1].Conf.Name).To(Equal("myCRD2"))
		Expect(netConf.Delegates[1].Conf.Type).To(Equal("mynet2"))
	})

	It("ignore default networks from CRD in case of kube-system namespace", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		// overwrite namespace
		fakePod.ObjectMeta.Namespace = "kube-system"
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "myCRD1",
			"defaultNetworks": ["myCRD2"],
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "myCRD1", "{\"type\": \"mynet\"}"))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "myCRD2", "{\"type\": \"mynet2\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("myCRD1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("retrieves cluster network from file", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "myFile1",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		netConf.ConfDir = tmpDir
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		net1Name := filepath.Join(tmpDir, "10-net1.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "net1", net1Name, `{
				"name": "myFile1",
				"type": "mynet",
				"cniVersion": "0.2.0"
			}`))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("myFile1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("retrieves cluster network from directory path", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := fmt.Sprintf(`{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "%s",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`, tmpDir)
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		net1Name := filepath.Join(tmpDir, "10-net1.conf")
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDefFile(fakePod.ObjectMeta.Namespace, "10-net1", net1Name, `{
				"name": "net1",
				"type": "mynet",
				"cniVersion": "0.2.0"
			}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("retrieves cluster network from cni config path", func() {
		net1Name := filepath.Join(tmpDir, "10-net1.conf")
		os.WriteFile(net1Name, []byte(`{
				"name": "net1",
				"type": "mynet",
				"cniVersion": "0.3.1"
			}`), 0600)

		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := fmt.Sprintf(`{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "%s",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`, net1Name)
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet"))
	})

	It("Error in case of CRD not found", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "myCRD1",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).To(HaveOccurred())
	})

	It("overwrite cluster network when Pod annotation is set", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "net2",
			"multusNamespace" : "kube-system",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net1", "{\"type\": \"mynet1\"}"))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net2", "{\"type\": \"mynet2\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(netConf.Delegates)).To(Equal(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net2"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet2"))

		numK8sDelegates, _, err := TryLoadPodDelegates(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(numK8sDelegates).To(Equal(0))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet1"))
	})

	DescribeTable("assigns distinct VFs from a shared resource pool", func(preloaded bool) {
		fakePod := testutils.NewFakePod(fakePodName, "secondary", "kube-system/primary")
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		netConf.Delegates = nil
		netConf.ClusterNetwork = "cluster"
		netConf.MultusNamespace = "kube-system"

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		for _, network := range [][2]string{{"kube-system", "cluster"}, {"kube-system", "primary"}, {"test", "secondary"}} {
			nad := testutils.NewFakeNetAttachDefAnnotation(network[0], network[1],
				fmt.Sprintf(`{"name":%q,"type":"mynet","cniVersion":"0.2.0"}`, network[1]))
			_, err = clientInfo.AddNetAttachDef(nad)
			Expect(err).NotTo(HaveOccurred())
		}

		originalGetResourceClient := getResourceClientFunc
		DeferCleanup(func() { getResourceClientFunc = originalGetResourceClient })
		lookups := 0
		getResourceClientFunc = func(string) (types.ResourceClient, error) {
			lookups++
			return &fakeResourceClient{resourceMap: map[string]*types.ResourceInfo{
				"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1", "0000:01:00.2"}},
			}}, nil
		}

		var resourceMap map[string]*types.ResourceInfo
		if preloaded {
			resourceMap = map[string]*types.ResourceInfo{
				"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1", "0000:01:00.2", "0000:01:00.3"}},
			}
		}

		resourceMap, err = GetDefaultNetworks(fakePod, netConf, clientInfo, resourceMap)
		Expect(err).NotTo(HaveOccurred())
		// The cluster network will be replaced, so it must neither discover nor consume a VF.
		Expect(lookups).To(BeZero())
		Expect(netConf.Delegates).To(HaveLen(1))
		Expect(netConf.Delegates[0].DeviceID).To(BeEmpty())

		count, _, err := TryLoadPodDelegates(fakePod, netConf, clientInfo, resourceMap)
		Expect(err).NotTo(HaveOccurred())
		Expect(count).To(Equal(1))
		Expect(netConf.Delegates).To(HaveLen(2))
		Expect(netConf.Delegates[0].DeviceID).To(Equal("0000:01:00.1"))
		Expect(netConf.Delegates[1].DeviceID).To(Equal("0000:01:00.2"))
		Expect(netConf.Delegates[1].Conf.Name).To(Equal("secondary"))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("primary"))
		Expect(netConf.Delegates[0].MasterPlugin).To(BeTrue())
		if preloaded {
			Expect(lookups).To(BeZero())
			Expect(resourceMap["intel.com/sriov"].Index).To(Equal(2))
		} else {
			Expect(lookups).To(Equal(1))
		}
	},
		Entry("when the resource map is preloaded", true),
		Entry("when the default-network override discovers two VFs from kubelet", false),
	)

	DescribeTable("falls back to a cluster config file when the NAD is missing", func(withPod bool) {
		fakePod := testutils.NewFakePod(fakePodName, "", "kube-system/primary")
		if !withPod {
			fakePod = nil
		}
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		netConf.Delegates = nil
		netConf.ClusterNetwork = "cluster"
		netConf.ConfDir = tmpDir
		Expect(os.WriteFile(filepath.Join(tmpDir, "10-cluster.conf"),
			[]byte(`{"name":"cluster","type":"mynet","cniVersion":"0.2.0"}`), 0600)).To(Succeed())
		clientInfo := NewFakeClientInfo()
		recorder := record.NewFakeRecorder(1)
		// IncludeObject makes the recorder dereference the pod, so the nil-pod
		// case catches an unguarded Eventf call instead of only queuing a string.
		recorder.IncludeObject = true
		clientInfo.EventRecorder = recorder

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(netConf.Delegates).To(HaveLen(1))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("cluster"))
		if withPod {
			Expect(recorder.Events).To(Receive(ContainSubstring("NoNetworkFound")))
		} else {
			Expect(recorder.Events).NotTo(Receive())
		}
	},
		Entry("records a warning for a pod with a default-network override", true),
		Entry("does not record an event without a pod, as in CHECK and GC", false),
	)

	It("leaves the device unset when a resource entry has an empty device list", func() {
		fakePod := testutils.NewFakePod(fakePodName, "secondary", "")
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		clientInfo := NewFakeClientInfo()
		nad := testutils.NewFakeNetAttachDefAnnotation("test", "secondary",
			`{"name":"secondary","type":"mynet","cniVersion":"0.2.0"}`)
		_, err = clientInfo.AddNetAttachDef(nad)
		Expect(err).NotTo(HaveOccurred())
		resourceMap := map[string]*types.ResourceInfo{
			"intel.com/sriov": {DeviceIDs: []string{}},
		}

		count, _, err := TryLoadPodDelegates(fakePod, netConf, clientInfo, resourceMap)
		Expect(err).NotTo(HaveOccurred())
		Expect(count).To(Equal(1))
		Expect(netConf.Delegates[1].DeviceID).To(BeEmpty())
		Expect(resourceMap["intel.com/sriov"].Index).To(BeZero())
	})

	It("discards a partial resource map when kubelet discovery fails", func() {
		originalGetResourceClient := getResourceClientFunc
		DeferCleanup(func() { getResourceClientFunc = originalGetResourceClient })
		getResourceClientFunc = func(string) (types.ResourceClient, error) {
			return &fakeResourceClient{
				resourceMap: map[string]*types.ResourceInfo{
					"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1"}},
				},
				err: fmt.Errorf("kubelet discovery failed"),
			}, nil
		}
		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDefAnnotation("test", "primary",
			`{"name":"primary","type":"mynet","cniVersion":"0.2.0"}`))
		Expect(err).NotTo(HaveOccurred())

		delegate, resourceMap, err := getKubernetesDelegate(clientInfo,
			&types.NetworkSelectionElement{Name: "primary", Namespace: "test"}, tmpDir,
			testutils.NewFakePod(fakePodName, "", ""), nil)
		Expect(err).To(MatchError(ContainSubstring("kubelet discovery failed")))
		Expect(delegate).To(BeNil())
		Expect(resourceMap).To(BeNil())
	})

	DescribeTable("retries discovery after a resource lookup fails and falls back to a file", func(failingNetwork string, expectedDelegates int) {
		claimName, resourceName, deviceID := "sriov-claim", "example.com/sriov", "0000:01:00.1"
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
			{Name: claimName, ResourceClaimName: &claimName},
		}
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		netConf.Delegates = nil
		netConf.ClusterNetwork = "cluster"
		netConf.MultusNamespace = "kube-system"
		netConf.ConfDir = tmpDir
		netConf.DefaultNetworks = []string{"primary"}
		if failingNetwork == "automatic" {
			netConf.DefaultNetworks = []string{"automatic", "primary"}
		}

		originalGetResourceClient := getResourceClientFunc
		DeferCleanup(func() { getResourceClientFunc = originalGetResourceClient })
		getResourceClientFunc = func(string) (types.ResourceClient, error) {
			return &fakeEmptyResourceClient{}, nil
		}
		clientInfo := NewFakeClientInfo()
		for _, name := range []string{"cluster", "automatic", "primary"} {
			nad := testutils.NewFakeNetAttachDef("kube-system", name,
				fmt.Sprintf(`{"name":%q,"type":"mynet","cniVersion":"0.2.0"}`, name))
			if name == failingNetwork || name == "primary" {
				nad.Annotations = map[string]string{resourceNameAnnot: resourceName}
			}
			_, err = clientInfo.AddNetAttachDef(nad)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(os.WriteFile(filepath.Join(tmpDir, "10-fallback.conf"), []byte(
			fmt.Sprintf(`{"name":%q,"type":"bridge","cniVersion":"0.2.0"}`, failingNetwork)), 0600)).To(Succeed())
		claim := &resourcev1api.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: fakePod.Namespace},
			Status: resourcev1api.ResourceClaimStatus{Allocation: &resourcev1api.AllocationResult{
				Devices: resourcev1api.DeviceAllocationResult{Results: []resourcev1api.DeviceRequestAllocationResult{
					{Request: "sriov", Driver: "example.com", Pool: "pool", Device: "vf"},
				}},
			}},
		}
		slice := &resourcev1api.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{Name: "sriov-slice"},
			Spec: resourcev1api.ResourceSliceSpec{
				Driver: "example.com", Pool: resourcev1api.ResourcePool{Name: "pool", ResourceSliceCount: 1},
				Devices: []resourcev1api.Device{{Name: "vf", Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
					"k8s.cni.cncf.io/deviceID":     {StringValue: &deviceID},
					"k8s.cni.cncf.io/resourceName": {StringValue: &resourceName},
				}}},
			},
		}
		_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakePod.Namespace).Create(context.TODO(), claim, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), slice, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		failClaimLookup := true
		clientInfo.Client.(*fake.Clientset).PrependReactor("get", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			if failClaimLookup {
				failClaimLookup = false
				return true, nil, fmt.Errorf("temporary claim lookup failure")
			}
			return false, nil, nil
		})

		resourceMap, err := GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(netConf.Delegates).To(HaveLen(expectedDelegates))
		fallbackIndex := expectedDelegates - 2
		Expect(netConf.Delegates[fallbackIndex].Conf.Type).To(Equal("bridge"))
		Expect(netConf.Delegates[fallbackIndex].DeviceID).To(BeEmpty())
		Expect(netConf.Delegates[fallbackIndex+1].Conf.Name).To(Equal("primary"))
		Expect(netConf.Delegates[fallbackIndex+1].DeviceID).To(Equal(deviceID))
		Expect(resourceMap).To(HaveKey(resourceName))
		Expect(resourceMap[resourceName].Index).To(Equal(1))
	},
		Entry("for the cluster network", "cluster", 2),
		Entry("for a configured default network", "automatic", 3),
	)

	DescribeTable("preserves a device when a default-network NAD falls back to a file", func(nadConfig string) {
		fakePod := testutils.NewFakePod(fakePodName, "", "")
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		netConf.Delegates = nil
		netConf.ClusterNetwork = "cluster"
		netConf.MultusNamespace = "kube-system"
		netConf.DefaultNetworks = []string{"automatic", "primary"}
		netConf.ConfDir = tmpDir

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "cluster",
			`{"name":"cluster","type":"mynet","cniVersion":"0.2.0"}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDefAnnotation("kube-system", "primary",
			`{"name":"primary","type":"mynet","cniVersion":"0.2.0"}`))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDefAnnotation("kube-system", "automatic", nadConfig))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(tmpDir, "10-automatic.conf"),
			[]byte(`{"name":"automatic","type":"bridge","cniVersion":"0.2.0"}`), 0600)).To(Succeed())
		seedResources := map[string]*types.ResourceInfo{
			"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1"}},
		}

		originalGetResourceClient := getResourceClientFunc
		DeferCleanup(func() { getResourceClientFunc = originalGetResourceClient })
		discoveryCalls := 0
		getResourceClientFunc = func(string) (types.ResourceClient, error) {
			discoveryCalls++
			return &fakeResourceClient{resourceMap: seedResources}, nil
		}
		resourceMap, err := GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(discoveryCalls).To(Equal(1))
		Expect(netConf.Delegates).To(HaveLen(3))
		Expect(netConf.Delegates[1].Conf.Type).To(Equal("bridge"))
		Expect(netConf.Delegates[1].DeviceID).To(BeEmpty())
		Expect(netConf.Delegates[2].Conf.Name).To(Equal("primary"))
		Expect(netConf.Delegates[2].DeviceID).To(Equal("0000:01:00.1"))
		Expect(resourceMap["intel.com/sriov"].Index).To(Equal(1))
	},
		Entry("when the NAD config cannot be read", `{`),
		Entry("when the delegate config cannot be loaded", `{"name":"automatic","cniVersion":"0.2.0"}`),
	)

	It("preserves the resource map initialized by a configured default network", func() {
		fakePod := testutils.NewFakePod(fakePodName, "secondary", "")
		netConf, err := types.LoadNetConf([]byte(genericConf))
		Expect(err).NotTo(HaveOccurred())
		netConf.Delegates = nil
		netConf.ClusterNetwork = "cluster"
		netConf.MultusNamespace = "kube-system"
		netConf.DefaultNetworks = []string{"automatic1", "automatic2"}

		originalGetResourceClient := getResourceClientFunc
		DeferCleanup(func() { getResourceClientFunc = originalGetResourceClient })
		getResourceClientFunc = func(string) (types.ResourceClient, error) {
			return &fakeResourceClient{resourceMap: map[string]*types.ResourceInfo{
				"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1", "0000:01:00.2", "0000:01:00.3"}},
			}}, nil
		}

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		// The cluster network uses no resource, so the first configured default
		// network must discover the devices and propagate its new map.
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "cluster",
			`{"name":"cluster","type":"mynet","cniVersion":"0.2.0"}`))
		Expect(err).NotTo(HaveOccurred())
		for _, network := range [][2]string{{"kube-system", "automatic1"}, {"kube-system", "automatic2"}, {"test", "secondary"}} {
			nad := testutils.NewFakeNetAttachDefAnnotation(network[0], network[1],
				fmt.Sprintf(`{"name":%q,"type":"mynet","cniVersion":"0.2.0"}`, network[1]))
			_, err = clientInfo.AddNetAttachDef(nad)
			Expect(err).NotTo(HaveOccurred())
		}

		resourceMap, err := GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(netConf.Delegates).To(HaveLen(3))
		Expect(netConf.Delegates[0].DeviceID).To(BeEmpty())
		Expect(netConf.Delegates[1].DeviceID).To(Equal("0000:01:00.1"))
		Expect(netConf.Delegates[2].DeviceID).To(Equal("0000:01:00.2"))
		Expect(resourceMap).To(HaveKey("intel.com/sriov"))
		Expect(resourceMap["intel.com/sriov"].Index).To(Equal(2))

		count, _, err := TryLoadPodDelegates(fakePod, netConf, clientInfo, resourceMap)
		Expect(err).NotTo(HaveOccurred())
		Expect(count).To(Equal(1))
		Expect(netConf.Delegates).To(HaveLen(4))
		Expect(netConf.Delegates[3].Conf.Name).To(Equal("secondary"))
		Expect(netConf.Delegates[3].DeviceID).To(Equal("0000:01:00.3"))
		Expect(resourceMap["intel.com/sriov"].Index).To(Equal(3))
	})

	It("fails with bad confdir", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"clusterNetwork": "net2",
			"multusNamespace" : "kube-system",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", ""))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net2", ""))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
		Expect(err).To(HaveOccurred())

		netConf.ConfDir = "badfilepath"
		_, _, err = TryLoadPodDelegates(fakePod, netConf, clientInfo, nil)
		Expect(err).To(HaveOccurred())
	})

	It("overwrite multus config when Pod annotation is set", func() {

		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "mynet2",
				"name": "net2"
			}]
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net2"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet2"))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net1", "{\"type\": \"mynet1\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		numK8sDelegates, _, err := TryLoadPodDelegates(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(numK8sDelegates).To(Equal(0))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net1"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet1"))
	})

	It("fails with no kubeclient and invalid kubeconfig", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "mynet2",
				"name": "net2"
			}]
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net2"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet2"))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net1", "{\"type\": \"mynet1\"}"))
		Expect(err).NotTo(HaveOccurred())

		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, _, err = TryLoadPodDelegates(fakePod, netConf, nil, nil)
		Expect(err).To(HaveOccurred())
	})

	It("fails with no kubeclient and no kubeconfig", func() {
		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"kubeconfig":"",
			"delegates": [{
				"type": "mynet2",
				"name": "net2"
			}]
		}`
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net2"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet2"))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net1", "{\"type\": \"mynet1\"}"))
		Expect(err).NotTo(HaveOccurred())
		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, _, err = TryLoadPodDelegates(fakePod, netConf, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// additionally, we expect the test to fail with no delegates, as at least one is always required.
		netConf.Delegates = nil
		_, _, err = TryLoadPodDelegates(fakePod, netConf, nil, nil)
		Expect(err).To(HaveOccurred())
	})

	It("uses cached delegates when an error in loading from pod annotation occurs", func() {
		dir, err := os.MkdirTemp("", "multus-test")
		Expect(err).NotTo(HaveOccurred())
		defer os.RemoveAll(dir) // clean up

		kubeletconf, err := os.Create(fmt.Sprintf("%s/kubelet.conf", dir))
		kubeletconfDef := `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUN5RENDQWJDZ0F3SUJBZ0lCQURBTkJna3Foa2lHOXcwQkFRc0ZBREFWTVJNd0VRWURWUVFERXdwcmRXSmwKY201bGRHVnpNQjRYRFRFNU1EVXpNVEUxTVRRME1Gb1hEVEk1TURVeU9ERTFNVFEwTUZvd0ZURVRNQkVHQTFVRQpBeE1LYTNWaVpYSnVaWFJsY3pDQ0FTSXdEUVlKS29aSWh2Y05BUUVCQlFBRGdnRVBBRENDQVFvQ2dnRUJBS3pLCnZQSHNxQWpMSHdxbDdMaDdQeTJuSndEdzAwTU4rZjFVTWtIS1BrOTVsTVRVRmgrMTVob05pWVJjaGt2d3VTRXMKRXNLYTJBRXpVeCtxR3hqTXptb01RdklMamNLbVdUS3ViNXZvZ29WV3l0N2ZzaW1jUlk4c2hWbmFSQ1pQZnptYgpUTVVRcFNHbUc5WWNGNlJhMnhwbTJ6Qm5aVWM0QjN6M1UxeHE3b1NRREp5ZVRna3VEZDB3SGhLay9tYWREYlgyCk5DU2ROVjRoUEFJcWY0MVZWc0hGV3c4WWpOUGllMVZBdWZQZDBRQlJuVFgraW50dm9weVpuWnJoVFJzVU5CanMKRWc0UGFEVXRMZDZsSUxqUnhEN2RkL1JYUWZaQ1E5azI3b0t1eU5RZUJMaWdhb052M3JPeExPWGxMaU1HUGZpVgpPTktxencwaGFDUlF1cHdoUlFVQ0F3RUFBYU1qTUNFd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRFd0VCCi93UUZNQU1CQWY4d0RRWUpLb1pJaHZjTkFRRUxCUUFEZ2dFQkFGU0MrYmJHaENZTyszOXA2QVJtOFBYbnZFTmIKTjdNd2VWSXVGazh3T3c2RWlHOTllZTJIb25KOCtxaEFLNXlCNVU0d3FEM2FkY0hNTHBGVUoxMVMrSVYra2hCYgo0SGYrcEtVZEJxM3MvYXAxMmppdUNZMUVDanpIVjZ5SDZLRGwrZEdibDR1dVJ6S016SkZteFpncEl4TUVqbEZ0CnByK2MzQmdaWWVVYlpTdDFhR2VObFlvdGxKZEFBbWlZcmkxcFAzOUxzb2xZbWJEOTNVb1NTYnhoR2lkSzBjNHcKbHV5aUxJQWJUVnJxMEo1UllCa05ZOGdMVTBRZVFJaVZTYWhkc3cvakgxL0dZY2J4alN6R1ZwOTAwb1ZMWUpsQQo5SkhVaUlTb3VHVTE1QVRpMklvN0tOa2NkdW1hMCtPbU1IcnM4RGE3UEo3VzBjSFJNYWZXVG1xSE1RST0KLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
    server: https://invalid.local:6443
  name: kubernetes
contexts:
- context:
    cluster: kubernetes
    user: system:node:localhost.localdomain
  name: system:node:localhost.localdomain@kubernetes
current-context: system:node:localhost.localdomain@kubernetes
kind: Config
preferences: {}
users:
- name: system:node:localhost.localdomain
  user:
    client-certificate-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSURBVENDQWVtZ0F3SUJBZ0lJWjd2bEJJYUF6V3d3RFFZSktvWklodmNOQVFFTEJRQXdGVEVUTUJFR0ExVUUKQXhNS2EzVmlaWEp1WlhSbGN6QWVGdzB4T1RBMU16RXhOVEUwTkRCYUZ3MHlNREExTXpBeE5URTBOREZhTUVNeApGVEFUQmdOVkJBb1RESE41YzNSbGJUcHViMlJsY3pFcU1DZ0dBMVVFQXhNaGMzbHpkR1Z0T201dlpHVTZiRzlqCllXeG9iM04wTG14dlkyRnNaRzl0WVdsdU1JSUJJakFOQmdrcWhraUc5dzBCQVFFRkFBT0NBUThBTUlJQkNnS0MKQVFFQTFMcmZlMWlzUGkzQ2J4OHh0Q1htUE5RNi9MV2FVRGtWUTVQZHRrUCt3VWJnSVBSemNtRzNEcnUya0kvagprMTBkM2lIMzlWZWQ5R1Y3M252clZuSHdKc2RBeUM1ZmJUU0FQVFVTSTlvdDFRRmxDUVBnQ2JLbjBRbmxUeUhXCjJjZ04rNkNwVitFOHRaVmoydnA2aEw5ZkdLNm1CQi9iOFRTd0ZmMUZrZ1gvYUxjdXpmQ2hmVFNDOWlRTk15cEEKY2pmWnRJM1orM2x1c0lQek1aQTU2T2VzaHc5Z0ZCR1JMN0c2R1pmSnBvTmhlcUw5Zmp3VFRkNURlbVZXcUxURwpOWTVoYVd4YnMvVW04bjNEL3ZVdUJFT2E2MUNnL3BpY1JFN1JteEphSUViYkJTU1dXZEgzWDlrem5RdHJrUXloCi9vMWZ6UldacXlhQmN4cUdRVjdCUksxbUp3SURBUUFCb3ljd0pUQU9CZ05WSFE4QkFmOEVCQU1DQmFBd0V3WUQKVlIwbEJBd3dDZ1lJS3dZQkJRVUhBd0l3RFFZSktvWklodmNOQVFFTEJRQURnZ0VCQUNEWGRPQ3FxVUx6b1FJRgpaWGpBNWxBMXArZG1KaUg2Q016N2taTWozazkzbGs3ZmZTWXZKQjB3MFY2UUZGcExQNUJON1pFRzNsTmxKdkZzCjFhR2M4Q0tvV3kzNzJvR1ZnRERlTUFZQ0dic0RLYnhTMHVETHcydGxuQkpoTTRFc1lldHBnNUE0dmpUa0g3SWkKVzljb1V4V2xWdjAvN2VPMW1sTzloYVhMQnJjS1l0eTNneEF6R2NJNW9wNnpYZjFLNk5UMWJaN2gya1dvdyt1MgpNZXNYZFFueHdVZ0YzdzNWMVREQSt1UGFFN0R2MmRvMnNTRTc4Mk9rRDhna0UzdytJSnhqOXVwSTMrcDVOVzBaCmtDMVk2b3NIN0pFT1RHQW8yeTZ0b2pFNngwdTJ6R0E3UVVpM1N4czNMcnhLcFFkSFN1aitZZnh0dkgvOWY4ak4KS1BMbFV5ST0KLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
    client-key-data: LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQpNSUlFb2dJQkFBS0NBUUVBMUxyZmUxaXNQaTNDYng4eHRDWG1QTlE2L0xXYVVEa1ZRNVBkdGtQK3dVYmdJUFJ6CmNtRzNEcnUya0kvamsxMGQzaUgzOVZlZDlHVjczbnZyVm5Id0pzZEF5QzVmYlRTQVBUVVNJOW90MVFGbENRUGcKQ2JLbjBRbmxUeUhXMmNnTis2Q3BWK0U4dFpWajJ2cDZoTDlmR0s2bUJCL2I4VFN3RmYxRmtnWC9hTGN1emZDaApmVFNDOWlRTk15cEFjamZadEkzWiszbHVzSVB6TVpBNTZPZXNodzlnRkJHUkw3RzZHWmZKcG9OaGVxTDlmandUClRkNURlbVZXcUxUR05ZNWhhV3hicy9VbThuM0QvdlV1QkVPYTYxQ2cvcGljUkU3Um14SmFJRWJiQlNTV1dkSDMKWDlrem5RdHJrUXloL28xZnpSV1pxeWFCY3hxR1FWN0JSSzFtSndJREFRQUJBb0lCQUJ0bjA4QzFSTU5oNjhtYgpFREV3TE1BcmEwb0JMMWNrYzN2WVFkam9XNXFVd2UwYzhQNk1YaVAweE9sTTBEbTg1a3NtdnlZSldwMFFzZXVRCnRWbldwZVNwQ015QlJPUHh2bytrRmFrdXczYk1qaktpSUN1L3EyVC96RjNzY3h4dGJIZTlVL094WGJ2YStobE0KNlpuT2ViYlpVU1A0NHNIcFVzSVNkZk1BK00ySmg1UFJibGZWaUFEY1hxNFR5RU1JaStzRkhOcFIrdmdWZzRFawp4RmFVaS83V0E2YUxWVzBUTzREdjMwbTJ0TVczWXN1bk1LTU0xOTNyUEZrU0dEdFpheWV2Z0JDeURXaFhOTEo2Clh1cTNxSUg4bFE2bzRBUjMvcDc1ZW9hOCtrVzVmT3o2UWF3WnpPYlBENkRCQlVOYVM1YklXaVV1dmx5L0JlM20KZnlxK3NRRUNnWUVBMW84R3l6ODk2bFhwdU1yVXVsb2orbGp5U0FaNkpLOCsyaFMvQnpyREx6NlpvY3FzKzg3awpVUkwzKy9LL1pja2pIMVVDeXROVVZ6Q3RKaG4zZmdLS2dpQWhsU0pNRzhqc05sbEkydFZSazNZZ1RCcUg2bXZxCit3citsTUxoUDZxbWFObUx3QXljY2lEanpMdXlRdjhVOFhKazJOdVFsQlFwbkt2eWJIRGdxSUVDZ1lFQS9kRnMKazNlYmRNNFAxV2psYXJoRTV5blpuRmdQbDg1L2Vudk4rQ1oxcStlMGxYendaUGswdWdJUWozYyt2UEpLWlh0OApLWk1HQjM0N2VLNlFIL3J1a2xRWXlLOStHeUV1YnRJQUZ2NWFrYXZxV1haR1p5ZC9QdDR1V09adXMrd3BnSG00CkxFY0lzZElsYkpFY2RJTzJyb3FaY0VNY3FEbGtXcTdwQWxqU2VxY0NnWUJYdUQ0RTFxUlByRFJVRXNrS0wxUksKUkJjNkR6dmN4N0VncEI2OXErNms0Q2tibHF0R2YvMmtqK2JISVNYVFRYcUlrczhEY1ljbjVvVEQ4UlhZZE4xLworZmNBNi9iRjNVMkZvdGRBY0xwYldZNDJ6eG9HWTN5OGluQXZEY1hkcTcxQlhML2dFc2ZiZVVycEowdm9URFdaCnlUVWwzQTZ1RzlndmI3VTdWS0xsQVFLQmdBTmNscmVOU2YzT0ROK2l1QWNsMGFQT0poZXdBdVRiMDB4bi8xNWUKQkFqMjFLbDJNaWprTkJLU25HMktBc2ExM3M1aFNFKzBwc3ZLbkRjSStOZXpseDFSQjlNQW9BYno5WTE2TW80YgphRSt0bXpqOEhBcVp0MUc1MTV0TjBnR0lDelNzYUFnT0dNdGlJU1RDOTBHRHpST2F1bFdHVGdiY1c3dm52U1pPCnp0clpBb0dBWmtIRWV5em16Z2cxR3dtTzN3bmljSHRMR1BQRFhiSW53NTdsdkIrY3lyd0FrVEs1MlFScTM0VkMKRDhnQWFwMTU2OWlWUER3YlgrNkpBQk1WQ2tNUmdxMjdHanUzN0pVY2Fib2g1YzJQeTBYNUlhUG8rek1hWHgvQwpqbjUvUW5YandjU1MrRU5hL1lXVWcxWEVjQjJYdEM0UExCdGUycitrUTVLbFNOREcxSTQ9Ci0tLS0tRU5EIFJTQSBQUklWQVRFIEtFWS0tLS0tCg==`

		kubeletconf.Write([]byte(kubeletconfDef))
		fakePod := testutils.NewFakePod(fakePodName, "", "net1")
		conf := fmt.Sprintf(`{
			"name":"node-cni-network",
			"type":"multus",
			"kubeconfig":"%s/kubelet.conf",
			"delegates": [{
				"type": "mynet2",
				"name": "net2"
			}]
		}`, dir)
		netConf, err := types.LoadNetConf([]byte(conf))
		Expect(netConf.Delegates[0].Conf.Name).To(Equal("net2"))
		Expect(netConf.Delegates[0].Conf.Type).To(Equal("mynet2"))
		Expect(err).NotTo(HaveOccurred())

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testutils.NewFakeNetAttachDef("kube-system", "net1", "{\"type\": \"mynet1\"}"))
		Expect(err).NotTo(HaveOccurred())
		_, err = GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		_, _, err = TryLoadPodDelegates(fakePod, netConf, clientInfo, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("Errors when namespace isolation is violated", func() {
		fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"delegates": [{
			"name": "weave1",
				"cniVersion": "0.2.0",
				"type": "weave-net"
			}],
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml",
			"namespaceIsolation": true
		}`

		Expect(err).NotTo(HaveOccurred())

		net1 := `{
	"name": "net1",
	"type": "mynet",
	"cniVersion": "0.2.0"
}`

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())

		netConf, err := types.LoadNetConf([]byte(conf))
		netConf.ConfDir = tmpDir
		_, err = GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)

		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError("GetNetworkDelegates: namespace isolation enabled, annotation violates permission, pod is in namespace test but refers to target namespace kube-system"))

	})

	It("Properly allows a specified namespace reference when namespace isolation is enabled", func() {
		fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")
		conf := `{
			"name":"node-cni-network",
			"type":"multus",
			"delegates": [{
			"name": "weave1",
				"cniVersion": "0.2.0",
				"type": "weave-net"
			}],
			"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml",
			"namespaceIsolation": true,
			"globalNamespaces": "kube-system,donkey-kong"
		}`

		Expect(err).NotTo(HaveOccurred())

		net1 := `{
	"name": "net1",
	"type": "mynet",
	"cniVersion": "0.2.0"
}`

		clientInfo := NewFakeClientInfo()
		_, err = clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		k8sArgs, err := GetK8sArgs(args)
		Expect(err).NotTo(HaveOccurred())

		pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		networks, err := GetPodNetwork(pod)
		Expect(err).NotTo(HaveOccurred())

		netConf, err := types.LoadNetConf([]byte(conf))
		netConf.ConfDir = tmpDir
		_, err = GetNetworkDelegates(clientInfo, pod, networks, netConf, nil)

		Expect(err).NotTo(HaveOccurred())

	})

	Context("Error function", func() {
		It("Returns proper error message", func() {
			err := &NoK8sNetworkError{"no kubernetes network found"}
			Expect(err.Error()).To(Equal("no kubernetes network found"))
		})
	})

	Context("getDefaultNetDelegateCRD", func() {
		It("fails when netConf contains bad confDir", func() {
			fakePod := testutils.NewFakePod(fakePodName, "", "net1")
			conf := `{
				"name":"node-cni-network",
				"type":"multus",
				"clusterNetwork": "net2",
				"multusNamespace" : "kube-system",
				"kubeconfig":"/etc/kubernetes/node-kubeconfig.yaml"
			}`
			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", ""))
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net2", ""))
			Expect(err).NotTo(HaveOccurred())

			_, err = GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			netConf.ConfDir = "garbage value"
			_, err = GetDefaultNetworks(fakePod, netConf, clientInfo, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("GetK8sArgs", func() {
		It("fails when provided with bad format", func() {
			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")
			args = &skel.CmdArgs{
				Args: fmt.Sprintf("K8S_POD_NAME:%s;K8S_POD_NAMESPACE:%s;K8S_POD_UID:%s", fakePod.Name, fakePod.Namespace, fakePod.UID),
			}
			// using colon instead of equals sign makes an invalid CmdArgs

			_, err := GetK8sArgs(args)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("getKubernetesDelegate", func() {
		It("failed to get a ResourceClient instance", func() {
			fakePod := testutils.NewFakePod(fakePodName, "net1,net2", "")
			net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.2.0"
	}`
			net2 := `{
		"name": "net2",
		"type": "mynet2",
		"cniVersion": "0.2.0"
	}`
			net3 := `{
		"name": "net3",
		"type": "mynet3",
		"cniVersion": "0.2.0"
	}`

			clientInfo := NewFakeClientInfo()
			_, err := clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(
				testutils.NewFakeNetAttachDefAnnotation(fakePod.ObjectMeta.Namespace, "net1", net1))
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(
				testutils.NewFakeNetAttachDefAnnotation(fakePod.ObjectMeta.Namespace, "net2", net2))
			Expect(err).NotTo(HaveOccurred())
			// net3 is not used; make sure it's not accessed
			_, err = clientInfo.AddNetAttachDef(
				testutils.NewFakeNetAttachDefAnnotation(fakePod.ObjectMeta.Namespace, "net3", net3))
			Expect(err).NotTo(HaveOccurred())

			networks, err := GetPodNetwork(fakePod)
			Expect(err).NotTo(HaveOccurred())

			netConf, err := types.LoadNetConf([]byte(genericConf))
			netConf.ConfDir = tmpDir
			_, err = GetNetworkDelegates(clientInfo, fakePod, networks, netConf, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("parsePodNetworkObjectName", func() {
		DescribeTable("fails to get podnetwork given bad annotation values", func(networkAnnot string) {
			pod := testutils.NewFakePod(fakePodName, "net1", "")
			pod.Annotations[networkAttachmentAnnot] = networkAnnot
			_, err = GetPodNetwork(pod)
			Expect(err).To(HaveOccurred())
		},
			Entry("can't have more than 2 items separated by \"/\"", "root@someIP/root@someOtherIP/root@thirdIP"),
			Entry("can't have more than 2 items separated by \"@\"", "root@someIP/root@someOtherIP@garbagevalue"),
			Entry("not matching comma-delimited format", "root@someIP/root@someOtherIP"),
			Entry("invalid network interface name space in netdev name", "default/net1@myIfc Name"),
			Entry("invalid network interface name too long", "default/net1@very_long_interface_name"),
		)

		DescribeTable("gets pod network successfully from annotation values", func(networkAnnot string) {
			pod := testutils.NewFakePod(fakePodName, "net1", "")
			pod.Annotations[networkAttachmentAnnot] = networkAnnot
			_, err = GetPodNetwork(pod)
			Expect(err).ToNot(HaveOccurred())
		},
			Entry("network without namespace", "net1"),
			Entry("network with namespace", "default/net1"),
			Entry("network with interface name", "net1@my_interface"),
			Entry("network with interface name and namespace", "default/net1@my_interface"),
		)
	})

	Context("setPodNetworkAnnotation", func() {
		It("Sets pod network annotations without error", func() {
			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.2.0"
	}`

			clientInfo := NewFakeClientInfo()
			_, err := clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())

			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
			Expect(err).NotTo(HaveOccurred())

			fakeStatus := []nettypes.NetworkStatus{
				{
					Name:      "cbr0",
					Interface: "eth0",
					IPs:       []string{"10.244.1.2"},
					Mac:       "92:79:27:01:7c:ce",
				},
				{
					Name:      "test-net-attach-def-1",
					Interface: "net1",
					IPs:       []string{"1.1.1.1"},
					Mac:       "ea:0e:fa:63:95:f9",
				},
			}
			err = netutils.SetNetworkStatus(clientInfo.Client, pod, fakeStatus)
			Expect(err).NotTo(HaveOccurred())
		})

		// TODO Still figuring this next one out. deals with exponentialBackoff
		// It("Fails to set pod network annotations without error", func() {
		// 	fakePod := testutils.NewFakePod("testpod", "kube-system/net1", "")

		// 	net1 := `{
		// 	"name": "net1",
		// 	"type": "mynet",
		// 	"cniVersion": "0.2.0"
		// }`

		// 	args := &skel.CmdArgs{
		// 		Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
		// 	}

		//	clientInfo := NewFakeClientInfo()
		//	_, err := clientInfo.AddPod(fakePod)
		//	Expect(err).NotTo(HaveOccurred())
		//	_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
		//	Expect(err).NotTo(HaveOccurred())

		// 	k8sArgs, err := GetK8sArgs(args)
		// 	Expect(err).NotTo(HaveOccurred())

		// 	pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		// 	Expect(err).NotTo(HaveOccurred())

		// 	networkstatus := "test status"
		// 	_, err = setPodNetworkAnnotation(clientInfo, "test", pod, networkstatus)
		// 	Expect(err).NotTo(HaveOccurred())
		// })
	})

	Context("setPodNetworkAnnotation", func() {
		It("Sets pod network annotations without error", func() {
			fakePod := testutils.NewFakePod("testpod", "kube-system/net1", "")

			net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.2.0"
	}`

			clientInfo := NewFakeClientInfo()
			_, err := clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())

			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			args = &skel.CmdArgs{
				Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", fakePod.Name, fakePod.Namespace, "blahblah"),
			}
			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
			Expect(err).NotTo(HaveOccurred())

			fakeStatus := []nettypes.NetworkStatus{
				{
					Name:      "cbr0",
					Interface: "eth0",
					IPs:       []string{"10.244.1.2"},
					Mac:       "92:79:27:01:7c:ce",
				},
				{
					Name:      "test-net-attach-def-1",
					Interface: "net1",
					IPs:       []string{"1.1.1.1"},
					Mac:       "ea:0e:fa:63:95:f9",
				},
			}
			err = netutils.SetNetworkStatus(clientInfo.Client, pod, fakeStatus)
			Expect(err).NotTo(HaveOccurred())
		})

		// TODO Still figuring this next one out. deals with exponentialBackoff
		// It("Fails to set pod network annotations without error", func() {
		// 	fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

		// 	net1 := `{
		// 	"name": "net1",
		// 	"type": "mynet",
		// 	"cniVersion": "0.2.0"
		// }`

		//	clientInfo := NewFakeClientInfo()
		//	_, err := clientInfo.AddPod(fakePod)
		//	Expect(err).NotTo(HaveOccurred())
		//	_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
		//	Expect(err).NotTo(HaveOccurred())

		// 	k8sArgs, err := GetK8sArgs(args)
		// 	Expect(err).NotTo(HaveOccurred())

		// 	pod, err := clientInfo.GetPod(string(k8sArgs.K8S_POD_NAMESPACE), string(k8sArgs.K8S_POD_NAME))
		// 	Expect(err).NotTo(HaveOccurred())

		// 	networkstatus := "test status"
		// 	_, err = setPodNetworkAnnotation(clientInfo, "test", pod, networkstatus)
		// 	Expect(err).NotTo(HaveOccurred())
		// })
	})

	Context("SetNetworkStatus", func() {
		It("Sets network status without error when pod UIDs match", func() {
			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "0000:00:00.0", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(clientInfo, k8sArgs, netstatus, netConf)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Sets pod network annotations without error when runtime does not provide a pod UID", func() {
			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "0000:00:00.0", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			args = &skel.CmdArgs{
				Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.Name, fakePod.Namespace),
			}
			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(clientInfo, k8sArgs, netstatus, netConf)
			Expect(err).NotTo(HaveOccurred())
		})

		It("Fails to set pod network annotations when pod UIDs don't match", func() {
			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "0000:00:00.0", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			args = &skel.CmdArgs{
				Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", fakePod.Name, fakePod.Namespace, "foobar"),
			}
			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(clientInfo, k8sArgs, netstatus, netConf)
			Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("expected pod %s/%s UID %q but got %q from Kube API",
				fakePod.Namespace, fakePod.Name, string(k8sArgs.K8S_POD_UID), fakePod.UID)))
		})

		It("Sets network status with kubeclient built from kubeconfig and attempts to connect", func() {
			kubeletconf, err := os.Create("/etc/kubernetes/kubelet.conf")
			kubeletconfDef := `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUN5RENDQWJDZ0F3SUJBZ0lCQURBTkJna3Foa2lHOXcwQkFRc0ZBREFWTVJNd0VRWURWUVFERXdwcmRXSmwKY201bGRHVnpNQjRYRFRFNU1EVXpNVEUxTVRRME1Gb1hEVEk1TURVeU9ERTFNVFEwTUZvd0ZURVRNQkVHQTFVRQpBeE1LYTNWaVpYSnVaWFJsY3pDQ0FTSXdEUVlKS29aSWh2Y05BUUVCQlFBRGdnRVBBRENDQVFvQ2dnRUJBS3pLCnZQSHNxQWpMSHdxbDdMaDdQeTJuSndEdzAwTU4rZjFVTWtIS1BrOTVsTVRVRmgrMTVob05pWVJjaGt2d3VTRXMKRXNLYTJBRXpVeCtxR3hqTXptb01RdklMamNLbVdUS3ViNXZvZ29WV3l0N2ZzaW1jUlk4c2hWbmFSQ1pQZnptYgpUTVVRcFNHbUc5WWNGNlJhMnhwbTJ6Qm5aVWM0QjN6M1UxeHE3b1NRREp5ZVRna3VEZDB3SGhLay9tYWREYlgyCk5DU2ROVjRoUEFJcWY0MVZWc0hGV3c4WWpOUGllMVZBdWZQZDBRQlJuVFgraW50dm9weVpuWnJoVFJzVU5CanMKRWc0UGFEVXRMZDZsSUxqUnhEN2RkL1JYUWZaQ1E5azI3b0t1eU5RZUJMaWdhb052M3JPeExPWGxMaU1HUGZpVgpPTktxencwaGFDUlF1cHdoUlFVQ0F3RUFBYU1qTUNFd0RnWURWUjBQQVFIL0JBUURBZ0trTUE4R0ExVWRFd0VCCi93UUZNQU1CQWY4d0RRWUpLb1pJaHZjTkFRRUxCUUFEZ2dFQkFGU0MrYmJHaENZTyszOXA2QVJtOFBYbnZFTmIKTjdNd2VWSXVGazh3T3c2RWlHOTllZTJIb25KOCtxaEFLNXlCNVU0d3FEM2FkY0hNTHBGVUoxMVMrSVYra2hCYgo0SGYrcEtVZEJxM3MvYXAxMmppdUNZMUVDanpIVjZ5SDZLRGwrZEdibDR1dVJ6S016SkZteFpncEl4TUVqbEZ0CnByK2MzQmdaWWVVYlpTdDFhR2VObFlvdGxKZEFBbWlZcmkxcFAzOUxzb2xZbWJEOTNVb1NTYnhoR2lkSzBjNHcKbHV5aUxJQWJUVnJxMEo1UllCa05ZOGdMVTBRZVFJaVZTYWhkc3cvakgxL0dZY2J4alN6R1ZwOTAwb1ZMWUpsQQo5SkhVaUlTb3VHVTE1QVRpMklvN0tOa2NkdW1hMCtPbU1IcnM4RGE3UEo3VzBjSFJNYWZXVG1xSE1RST0KLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
    server: https://invalid.local:6443
  name: kubernetes
contexts:
- context:
    cluster: kubernetes
    user: system:node:localhost.localdomain
  name: system:node:localhost.localdomain@kubernetes
current-context: system:node:localhost.localdomain@kubernetes
kind: Config
preferences: {}
users:
- name: system:node:localhost.localdomain
  user:
    client-certificate-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSURBVENDQWVtZ0F3SUJBZ0lJWjd2bEJJYUF6V3d3RFFZSktvWklodmNOQVFFTEJRQXdGVEVUTUJFR0ExVUUKQXhNS2EzVmlaWEp1WlhSbGN6QWVGdzB4T1RBMU16RXhOVEUwTkRCYUZ3MHlNREExTXpBeE5URTBOREZhTUVNeApGVEFUQmdOVkJBb1RESE41YzNSbGJUcHViMlJsY3pFcU1DZ0dBMVVFQXhNaGMzbHpkR1Z0T201dlpHVTZiRzlqCllXeG9iM04wTG14dlkyRnNaRzl0WVdsdU1JSUJJakFOQmdrcWhraUc5dzBCQVFFRkFBT0NBUThBTUlJQkNnS0MKQVFFQTFMcmZlMWlzUGkzQ2J4OHh0Q1htUE5RNi9MV2FVRGtWUTVQZHRrUCt3VWJnSVBSemNtRzNEcnUya0kvagprMTBkM2lIMzlWZWQ5R1Y3M252clZuSHdKc2RBeUM1ZmJUU0FQVFVTSTlvdDFRRmxDUVBnQ2JLbjBRbmxUeUhXCjJjZ04rNkNwVitFOHRaVmoydnA2aEw5ZkdLNm1CQi9iOFRTd0ZmMUZrZ1gvYUxjdXpmQ2hmVFNDOWlRTk15cEEKY2pmWnRJM1orM2x1c0lQek1aQTU2T2VzaHc5Z0ZCR1JMN0c2R1pmSnBvTmhlcUw5Zmp3VFRkNURlbVZXcUxURwpOWTVoYVd4YnMvVW04bjNEL3ZVdUJFT2E2MUNnL3BpY1JFN1JteEphSUViYkJTU1dXZEgzWDlrem5RdHJrUXloCi9vMWZ6UldacXlhQmN4cUdRVjdCUksxbUp3SURBUUFCb3ljd0pUQU9CZ05WSFE4QkFmOEVCQU1DQmFBd0V3WUQKVlIwbEJBd3dDZ1lJS3dZQkJRVUhBd0l3RFFZSktvWklodmNOQVFFTEJRQURnZ0VCQUNEWGRPQ3FxVUx6b1FJRgpaWGpBNWxBMXArZG1KaUg2Q016N2taTWozazkzbGs3ZmZTWXZKQjB3MFY2UUZGcExQNUJON1pFRzNsTmxKdkZzCjFhR2M4Q0tvV3kzNzJvR1ZnRERlTUFZQ0dic0RLYnhTMHVETHcydGxuQkpoTTRFc1lldHBnNUE0dmpUa0g3SWkKVzljb1V4V2xWdjAvN2VPMW1sTzloYVhMQnJjS1l0eTNneEF6R2NJNW9wNnpYZjFLNk5UMWJaN2gya1dvdyt1MgpNZXNYZFFueHdVZ0YzdzNWMVREQSt1UGFFN0R2MmRvMnNTRTc4Mk9rRDhna0UzdytJSnhqOXVwSTMrcDVOVzBaCmtDMVk2b3NIN0pFT1RHQW8yeTZ0b2pFNngwdTJ6R0E3UVVpM1N4czNMcnhLcFFkSFN1aitZZnh0dkgvOWY4ak4KS1BMbFV5ST0KLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=
    client-key-data: LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVktLS0tLQpNSUlFb2dJQkFBS0NBUUVBMUxyZmUxaXNQaTNDYng4eHRDWG1QTlE2L0xXYVVEa1ZRNVBkdGtQK3dVYmdJUFJ6CmNtRzNEcnUya0kvamsxMGQzaUgzOVZlZDlHVjczbnZyVm5Id0pzZEF5QzVmYlRTQVBUVVNJOW90MVFGbENRUGcKQ2JLbjBRbmxUeUhXMmNnTis2Q3BWK0U4dFpWajJ2cDZoTDlmR0s2bUJCL2I4VFN3RmYxRmtnWC9hTGN1emZDaApmVFNDOWlRTk15cEFjamZadEkzWiszbHVzSVB6TVpBNTZPZXNodzlnRkJHUkw3RzZHWmZKcG9OaGVxTDlmandUClRkNURlbVZXcUxUR05ZNWhhV3hicy9VbThuM0QvdlV1QkVPYTYxQ2cvcGljUkU3Um14SmFJRWJiQlNTV1dkSDMKWDlrem5RdHJrUXloL28xZnpSV1pxeWFCY3hxR1FWN0JSSzFtSndJREFRQUJBb0lCQUJ0bjA4QzFSTU5oNjhtYgpFREV3TE1BcmEwb0JMMWNrYzN2WVFkam9XNXFVd2UwYzhQNk1YaVAweE9sTTBEbTg1a3NtdnlZSldwMFFzZXVRCnRWbldwZVNwQ015QlJPUHh2bytrRmFrdXczYk1qaktpSUN1L3EyVC96RjNzY3h4dGJIZTlVL094WGJ2YStobE0KNlpuT2ViYlpVU1A0NHNIcFVzSVNkZk1BK00ySmg1UFJibGZWaUFEY1hxNFR5RU1JaStzRkhOcFIrdmdWZzRFawp4RmFVaS83V0E2YUxWVzBUTzREdjMwbTJ0TVczWXN1bk1LTU0xOTNyUEZrU0dEdFpheWV2Z0JDeURXaFhOTEo2Clh1cTNxSUg4bFE2bzRBUjMvcDc1ZW9hOCtrVzVmT3o2UWF3WnpPYlBENkRCQlVOYVM1YklXaVV1dmx5L0JlM20KZnlxK3NRRUNnWUVBMW84R3l6ODk2bFhwdU1yVXVsb2orbGp5U0FaNkpLOCsyaFMvQnpyREx6NlpvY3FzKzg3awpVUkwzKy9LL1pja2pIMVVDeXROVVZ6Q3RKaG4zZmdLS2dpQWhsU0pNRzhqc05sbEkydFZSazNZZ1RCcUg2bXZxCit3citsTUxoUDZxbWFObUx3QXljY2lEanpMdXlRdjhVOFhKazJOdVFsQlFwbkt2eWJIRGdxSUVDZ1lFQS9kRnMKazNlYmRNNFAxV2psYXJoRTV5blpuRmdQbDg1L2Vudk4rQ1oxcStlMGxYendaUGswdWdJUWozYyt2UEpLWlh0OApLWk1HQjM0N2VLNlFIL3J1a2xRWXlLOStHeUV1YnRJQUZ2NWFrYXZxV1haR1p5ZC9QdDR1V09adXMrd3BnSG00CkxFY0lzZElsYkpFY2RJTzJyb3FaY0VNY3FEbGtXcTdwQWxqU2VxY0NnWUJYdUQ0RTFxUlByRFJVRXNrS0wxUksKUkJjNkR6dmN4N0VncEI2OXErNms0Q2tibHF0R2YvMmtqK2JISVNYVFRYcUlrczhEY1ljbjVvVEQ4UlhZZE4xLworZmNBNi9iRjNVMkZvdGRBY0xwYldZNDJ6eG9HWTN5OGluQXZEY1hkcTcxQlhML2dFc2ZiZVVycEowdm9URFdaCnlUVWwzQTZ1RzlndmI3VTdWS0xsQVFLQmdBTmNscmVOU2YzT0ROK2l1QWNsMGFQT0poZXdBdVRiMDB4bi8xNWUKQkFqMjFLbDJNaWprTkJLU25HMktBc2ExM3M1aFNFKzBwc3ZLbkRjSStOZXpseDFSQjlNQW9BYno5WTE2TW80YgphRSt0bXpqOEhBcVp0MUc1MTV0TjBnR0lDelNzYUFnT0dNdGlJU1RDOTBHRHpST2F1bFdHVGdiY1c3dm52U1pPCnp0clpBb0dBWmtIRWV5em16Z2cxR3dtTzN3bmljSHRMR1BQRFhiSW53NTdsdkIrY3lyd0FrVEs1MlFScTM0VkMKRDhnQWFwMTU2OWlWUER3YlgrNkpBQk1WQ2tNUmdxMjdHanUzN0pVY2Fib2g1YzJQeTBYNUlhUG8rek1hWHgvQwpqbjUvUW5YandjU1MrRU5hL1lXVWcxWEVjQjJYdEM0UExCdGUycitrUTVLbFNOREcxSTQ9Ci0tLS0tRU5EIFJTQSBQUklWQVRFIEtFWS0tLS0tCg==`

			kubeletconf.Write([]byte(kubeletconfDef))

			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "/etc/kubernetes/kubelet.conf",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "0000:00:00.0", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(nil, k8sArgs, netstatus, netConf)
			Expect(err).To(HaveOccurred())
		})

		It("Fails to set network status without kubeclient or kubeconfig", func() {
			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`
			// note that the provided kubeconfig is invalid

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(nil, k8sArgs, netstatus, netConf)
			Expect(err).To(HaveOccurred())
		})

		It("Skips network status given no config", func() {
			result := &types020.Result{
				CNIVersion: "0.2.0",
				IP4: &types020.IPConfig{
					IP: *testutils.EnsureCIDR("1.1.1.2/24"),
				},
			}

			conf := `{
			"name": "node-cni-network",
			"type": "multus",
			"kubeconfig": "",
			"delegates": [{
				"type": "weave-net"
			}],
		  "runtimeConfig": {
			  "portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			  ]
			}
		}`

			delegate, err := types.LoadDelegateNetConf([]byte(conf), nil, "0000:00:00.0", "")
			Expect(err).NotTo(HaveOccurred())

			delegateNetStatuses, err := netutils.CreateNetworkStatuses(result, delegate.Conf.Name, delegate.MasterPlugin, nil)
			GinkgoT().Logf("delegateNetStatuses %+v\n", delegateNetStatuses)
			Expect(err).NotTo(HaveOccurred())

			netstatus := make([]nettypes.NetworkStatus, 0)
			for _, status := range delegateNetStatuses {
				netstatus = append(netstatus, *status)
			}

			fakePod := testutils.NewFakePod(fakePodName, "kube-system/net1", "")

			netConf, err := types.LoadNetConf([]byte(conf))
			Expect(err).NotTo(HaveOccurred())

			net1 := `{
			"name": "net1",
			"type": "mynet",
			"cniVersion": "0.2.0"
		}`

			clientInfo := NewFakeClientInfo()
			_, err = clientInfo.AddPod(fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = clientInfo.AddNetAttachDef(testutils.NewFakeNetAttachDef("kube-system", "net1", net1))
			Expect(err).NotTo(HaveOccurred())

			k8sArgs, err := GetK8sArgs(args)
			Expect(err).NotTo(HaveOccurred())

			err = SetNetworkStatus(nil, k8sArgs, netstatus, netConf)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("DRA (Dynamic Resource Allocation) integration", func() {
		var tmpDir string
		var err error

		BeforeEach(func() {
			tmpDir, err = os.MkdirTemp("", "multus_dra_test")
			Expect(err).NotTo(HaveOccurred())
		})

		AfterEach(func() {
			err := os.RemoveAll(tmpDir)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("when pod has a DRA claim and the NAD carries a resourceName annotation", func() {
			// Override getResourceClientFunc so the kubelet stub returns an empty map,
			// letting us isolate the DRA branch in getKubernetesDelegate.
			var origGetResourceClient func(string) (types.ResourceClient, error)
			BeforeEach(func() {
				origGetResourceClient = getResourceClientFunc
				getResourceClientFunc = func(string) (types.ResourceClient, error) {
					return &fakeEmptyResourceClient{}, nil
				}
			})
			AfterEach(func() { getResourceClientFunc = origGetResourceClient })

			It("should populate resourceMap from the DRA ResourceSlice when resourceMap is nil", func() {
				const fakePodName = "dra-test-pod"
				const fakeNamespace = "default"
				const sriovResName = "sriovnetwork.k8snetworkplumbingwg.io/sriov_vf"

				netAttachDef := `{"name":"sriov-net","type":"sriov","cniVersion":"0.3.1"}`
				claimName := "sriov-claim"
				claimNamePtr := claimName
				driverName := "sriovnetwork.k8snetworkplumbingwg.io"
				poolName := "sriov-pool"
				deviceName := "vf-1"
				deviceID := "pci:0000:00:01.0"

				fakePod := testutils.NewFakePod(fakePodName, "sriov-net", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{Name: claimName, ResourceClaimName: &claimNamePtr},
				}

				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// NAD carries the resourceName annotation — this triggers the DRA lookup path.
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "sriov-net", netAttachDef)
				nad.Annotations = map[string]string{resourceNameAnnot: sriovResName}
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				deviceIDVal := deviceID
				resNameVal := sriovResName
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{Name: "sriov-slice"},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool:   resourcev1api.ResourcePool{Name: poolName, ResourceSliceCount: 1},
						Devices: []resourcev1api.Device{
							{Name: deviceName, Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
								"k8s.cni.cncf.io/deviceID":     {StringValue: &deviceIDVal},
								"k8s.cni.cncf.io/resourceName": {StringValue: &resNameVal},
							}},
						},
					},
				}
				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: fakeNamespace},
					Status: resourcev1api.ResourceClaimStatus{Allocation: &resourcev1api.AllocationResult{
						Devices: resourcev1api.DeviceAllocationResult{Results: []resourcev1api.DeviceRequestAllocationResult{
							{Request: "sriov", Driver: driverName, Pool: poolName, Device: deviceName},
						}},
					}},
				}

				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				net := &types.NetworkSelectionElement{Name: "sriov-net", Namespace: fakeNamespace}
				// Pass nil so getKubernetesDelegate enters the DRA lookup branch.
				delegate, resourceMap, err := getKubernetesDelegate(clientInfo, net, tmpDir, fakePod, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegate).NotTo(BeNil())

				// The DRA device ID must be in the resource map under the NAD resourceName key.
				Expect(resourceMap).To(HaveKey(sriovResName))
				Expect(resourceMap[sriovResName].DeviceIDs).To(ContainElement(deviceID))
			})
		})

		Context("when GetNetworkDelegates is called with DRA-enabled pod", func() {
			It("should successfully retrieve delegates with DRA resources", func() {
				const fakePodName string = "dra-network-pod"
				const fakeNamespace string = "default"

				// Create network attachment definition
				netAttachDef := `{
					"name": "dra-network",
					"type": "bridge",
					"cniVersion": "0.3.1"
				}`

				// Create fake pod with DRA resource claims
				claimName := "network-claim"
				claimNamePtr := &claimName
				fakePod := testutils.NewFakePod(fakePodName, "dra-network", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{
						ResourceClaimName: claimNamePtr,
					},
				}

				// Setup client
				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// Create network attachment definition with resource name annotation
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "dra-network", netAttachDef)
				nad.Annotations = map[string]string{
					resourceNameAnnot: "dra-network-claim/gpu",
				}
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// Create DRA resources
				deviceName := "nic-1"
				driverName := "network.example.com"
				poolName := "network-pool"
				requestName := "gpu"
				deviceID := "pci:0000:00:02.0"
				// NAD k8s.v1.cni.cncf.io/resourceName must match device attribute k8s.cni.cncf.io/resourceName
				nadResourceKey := "dra-network-claim/gpu"

				deviceIDValue := deviceID
				nadResourceKeyVal := nadResourceKey
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{
						Name: "network-resource-slice",
					},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool: resourcev1api.ResourcePool{
							Name:               poolName,
							ResourceSliceCount: 1,
						},
						Devices: []resourcev1api.Device{
							{
								Name: deviceName,
								Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
									"k8s.cni.cncf.io/deviceID": {
										StringValue: &deviceIDValue,
									},
									"k8s.cni.cncf.io/resourceName": {
										StringValue: &nadResourceKeyVal,
									},
								},
							},
						},
					},
				}

				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      claimName,
						Namespace: fakeNamespace,
					},
					Status: resourcev1api.ResourceClaimStatus{
						Allocation: &resourcev1api.AllocationResult{
							Devices: resourcev1api.DeviceAllocationResult{
								Results: []resourcev1api.DeviceRequestAllocationResult{
									{
										Request: requestName,
										Driver:  driverName,
										Pool:    poolName,
										Device:  deviceName,
									},
								},
							},
						},
					},
				}

				// Add DRA resources to fake client
				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				// Get pod network
				networks, err := GetPodNetwork(fakePod)
				Expect(err).NotTo(HaveOccurred())
				Expect(networks).NotTo(BeEmpty())

				// Create NetConf
				conf := &types.NetConf{
					ConfDir: tmpDir,
				}

				// Get network delegates
				resourceMap := make(map[string]*types.ResourceInfo)
				delegates, err := GetNetworkDelegates(clientInfo, fakePod, networks, conf, resourceMap)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegates).NotTo(BeEmpty())
				Expect(delegates[0]).NotTo(BeNil())
			})
		})

		Context("when DRA resources are used in TryLoadPodDelegates", func() {
			It("should successfully load delegates with DRA resources", func() {
				const fakePodName string = "dra-delegate-pod"
				const fakeNamespace string = "default"

				// Create network attachment definition
				netAttachDef := `{
					"name": "dra-delegate-network",
					"type": "macvlan",
					"cniVersion": "0.3.1"
				}`

				// Create fake pod with DRA resource claims
				claimName := "delegate-claim"
				claimNamePtr := &claimName
				fakePod := testutils.NewFakePod(fakePodName, "dra-delegate-network", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{
						ResourceClaimName: claimNamePtr,
					},
				}

				// Setup client
				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// Create network attachment definition
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "dra-delegate-network", netAttachDef)
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// Create DRA resources
				deviceName := "macvlan-device"
				driverName := "macvlan.example.com"
				poolName := "macvlan-pool"
				requestName := "nic"
				deviceID := "pci:0000:00:03.0"

				deviceIDValue := deviceID
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{
						Name: "macvlan-resource-slice",
					},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool: resourcev1api.ResourcePool{
							Name:               poolName,
							ResourceSliceCount: 1,
						},
						Devices: []resourcev1api.Device{
							{
								Name: deviceName,
								Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
									"k8s.cni.cncf.io/deviceID": {
										StringValue: &deviceIDValue,
									},
								},
							},
						},
					},
				}

				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      claimName,
						Namespace: fakeNamespace,
					},
					Status: resourcev1api.ResourceClaimStatus{
						Allocation: &resourcev1api.AllocationResult{
							Devices: resourcev1api.DeviceAllocationResult{
								Results: []resourcev1api.DeviceRequestAllocationResult{
									{
										Request: requestName,
										Driver:  driverName,
										Pool:    poolName,
										Device:  deviceName,
									},
								},
							},
						},
					},
				}

				// Add DRA resources to fake client
				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				// Create NetConf with a default delegate
				confStr := `{
					"name": "test-network",
					"type": "multus",
					"delegates": [{
						"name": "default-network",
						"type": "bridge"
					}],
					"confDir": "` + tmpDir + `"
				}`

				conf, err := types.LoadNetConf([]byte(confStr))
				Expect(err).NotTo(HaveOccurred())

				// Try loading pod delegates
				resourceMap := make(map[string]*types.ResourceInfo)
				count, updatedClient, err := TryLoadPodDelegates(fakePod, conf, clientInfo, resourceMap)
				Expect(err).NotTo(HaveOccurred())
				Expect(updatedClient).NotTo(BeNil())
				Expect(count).To(BeNumerically(">", 0))
			})
		})

		Context("when pod has no DRA resources", func() {
			It("should handle pods without DRA resources gracefully", func() {
				const fakePodName string = "no-dra-pod"
				const fakeNamespace string = "default"

				// Create network attachment definition
				netAttachDef := `{
					"name": "simple-network",
					"type": "bridge",
					"cniVersion": "0.3.1"
				}`

				// Create fake pod WITHOUT DRA resource claims
				fakePod := testutils.NewFakePod(fakePodName, "simple-network", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{} // Empty

				// Setup client
				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// Create network attachment definition
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "simple-network", netAttachDef)
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// Get the network selection element
				net := &types.NetworkSelectionElement{
					Name:      "simple-network",
					Namespace: fakeNamespace,
				}

				// Call getKubernetesDelegate - should work without DRA
				delegate, resourceMap, err := getKubernetesDelegate(clientInfo, net, tmpDir, fakePod, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegate).NotTo(BeNil())
				// ResourceMap should be empty (no DRA resources)
				Expect(len(resourceMap)).To(Equal(0))
			})
		})

		Context("when DRA client fails to get resources", func() {
			var origGetResourceClient func(string) (types.ResourceClient, error)

			BeforeEach(func() {
				origGetResourceClient = getResourceClientFunc
				// Stub kubelet so we get past device-plugin checkpoint/socket and exercise draclient.
				getResourceClientFunc = func(string) (types.ResourceClient, error) {
					return &fakeEmptyResourceClient{}, nil
				}
			})

			AfterEach(func() {
				getResourceClientFunc = origGetResourceClient
			})

			It("should return an error from getKubernetesDelegate", func() {
				const fakePodName string = "dra-fail-pod"
				const fakeNamespace string = "default"
				const resourceName = "example.com/gpu"

				// Create network attachment definition
				netAttachDef := `{
					"name": "fail-network",
					"type": "bridge",
					"cniVersion": "0.3.1"
				}`

				// Create fake pod with DRA resource claims that don't exist in the API
				claimName := "non-existent-claim"
				claimNamePtr := &claimName
				fakePod := testutils.NewFakePod(fakePodName, "fail-network", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{
						Name:              claimName,
						ResourceClaimName: claimNamePtr,
					},
				}

				// Setup client
				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// NAD must have resourceName annotation so getKubernetesDelegate runs the DRA client path
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "fail-network", netAttachDef)
				nad.Annotations = map[string]string{
					resourceNameAnnot: resourceName,
				}
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// Do NOT create the ResourceClaim — draclient.GetPodResourceMap fails on API Get.

				net := &types.NetworkSelectionElement{
					Name:      "fail-network",
					Namespace: fakeNamespace,
				}

				_, _, err = getKubernetesDelegate(clientInfo, net, tmpDir, fakePod, nil)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to get resourceMap from DRA client"))
				Expect(err.Error()).To(ContainSubstring("not found"))
			})
		})

		Context("when using getNetDelegate with DRA resources", func() {
			It("should retrieve delegates with DRA resources populated", func() {
				const fakePodName string = "netdelegate-dra-pod"
				const fakeNamespace string = "default"

				// Create network attachment definition
				netAttachDef := `{
					"name": "netdelegate-network",
					"type": "ipvlan",
					"cniVersion": "0.3.1"
				}`

				// Create fake pod with DRA resource claims
				claimName := "netdelegate-claim"
				claimNamePtr := &claimName
				fakePod := testutils.NewFakePod(fakePodName, "", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{
						ResourceClaimName: claimNamePtr,
					},
				}

				// Setup client
				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// Create network attachment definition
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "netdelegate-network", netAttachDef)
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// Create DRA resources
				deviceName := "ipvlan-device"
				driverName := "ipvlan.example.com"
				poolName := "ipvlan-pool"
				requestName := "vnic"
				deviceID := "pci:0000:00:04.0"

				deviceIDValue := deviceID
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ipvlan-resource-slice",
					},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool: resourcev1api.ResourcePool{
							Name:               poolName,
							ResourceSliceCount: 1,
						},
						Devices: []resourcev1api.Device{
							{
								Name: deviceName,
								Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
									"k8s.cni.cncf.io/deviceID": {
										StringValue: &deviceIDValue,
									},
								},
							},
						},
					},
				}

				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      claimName,
						Namespace: fakeNamespace,
					},
					Status: resourcev1api.ResourceClaimStatus{
						Allocation: &resourcev1api.AllocationResult{
							Devices: resourcev1api.DeviceAllocationResult{
								Results: []resourcev1api.DeviceRequestAllocationResult{
									{
										Request: requestName,
										Driver:  driverName,
										Pool:    poolName,
										Device:  deviceName,
									},
								},
							},
						},
					},
				}

				// Add DRA resources to fake client
				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				// Call getNetDelegate
				resourceMap := make(map[string]*types.ResourceInfo)
				delegate, updatedResourceMap, err := getNetDelegate(clientInfo, fakePod, "netdelegate-network", tmpDir, fakeNamespace, resourceMap)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegate).NotTo(BeNil())
				Expect(updatedResourceMap).NotTo(BeNil())
			})
		})

		Context("when pod has both device-plugin resources and a DRA ResourceClaim", func() {
			// Both tests override getResourceClientFunc so the kubelet stub returns a pre-seeded
			// SR-IOV device-plugin allocation, letting us exercise the combined kubelet+DRA path.
			const sriovResourceName = "openshift/sriov"
			const sriovDeviceIDKubelet = "0000:01:00.4"
			var origGetResourceClient func(string) (types.ResourceClient, error)

			BeforeEach(func() {
				origGetResourceClient = getResourceClientFunc
				getResourceClientFunc = func(string) (types.ResourceClient, error) {
					return &fakeResourceClient{
						resourceMap: map[string]*types.ResourceInfo{
							sriovResourceName: {DeviceIDs: []string{sriovDeviceIDKubelet}},
						},
					}, nil
				}
			})

			AfterEach(func() {
				getResourceClientFunc = origGetResourceClient
			})

			It("should merge kubelet device-plugin entry with DRA SR-IOV claim that has full CNI attributes", func() {
				const fakePodName = "hybrid-sriov-pod"
				const fakeNamespace = "default"
				const sriovDeviceIDDRA = "0000:02:00.4"

				netAttachDef := `{"name":"sriov-net","type":"sriov","cniVersion":"0.3.1"}`
				claimName := "sriov-dra-claim"
				driverName := "sriovnetwork.k8snetworkplumbingwg.io"
				poolName := "sriov-pool"
				deviceName := "vf-0"

				claimNamePtr := claimName
				fakePod := testutils.NewFakePod(fakePodName, "sriov-net", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{Name: claimName, ResourceClaimName: &claimNamePtr},
				}

				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				// NAD carries the resourceName annotation → triggers both kubelet and DRA paths
				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "sriov-net", netAttachDef)
				nad.Annotations = map[string]string{resourceNameAnnot: sriovResourceName}
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// DRA device has both CNI attributes → appended to kubelet entry in resourceMap
				draDeviceID := sriovDeviceIDDRA
				draResName := sriovResourceName
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{Name: "sriov-dra-slice"},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool:   resourcev1api.ResourcePool{Name: poolName, ResourceSliceCount: 1},
						Devices: []resourcev1api.Device{
							{Name: deviceName, Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
								"k8s.cni.cncf.io/deviceID":     {StringValue: &draDeviceID},
								"k8s.cni.cncf.io/resourceName": {StringValue: &draResName},
							}},
						},
					},
				}
				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: fakeNamespace},
					Status: resourcev1api.ResourceClaimStatus{Allocation: &resourcev1api.AllocationResult{
						Devices: resourcev1api.DeviceAllocationResult{Results: []resourcev1api.DeviceRequestAllocationResult{
							{Request: "sriov", Driver: driverName, Pool: poolName, Device: deviceName},
						}},
					}},
				}

				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				net := &types.NetworkSelectionElement{Name: "sriov-net", Namespace: fakeNamespace}
				delegate, resourceMap, err := getKubernetesDelegate(clientInfo, net, tmpDir, fakePod, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegate).NotTo(BeNil())

				// Both kubelet and DRA device IDs must be present under the same resource name key
				Expect(resourceMap).To(HaveKey(sriovResourceName))
				Expect(resourceMap[sriovResourceName].DeviceIDs).To(ConsistOf(sriovDeviceIDKubelet, sriovDeviceIDDRA))
			})

			It("should silently skip a GPU DRA claim that has no CNI attributes and still resolve the device-plugin SR-IOV entry", func() {
				const fakePodName = "hybrid-gpu-pod"
				const fakeNamespace = "default"

				netAttachDef := `{"name":"sriov-net","type":"sriov","cniVersion":"0.3.1"}`
				claimName := "gpu-dra-claim"
				driverName := "gpu.nvidia.com"
				poolName := "gpu-pool"
				deviceName := "gpu-0"

				claimNamePtr := claimName
				fakePod := testutils.NewFakePod(fakePodName, "sriov-net", "")
				fakePod.Namespace = fakeNamespace
				fakePod.Status.ResourceClaimStatuses = []v1.PodResourceClaimStatus{
					{Name: claimName, ResourceClaimName: &claimNamePtr},
				}

				clientInfo := NewFakeClientInfo()
				_, err = clientInfo.AddPod(fakePod)
				Expect(err).NotTo(HaveOccurred())

				nad := testutils.NewFakeNetAttachDef(fakeNamespace, "sriov-net", netAttachDef)
				nad.Annotations = map[string]string{resourceNameAnnot: sriovResourceName}
				_, err = clientInfo.AddNetAttachDef(nad)
				Expect(err).NotTo(HaveOccurred())

				// GPU ResourceSlice intentionally has no k8s.cni.cncf.io/deviceID attribute
				gpuAttrVal := "gpu-model-a100"
				resourceSlice := &resourcev1api.ResourceSlice{
					ObjectMeta: metav1.ObjectMeta{Name: "gpu-dra-slice"},
					Spec: resourcev1api.ResourceSliceSpec{
						Driver: driverName,
						Pool:   resourcev1api.ResourcePool{Name: poolName, ResourceSliceCount: 1},
						Devices: []resourcev1api.Device{
							{Name: deviceName, Attributes: map[resourcev1api.QualifiedName]resourcev1api.DeviceAttribute{
								"gpu.nvidia.com/model": {StringValue: &gpuAttrVal},
							}},
						},
					},
				}
				resourceClaim := &resourcev1api.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: fakeNamespace},
					Status: resourcev1api.ResourceClaimStatus{Allocation: &resourcev1api.AllocationResult{
						Devices: resourcev1api.DeviceAllocationResult{Results: []resourcev1api.DeviceRequestAllocationResult{
							{Request: "gpu", Driver: driverName, Pool: poolName, Device: deviceName},
						}},
					}},
				}

				_, err = clientInfo.Client.ResourceV1().ResourceSlices().Create(context.TODO(), resourceSlice, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				_, err = clientInfo.Client.ResourceV1().ResourceClaims(fakeNamespace).Create(context.TODO(), resourceClaim, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				net := &types.NetworkSelectionElement{Name: "sriov-net", Namespace: fakeNamespace}
				delegate, resourceMap, err := getKubernetesDelegate(clientInfo, net, tmpDir, fakePod, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(delegate).NotTo(BeNil())

				// GPU claim contributed nothing; only the kubelet device-plugin entry is present
				Expect(resourceMap).To(HaveKey(sriovResourceName))
				Expect(resourceMap[sriovResourceName].DeviceIDs).To(Equal([]string{sriovDeviceIDKubelet}))
			})
		})
	})
})
