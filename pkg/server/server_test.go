// Copyright (c) 2022 Multus Authors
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

// disable dot-imports only for testing
//revive:disable:dot-imports
import (
	"context"
	"os"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8s "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/k8sclient"
	testhelpers "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/testing"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	kapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// recordingExec records plugin execution without running a real binary.
type recordingExec struct {
	invoked bool
}

func (e *recordingExec) ExecPlugin(ctx context.Context, pluginPath string, stdinData []byte, environ []string) ([]byte, error) {
	return []byte("{}"), nil
}

func (e *recordingExec) FindInPath(plugin string, paths []string) (string, error) {
	e.invoked = true
	return "/tmp/fake-cni-plugin", nil
}

func (e *recordingExec) Decode(jsonBytes []byte) (version.PluginInfo, error) {
	return nil, nil
}

var _ invoke.Exec = &recordingExec{}

var _ = Describe("Server", func() {
	cniConf := []byte(`{
	"binDir": "/var/lib/cni/bin",
	"clusterNetwork": "/host/run/multus/cni/net.d/10-ovn-kubernetes.conf",
	"cniVersion": "0.3.1",
	"daemonSocketDir": "/run/multus/socket",
	"globalNamespaces": "default,openshift-multus,openshift-sriov-network-operator",
	"logLevel": "verbose",
	"logToStderr": true,
	"name": "multus-cni-network",
	"namespaceIsolation": true,
	"type": "multus-shim"
}`)

	serverConf := []byte(`{
	"cniVersion": "0.4.0",
	"chrootDir": "/hostroot",
	"logToStderr": false,
	"logLevel": "debug",
	"binDir": "/foo/bar",
	"cniConfigDir": "/host/etc/cni/net.d",
	"multusConfigFile": "auto",
	"multusAutoconfigDir": "/host/run/multus/cni/net.d",
	"namespaceIsolation": false,
	"globalNamespaces": "other,namespace",
	"readinessindicatorfile": "/host/run/multus/cni/net.d/10-ovn-kubernetes.conf",
	"daemonSocketDir": "/somewhere/socket",
	"socketDir": "/host/run/multus/socket"
}`)

	Context("correctly overrides incoming CNI config with server config", func() {
		newConf, err := overrideCNIConfigWithServerConfig(cniConf, serverConf, false)
		Expect(err).ToNot(HaveOccurred())

		// All server options except readinessindicatorfile should exist
		// in the returned config
		Expect(newConf).To(MatchJSON(`{
	"clusterNetwork": "/host/run/multus/cni/net.d/10-ovn-kubernetes.conf",
	"name": "multus-cni-network",
	"type": "multus-shim",
	"cniVersion": "0.4.0",
	"chrootDir": "/hostroot",
	"logToStderr": false,
	"logLevel": "debug",
	"binDir": "/foo/bar",
	"cniConfigDir": "/host/etc/cni/net.d",
	"multusConfigFile": "auto",
	"multusAutoconfigDir": "/host/run/multus/cni/net.d",
	"namespaceIsolation": false,
	"globalNamespaces": "other,namespace",
	"readinessindicatorfile": "/host/run/multus/cni/net.d/10-ovn-kubernetes.conf",
	"daemonSocketDir": "/somewhere/socket",
	"socketDir": "/host/run/multus/socket"
}`))
	})

	Context("correctly overrides incoming CNI config with server config and ignores readinessindicatorfile", func() {
		newConf, err := overrideCNIConfigWithServerConfig(cniConf, serverConf, true)
		Expect(err).ToNot(HaveOccurred())

		// All server options except readinessindicatorfile should exist
		// in the returned config
		Expect(newConf).To(MatchJSON(`{
	"clusterNetwork": "/host/run/multus/cni/net.d/10-ovn-kubernetes.conf",
	"name": "multus-cni-network",
	"type": "multus-shim",
	"cniVersion": "0.4.0",
	"chrootDir": "/hostroot",
	"logToStderr": false,
	"logLevel": "debug",
	"binDir": "/foo/bar",
	"cniConfigDir": "/host/etc/cni/net.d",
	"multusConfigFile": "auto",
	"multusAutoconfigDir": "/host/run/multus/cni/net.d",
	"namespaceIsolation": false,
	"globalNamespaces": "other,namespace",
	"daemonSocketDir": "/somewhere/socket",
	"socketDir": "/host/run/multus/socket"
}`))
	})

	It("recovers a missing Pod UID from the informer without an API read", func() {
		pod := &kapi.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "workers", UID: "latest-uid"}}
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &kapi.Pod{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		Expect(informer.GetStore().Add(pod)).To(Succeed())
		apiClient := fake.NewSimpleClientset()
		client := &k8s.ClientInfo{Client: apiClient, PodInformer: informer}
		args, err := kubernetesRuntimeArgs(map[string]string{
			"CNI_ARGS": "K8S_POD_NAME=workload;K8S_POD_NAMESPACE=workers",
		}, client)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(args.K8S_POD_UID)).To(Equal("latest-uid"))
		Expect(apiClient.Actions()).To(BeEmpty())
	})

	It("cleans up delegate DEL using the cached Pod without requiring a live API read", func() {
		// A cached DRA Pod: the refresh eligibility gate would trigger on ADD.
		cachedPod := testhelpers.NewFakePod("workload", "net1", "")
		cachedPod.Spec.ResourceClaims = []kapi.PodResourceClaim{{Name: "devices"}}
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &kapi.Pod{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		Expect(informer.GetStore().Add(cachedPod)).To(Succeed())

		// Any live Pod read must fail loudly: delegate DEL must never do one.
		apiClient := fake.NewSimpleClientset()
		apiClient.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			Fail("delegate DEL must not read the Pod from the API")
			return true, nil, nil
		})
		client := &k8s.ClientInfo{Client: apiClient, PodInformer: informer}

		fexec := &recordingExec{}
		s := &Server{kubeclient: client, exec: fexec}

		args, err := kubernetesRuntimeArgs(map[string]string{
			"CNI_ARGS": "K8S_POD_NAME=workload;K8S_POD_NAMESPACE=test;K8S_POD_UID=" + string(cachedPod.UID),
		}, client)
		Expect(err).NotTo(HaveOccurred())

		tmpDir, err := os.MkdirTemp("", "delegate-del-test")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, tmpDir)
		multusConfig := &types.NetConf{
			NetConf: cnitypes.NetConf{CNIVersion: "0.3.1", Name: "multus", Type: "multus"},
			BinDir:  tmpDir,
			CNIDir:  tmpDir,
		}
		cmdArgs := &skel.CmdArgs{
			ContainerID: "ctr",
			Netns:       "/proc/self/ns/net",
			IfName:      "net1",
			StdinData:   []byte(`{"cniVersion":"0.3.1","name":"secondary","type":"bridge"}`),
		}

		Expect(s.cmdDelegateDel(cmdArgs, args, multusConfig)).To(Succeed())
		Expect(fexec.invoked).To(BeTrue(), "delegate DEL must reach the plugin despite the API being unreachable")
		Expect(apiClient.Actions()).To(BeEmpty(), "no live API read may back delegate DEL")
	})

	It("cleans up delegate DEL when the informer has no Pod", func() {
		// The informer store stays empty; the Pod exists only in the API.
		informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &kapi.Pod{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		apiClient := fake.NewSimpleClientset(testhelpers.NewFakePod("workload", "net1", ""))
		client := &k8s.ClientInfo{Client: apiClient, PodInformer: informer}

		fexec := &recordingExec{}
		s := &Server{kubeclient: client, exec: fexec}

		args, err := kubernetesRuntimeArgs(map[string]string{
			"CNI_ARGS": "K8S_POD_NAME=workload;K8S_POD_NAMESPACE=test;K8S_POD_UID=testUID",
		}, client)
		Expect(err).NotTo(HaveOccurred())

		tmpDir, err := os.MkdirTemp("", "delegate-del-test")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, tmpDir)
		multusConfig := &types.NetConf{
			NetConf: cnitypes.NetConf{CNIVersion: "0.3.1", Name: "multus", Type: "multus"},
			BinDir:  tmpDir,
			CNIDir:  tmpDir,
		}
		cmdArgs := &skel.CmdArgs{
			ContainerID: "ctr",
			Netns:       "/proc/self/ns/net",
			IfName:      "net1",
			StdinData:   []byte(`{"cniVersion":"0.3.1","name":"secondary","type":"bridge"}`),
		}

		Expect(s.cmdDelegateDel(cmdArgs, args, multusConfig)).To(Succeed())
		Expect(fexec.invoked).To(BeTrue(), "delegate DEL must reach the plugin when the informer misses the Pod")
		Expect(apiClient.Actions()).To(BeEmpty(), "cleanup must not require the Pod object")
	})
})
