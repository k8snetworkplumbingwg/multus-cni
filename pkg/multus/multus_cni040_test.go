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

package multus

// disable dot-imports only for testing
//revive:disable:dot-imports
import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"

	"github.com/containernetworking/cni/libcni"
	"github.com/containernetworking/cni/pkg/skel"
	cni040 "github.com/containernetworking/cni/pkg/types/040"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/vishvananda/netlink"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	testhelpers "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/testing"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type deviceInfoResourceClientFunc func(*v1.Pod) (map[string]*types.ResourceInfo, error)

func (f deviceInfoResourceClientFunc) GetPodResourceMap(pod *v1.Pod) (map[string]*types.ResourceInfo, error) {
	return f(pod)
}

var _ = Describe("multus operations cniVersion 0.3.1 config", func() {
	var testNS ns.NetNS
	var tmpDir string
	resultCNIVersion := "0.4.0"
	configPath := "/tmp/foo.multus.conf"

	BeforeEach(func() {
		// Create a new NetNS so we don't modify the host
		var err error
		testNS, err = testutils.NewNS()
		Expect(err).NotTo(HaveOccurred())
		os.Setenv("CNI_NETNS", testNS.Path())
		os.Setenv("CNI_PATH", "/some/path")

		tmpDir, err = os.MkdirTemp("", "multus_tmp")
		Expect(err).NotTo(HaveOccurred())

		// Touch the default network file.
		os.OpenFile(configPath, os.O_RDONLY|os.O_CREATE, 0755)

	})

	AfterEach(func() {
		// Cleanup default network file.
		if _, errStat := os.Stat(configPath); errStat == nil {
			errRemove := os.Remove(configPath)
			Expect(errRemove).NotTo(HaveOccurred())
		}

		Expect(testNS.Close()).To(Succeed())
		os.Unsetenv("CNI_PATH")
		os.Unsetenv("CNI_ARGS")
		err := os.RemoveAll(tmpDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes delegates", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "0.3.1",
	        "type": "other-plugin"
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.3.1",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			}},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni040.Result{
			CNIVersion: "0.3.1",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			}},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.3.1",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		result, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())

		err = CmdDel(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("executes delegates with runtimeConfigs", func() {
		podNet := `[{"name":"net1",
                             "mac": "c2:11:22:33:44:66",
                             "ips": [ "10.0.0.1" ],
                             "bandwidth": {
				     "ingressRate": 2048,
				     "ingressBurst": 1600,
				     "egressRate": 4096,
				     "egressBurst": 1600
			     },
			     "portMappings": [
			     {
				     "hostPort": 8080, "containerPort": 80, "protocol": "tcp"
			     },
			     {
				     "hostPort": 8000, "containerPort": 8001, "protocol": "udp"
			     }]
		     }
	]`
		fakePod := testhelpers.NewFakePod("testpod", podNet, "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"capabilities": {"mac": true, "ips": true, "bandwidth": true, "portMappings": true},
		"cniVersion": "0.3.1"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		expectedNet1 := `{
		"name": "net1",
		"type": "mynet",
		"capabilities": {
			"mac": true,
			"ips": true,
			"bandwidth": true,
			"portMappings": true
		},
		"runtimeConfig": {
			"ips": [ "10.0.0.1" ],
			"mac": "c2:11:22:33:44:66",
			"bandwidth": {
				"ingressRate": 2048,
				"ingressBurst": 1600,
				"egressRate": 4096,
				"egressBurst": 1600
			},
			"portMappings": [
			{
				"hostPort": 8080,
				"containerPort": 80,
				"protocol": "tcp"
			},
			{
				"hostPort": 8000,
				"containerPort": 8001,
				"protocol": "udp"
			}]
		},
		"cniVersion": "0.3.1"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", expectedNet1, &cni040.Result{
			CNIVersion: "0.3.1",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())
	})

	It("executes delegates (plugin without interface)", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "0.3.1",
	        "type": "other-plugin"
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.3.1",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			}},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		// other1 just returns empty result
		expectedResult2 := &cni040.Result{
			CNIVersion: "0.3.1",
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.3.1",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		result, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())

		err = CmdDel(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("fails when pod UID is provided and does not match Kube API pod UID", func() {
		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"capabilities": {"mac": true, "ips": true, "bandwidth": true, "portMappings": true},
		"cniVersion": "0.3.1"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=foobar", fakePod.Name, fakePod.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    }]
	}`),
		}

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		_, err = CmdAdd(args, newFakeExec(), clientInfo)
		Expect(err.Error()).To(ContainSubstring("expected pod UID \"foobar\" but got %q from Kube API", fakePod.UID))
	})

	It("executes delegates when runtime provides a matching pod UID", func() {
		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.3.1"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", fakePod.Name, fakePod.Namespace, fakePod.UID),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		expectedNet1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.3.1"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", expectedNet1, &cni040.Result{
			CNIVersion: "0.3.1",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())
	})

	It("executes delegate with pod UID when runtime provides a pod UID", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "")
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", fakePod.Name, fakePod.Namespace, fakePod.UID),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		expectedEnv := []string{
			fmt.Sprintf("CNI_ARGS=IgnoreUnknown=true;K8S_POD_NAMESPACE=%s;K8S_POD_NAME=%s;K8S_POD_INFRA_CONTAINER_ID=;K8S_POD_UID=%s", fakePod.Namespace, fakePod.Name, fakePod.UID),
			"CNI_COMMAND=ADD",
			"CNI_IFNAME=eth0",
		}
		fExec.addPlugin040(expectedEnv, "eth0", expectedConf1, expectedResult1, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())
	})

	It("executes delegate with an empty pod UID when runtime does not provide a pod UID", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "")
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.Name, fakePod.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.3.1",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.3.1",
	    "type": "weave-net"
	}`
		expectedEnv := []string{
			fmt.Sprintf("CNI_ARGS=IgnoreUnknown=true;K8S_POD_NAMESPACE=%s;K8S_POD_NAME=%s;K8S_POD_INFRA_CONTAINER_ID=;K8S_POD_UID=", fakePod.Namespace, fakePod.Name),
			"CNI_COMMAND=ADD",
			"CNI_IFNAME=eth0",
		}
		fExec.addPlugin040(expectedEnv, "eth0", expectedConf1, expectedResult1, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())
	})

	It("ensure delegates get portmap runtime config", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "delegates": [{
	        "cniVersion": "0.3.1",
	        "name": "mynet-confList",
			"plugins": [
				{
					"type": "firstPlugin",
	                "capabilities": {"portMappings": true}
	            }
			]
		}],
		"runtimeConfig": {
	        "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`),
		}

		fExec := newFakeExec()
		expectedConf1 := `{
	    "capabilities": {"portMappings": true},
		"name": "mynet-confList",
	    "cniVersion": "0.3.1",
	    "type": "firstPlugin",
	    "runtimeConfig": {
		    "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, nil, nil)
		_, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes confListDel without error", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "delegates": [{
	        "cniVersion": "0.3.1",
	        "name": "mynet-confList",
			"plugins": [
				{
					"type": "firstPlugin",
	                "capabilities": {"portMappings": true}
	            }
			]
		}],
		"runtimeConfig": {
	        "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`),
		}

		fExec := newFakeExec()
		expectedConf1 := `{
	    "capabilities": {"portMappings": true},
		"name": "mynet-confList",
	    "cniVersion": "0.3.1",
	    "type": "firstPlugin",
	    "runtimeConfig": {
		    "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, nil, nil)
		_, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		err = CmdDel(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("multus operations cniVersion 0.4.0 config", func() {
	var testNS ns.NetNS
	var tmpDir string
	resultCNIVersion := "0.4.0"
	configPath := "/tmp/foo.multus.conf"

	BeforeEach(func() {
		// Create a new NetNS so we don't modify the host
		var err error
		testNS, err = testutils.NewNS()
		Expect(err).NotTo(HaveOccurred())
		os.Setenv("CNI_NETNS", testNS.Path())
		os.Setenv("CNI_PATH", "/some/path")

		tmpDir, err = os.MkdirTemp("", "multus_tmp")
		Expect(err).NotTo(HaveOccurred())

		// Touch the default network file.
		os.OpenFile(configPath, os.O_RDONLY|os.O_CREATE, 0755)

	})

	AfterEach(func() {
		// Cleanup default network file.
		if _, errStat := os.Stat(configPath); errStat == nil {
			errRemove := os.Remove(configPath)
			Expect(errRemove).NotTo(HaveOccurred())
		}

		Expect(testNS.Close()).To(Succeed())
		os.Unsetenv("CNI_PATH")
		os.Unsetenv("CNI_ARGS")
		err := os.RemoveAll(tmpDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes delegates with CNI Check", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "0.4.0",
	        "type": "other-plugin"
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.4.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		result, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		err = CmdCheck(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())

		err = CmdDel(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("executes delegates given faulty namespace", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       "fsdadfad",
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "0.4.0",
	        "type": "other-plugin"
	    }]
	}`),
		}
		// Netns is given garbage value

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.4.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		_, err := CmdAdd(args, fExec, nil)
		Expect(err).To(MatchError("[//:weave1]: error adding container to network \"weave1\": DelegateAdd: cannot set \"weave-net\" interface name to \"eth0\": validateIfName: no net namespace fsdadfad found: failed to Statfs \"fsdadfad\": no such file or directory"))
	})

	It("returns the previous result using CmdCheck", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
		"plugins": [{
	        "type": "weave-net",
	        "cniVersion": "0.4.0",
		"name": "weave-net-name"
		}]
	    },{
	        "name": "other1",
	        "cniVersion": "0.4.0",
		"plugins": [{
	        "type": "other-plugin",
	        "cniVersion": "0.4.0",
		"name": "other-name"
		}]
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.4.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		result, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		err = CmdCheck(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())

		err = CmdDel(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("fails to load NetConf with bad json in CmdAdd/Del", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "0.4.0",
	        "type": "other-plugin"
	    }]
	`),
		}
		// Missing close bracket in StdinData

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.4.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin040(nil, "net1", expectedConf2, expectedResult2, nil)

		_, err := CmdAdd(args, fExec, nil)
		Expect(err).To(HaveOccurred())

		err = CmdDel(args, fExec, nil)
		Expect(err).To(HaveOccurred())
	})

	It("executes delegates and cleans up on failure", func() {
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "0.4.0",
	    "type": "other-plugin"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [%s,%s]
	}`, expectedConf1, expectedConf2)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		// This plugin invocation should fail
		err := fmt.Errorf("expected plugin failure")
		fExec.addPlugin040(nil, "net1", expectedConf2, nil, err)

		_, err = CmdAdd(args, fExec, nil)
		Expect(fExec.addIndex).To(Equal(2))
		Expect(fExec.delIndex).To(Equal(2))
		Expect(err).To(MatchError("[//:other1]: error adding container to network \"other1\": expected plugin failure"))
	})

	It("executes delegates and cleans up on failure with missing name field", func() {
		expectedConf1 := `{
		    "name": "weave1",
		    "cniVersion": "0.4.0",
		    "type": "weave-net"
		}`
		expectedConf2 := `{
		    "name": "",
		    "cniVersion": "0.4.0",
		    "type": "other-plugin"
		}`
		// took out the name in expectedConf2, expecting a new value to be filled in by CmdAdd

		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(fmt.Sprintf(`{
		    "name": "node-cni-network",
		    "type": "multus",
		    "readinessindicatorfile": "/tmp/foo.multus.conf",
		    "defaultnetworkwaitseconds": 3,
		    "delegates": [%s,%s]
		}`, expectedConf1, expectedConf2)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)

		// This plugin invocation should fail
		err := fmt.Errorf("missing network name")
		fExec.addPlugin040(nil, "net1", expectedConf2, nil, err)

		_, err = CmdAdd(args, fExec, nil)
		Expect(fExec.addIndex).To(Equal(1))
		Expect(fExec.delIndex).To(Equal(1))
		Expect(err).To(HaveOccurred())
	})

	It("executes delegates with runtimeConfigs", func() {
		podNet := `[{"name":"net1",
                             "mac": "c2:11:22:33:44:66",
                             "ips": [ "10.0.0.1" ],
                             "bandwidth": {
				     "ingressRate": 2048,
				     "ingressBurst": 1600,
				     "egressRate": 4096,
				     "egressBurst": 1600
			     },
			     "portMappings": [
			     {
				     "hostPort": 8080, "containerPort": 80, "protocol": "tcp"
			     },
			     {
				     "hostPort": 8000, "containerPort": 8001, "protocol": "udp"
			     }]
		     }
	]`
		fakePod := testhelpers.NewFakePod("testpod", podNet, "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"capabilities": {"mac": true, "ips": true, "bandwidth": true, "portMappings": true},
		"cniVersion": "0.4.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		expectedNet1 := `{
		"name": "net1",
		"type": "mynet",
		"capabilities": {
			"mac": true,
			"ips": true,
			"bandwidth": true,
			"portMappings": true
		},
		"runtimeConfig": {
			"ips": [ "10.0.0.1" ],
			"mac": "c2:11:22:33:44:66",
			"bandwidth": {
				"ingressRate": 2048,
				"ingressBurst": 1600,
				"egressRate": 4096,
				"egressBurst": 1600
			},
			"portMappings": [
			{
				"hostPort": 8080,
				"containerPort": 80,
				"protocol": "tcp"
			},
			{
				"hostPort": 8000,
				"containerPort": 8001,
				"protocol": "udp"
			}]
		},
		"cniVersion": "0.4.0"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", expectedNet1, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		r := result.(*cni040.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())

	})

	It("executes delegates and kubernetes networks", func() {
		fakePod := testhelpers.NewFakePod("testpod", "net1,net2", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.4.0"
	}`
		net2 := `{
		"name": "net2",
		"type": "mynet2",
		"cniVersion": "0.4.0"
	}`
		net3 := `{
		"name": "net3",
		"type": "mynet3",
		"cniVersion": "0.4.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", net1, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)
		fExec.addPlugin040(nil, "net2", net2, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.4/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.Client.CoreV1().Pods(fakePod.ObjectMeta.Namespace).Create(
			context.TODO(), fakePod, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())
		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net2", net2))
		Expect(err).NotTo(HaveOccurred())
		// net3 is not used; make sure it's not accessed
		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net3", net3))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())
	})

	It("executes kubernetes networks and delete it after pod removal", func() {
		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.4.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", net1, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())

		_, err = clientInfo.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		// set fKubeClient to nil to emulate no pod info
		err = clientInfo.DeletePod(fakePod.ObjectMeta.Namespace, fakePod.ObjectMeta.Name)
		Expect(err).NotTo(HaveOccurred())
		err = CmdDel(args, fExec, clientInfo)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("ensure delegates get portmap runtime config", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "delegates": [{
	        "cniVersion": "0.4.0",
	        "name": "mynet-confList",
			"plugins": [
				{
					"type": "firstPlugin",
	                "capabilities": {"portMappings": true}
	            }
			]
		}],
		"runtimeConfig": {
	        "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`),
		}

		fExec := newFakeExec()
		expectedConf1 := `{
	    "capabilities": {"portMappings": true},
		"name": "mynet-confList",
	    "cniVersion": "0.4.0",
	    "type": "firstPlugin",
	    "runtimeConfig": {
		    "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, nil, nil)
		_, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes clusterNetwork delegate", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "kube-system/net1")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.4.0"
	}`
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "defaultNetworks": [],
	    "clusterNetwork": "net1",
	    "delegates": []
	}`),
		}

		fExec := newFakeExec()
		fExec.addPlugin040(nil, "eth0", net1, expectedResult1, nil)

		fKubeClient := NewFakeClientInfo()
		fKubeClient.AddPod(fakePod)
		_, err := fKubeClient.AddNetAttachDef(testhelpers.NewFakeNetAttachDef("kube-system", "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("Verify the cache is created in dataDir", func() {
		tmpCNIDir := tmpDir + "/cniData"
		err := os.Mkdir(tmpCNIDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.4.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "cniDir": "%s",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    }]
	}`, tmpCNIDir)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", net1, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		fKubeClient := NewFakeClientInfo()
		fKubeClient.AddPod(fakePod)
		_, err = fKubeClient.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())
		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		By("Verify cache file existence")
		cacheFilePath := fmt.Sprintf("%s/%s", tmpCNIDir, "123456789")
		_, err = os.Stat(cacheFilePath)
		Expect(err).NotTo(HaveOccurred())

		By("Delete and check net count is not incremented")
		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	DescribeTable("preserves ADD device IDs on DEL", func(removeScratch, removeOverride, failLookup bool) {
		pod := testhelpers.NewFakePod("testpod", "secondary", "override@uplink0")
		client := NewFakeClientInfo()
		_, err := client.AddPod(pod)
		Expect(err).NotTo(HaveOccurred())

		// Each discovery starts at VF zero, including on an uncached DEL.
		devices := []string{"0000:01:00.1", "0000:01:00.2", "0000:01:00.3"}
		lookups := 0
		client.GetResourceClient = func() (types.ResourceClient, error) {
			return deviceInfoResourceClientFunc(func(*v1.Pod) (map[string]*types.ResourceInfo, error) {
				lookups++
				return map[string]*types.ResourceInfo{"intel.com/sriov": {DeviceIDs: devices}}, nil
			}), nil
		}
		fExec := newFakeExec()
		for i, name := range []string{"override", "automatic", "secondary", "cluster"} {
			fields := fmt.Sprintf(`"name":%q,"type":"host-device","cniVersion":"0.4.0","capabilities":{"deviceID":true}`, name)
			_, err := client.AddNetAttachDef(testhelpers.NewFakeNetAttachDefAnnotation(pod.Namespace, name, "{"+fields+"}"))
			Expect(err).NotTo(HaveOccurred())
			if name == "cluster" {
				continue
			}
			// The fake executor checks the same selectors on ADD and DEL.
			expected := fmt.Sprintf(`{%s,"deviceID":%[2]q,"pciBusID":%[2]q,"runtimeConfig":{"deviceID":%[2]q}}`, fields, devices[i])
			fExec.addPlugin040(nil, []string{"uplink0", "net1", "net2"}[i], expected, &cni040.Result{CNIVersion: "0.4.0"}, nil)
		}
		// Device-info paths include the container ID and may be shared with other tests.
		args := &skel.CmdArgs{
			ContainerID: filepath.Base(tmpDir), Netns: testNS.Path(), IfName: "eth0",
			Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", pod.Name, pod.Namespace),
			StdinData: []byte(fmt.Sprintf(`{"name":"multus","type":"multus","cniVersion":"0.4.0",
				"clusterNetwork":"cluster","defaultNetworks":["automatic"],"runtimeConfig":{"deviceID":%q},
				"multusNamespace":%q,"cniDir":%q,"confDir":%q}`, devices[1], pod.Namespace, tmpDir, tmpDir)),
		}
		_, err = CmdAdd(args, fExec, client)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(3))
		Expect(lookups).To(Equal(1))
		if removeScratch {
			Expect(os.Remove(filepath.Join(tmpDir, args.ContainerID))).To(Succeed())
		}
		if removeOverride {
			Expect(client.NetClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(pod.Namespace).
				Delete(context.TODO(), "override", metav1.DeleteOptions{})).To(Succeed())
		}
		if failLookup {
			getClient := client.GetResourceClient
			client.GetResourceClient = func() (types.ResourceClient, error) { return nil, fmt.Errorf("kubelet unavailable") }
			Expect(CmdDel(args, fExec, client)).To(MatchError(ContainSubstring("kubelet unavailable")))
			Expect(fExec.delIndex).To(BeZero(), "never send a substitute network to DEL on lookup failure")
			client.GetResourceClient = getClient
			// Simulate an upgrade where the configured default now gets VF1 instead of VF2.
			devices = []string{devices[2], devices[0], devices[1]}
		}
		if removeOverride || failLookup {
			// The other interfaces succeed and libcni removes their ADD records.
			fExec.plugins["uplink0"].err = fmt.Errorf("temporary DEL failure")
			Expect(CmdDel(args, fExec, client)).To(MatchError(ContainSubstring("temporary DEL failure")))
			Expect(fExec.delIndex).To(Equal(3))
			if failLookup {
				Expect(lookups).To(Equal(2), "share one fresh device map across all DEL delegates")
			}
			fExec.plugins["uplink0"].err = nil
			fExec.delIndex = 0
			Expect(CmdDel(args, fExec, client)).To(Succeed())
			Expect(fExec.delIndex).To(Equal(1), "retry only the failed device interface")
			if removeOverride {
				Expect(CmdDel(args, fExec, client)).To(Succeed())
				Expect(fExec.delIndex).To(Equal(1), "a completed DEL must not need a device selector")
				Expect(lookups).To(Equal(1), "do not reallocate the missing override's VF")
			}
			return
		}
		if removeScratch {
			// Exercise allocation order even when libcni cannot supply the ADD config.
			Expect(os.RemoveAll(filepath.Join(tmpDir, "results"))).To(Succeed())
			// The fake ADD never created the links that DEL would find.
			for _, name := range []string{"uplink0", "net1", "net2"} {
				Expect(testNS.Do(func(ns.NetNS) error {
					return netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}})
				})).To(Succeed())
			}
		}
		Expect(CmdDel(args, fExec, client)).To(Succeed())
		Expect(fExec.delIndex).To(Equal(fExec.addIndex))
		if removeScratch {
			Expect(lookups).To(Equal(2), "share one fresh device map across all DEL delegates")
		} else {
			Expect(lookups).To(Equal(1), "do not reallocate cached devices")
		}
	},
		Entry("from scratch", false, false, false),
		Entry("when reconstructing the override, configured default and secondary", true, false, false),
		Entry("on partial and repeated DEL when the override NAD disappeared", true, true, false),
		Entry("on partial DEL when the override remains and rediscovery changes device order", true, false, true),
	)

	DescribeTable("handles failed device discovery on DEL after a bridge override", func(missingNAD string, removeRecords bool) {
		pod := testhelpers.NewFakePod("testpod", "secondary,later", "override")
		client := NewFakeClientInfo()
		_, err := client.AddPod(pod)
		Expect(err).NotTo(HaveOccurred())
		const bridge = `{"name":"override","type":"bridge","cniVersion":"0.4.0"}`
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef(pod.Namespace, "override", bridge))
		Expect(err).NotTo(HaveOccurred())
		const later = `{"name":"later","type":"bridge","cniVersion":"0.4.0"}`
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef(pod.Namespace, "later", later))
		Expect(err).NotTo(HaveOccurred())
		for _, name := range []string{"cluster", "secondary"} {
			config := fmt.Sprintf(`{"name":%q,"type":"host-device","cniVersion":"0.4.0"}`, name)
			_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDefAnnotation(pod.Namespace, name, config))
			Expect(err).NotTo(HaveOccurred())
		}
		client.GetResourceClient = func() (types.ResourceClient, error) {
			return deviceInfoResourceClientFunc(func(*v1.Pod) (map[string]*types.ResourceInfo, error) {
				return map[string]*types.ResourceInfo{"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1"}}}, nil
			}), nil
		}
		args := &skel.CmdArgs{
			ContainerID: filepath.Base(tmpDir), Netns: testNS.Path(), IfName: "eth0",
			Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", pod.Name, pod.Namespace),
			StdinData: []byte(fmt.Sprintf(`{"name":"multus","type":"multus","cniVersion":"0.4.0",
				"clusterNetwork":"cluster","multusNamespace":%q,"cniDir":%q,"confDir":%q}`, pod.Namespace, tmpDir, tmpDir)),
		}
		fExec := newFakeExec()
		result := &cni040.Result{CNIVersion: "0.4.0"}
		fExec.addPlugin040(nil, "eth0", bridge, result, nil)
		fExec.addPlugin040(nil, "net1", `{"name":"secondary","type":"host-device","cniVersion":"0.4.0",
			"deviceID":"0000:01:00.1","pciBusID":"0000:01:00.1"}`, result, nil)
		fExec.addPlugin040(nil, "net2", later, result, nil)
		_, err = CmdAdd(args, fExec, client)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Remove(filepath.Join(tmpDir, args.ContainerID))).To(Succeed())

		getClient := client.GetResourceClient
		client.GetResourceClient = func() (types.ResourceClient, error) { return nil, fmt.Errorf("kubelet unavailable") }
		if removeRecords {
			Expect(os.RemoveAll(filepath.Join(tmpDir, "results"))).To(Succeed())
			Expect(CmdDel(args, fExec, client)).To(MatchError(ContainSubstring("kubelet unavailable")))
			Expect(fExec.delIndex).To(Equal(1), "DEL must still run for the loaded bridge override")
			return
		}
		if missingNAD != "" {
			Expect(client.NetClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(pod.Namespace).
				Delete(context.TODO(), missingNAD, metav1.DeleteOptions{})).To(Succeed())
		}
		delErr := CmdDel(args, fExec, client)
		remaining, err := cachedAttachmentsByInterface(tmpDir, args.ContainerID)
		Expect(err).NotTo(HaveOccurred())
		if missingNAD != "" {
			Expect(delErr).To(MatchError(ContainSubstring("cannot find a network-attachment-definition (" + missingNAD + ")")))
			if missingNAD == "secondary" {
				Expect(delErr).To(MatchError(ContainSubstring("kubelet unavailable")))
			}
			Expect(fExec.delIndex).To(Equal(1))
			Expect(remaining).NotTo(HaveKey("eth0"), "DEL must still remove the loaded override")
			lookups := 0
			client.GetResourceClient = func() (types.ResourceClient, error) {
				lookups++
				return getClient()
			}
			Expect(CmdDel(args, fExec, client)).To(Succeed(), "a missing NAD alone must not force a retry")
			Expect(lookups).To(Equal(1), "check discovery once, regardless of the missing NAD's position")
			return
		}
		Expect(delErr).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(3), "DEL must include the secondary with its original VF")
		Expect(remaining).To(BeEmpty(), "no ADD record should survive a successful DEL")
	},
		Entry("uses the secondary ADD record", "", false),
		Entry("preserves the retry when no ADD records survive", "", true),
		Entry("deletes the override before reporting a missing secondary NAD", "later", false),
		Entry("preserves the retry when the first NAD is missing before discovery", "secondary", false),
	)

	It("allows repeated DEL after a device collision rejected ADD", func() {
		pod := testhelpers.NewFakePod("testpod", "secondary,child", "override")
		client := NewFakeClientInfo()
		_, err := client.AddPod(pod)
		Expect(err).NotTo(HaveOccurred())
		client.GetResourceClient = func() (types.ResourceClient, error) {
			return deviceInfoResourceClientFunc(func(*v1.Pod) (map[string]*types.ResourceInfo, error) {
				return map[string]*types.ResourceInfo{"intel.com/sriov": {DeviceIDs: []string{"0000:01:00.1", "0000:01:00.2"}}}, nil
			}), nil
		}
		for _, name := range []string{"cluster", "automatic"} {
			_, err := client.AddNetAttachDef(testhelpers.NewFakeNetAttachDefAnnotation(pod.Namespace, name,
				fmt.Sprintf(`{"name":%q,"type":"host-device","cniVersion":"0.4.0"}`, name)))
			Expect(err).NotTo(HaveOccurred())
		}
		const bridge = `{"name":"override","type":"bridge","cniVersion":"0.4.0"}`
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef(pod.Namespace, "override", bridge))
		Expect(err).NotTo(HaveOccurred())
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef(pod.Namespace, "secondary",
			`{"name":"secondary","type":"host-device","cniVersion":"0.4.0","pciBusID":"0000:01:00.1"}`))
		Expect(err).NotTo(HaveOccurred())
		const child = `{"name":"child","type":"vlan","cniVersion":"0.4.0","master":"eth0",
			"linkInContainer":true,"vlanId":54,"ipam":{"type":"host-local","subnet":"192.0.2.0/24"}}`
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef(pod.Namespace, "child", child))
		Expect(err).NotTo(HaveOccurred())
		args := &skel.CmdArgs{
			ContainerID: filepath.Base(tmpDir), Netns: testNS.Path(), IfName: "eth0",
			Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", pod.Name, pod.Namespace),
			StdinData: []byte(fmt.Sprintf(`{"name":"multus","type":"multus","cniVersion":"0.4.0",
				"clusterNetwork":"cluster","defaultNetworks":["automatic"],
				"multusNamespace":%q,"cniDir":%q,"confDir":%q}`, pod.Namespace, tmpDir, tmpDir)),
		}
		fExec := newFakeExec()
		fExec.addPlugin040(nil, "eth0", bridge, nil, nil)
		for _, name := range []string{"net1", "net2"} {
			fExec.addPlugin040(nil, name, "", nil, fmt.Errorf("host-device cannot move missing link %s", name))
		}
		fExec.addPlugin040(nil, "net3", child, nil, nil)
		fExec.plugins["net3"].expectedBinary = "host-local"
		_, err = CmdAdd(args, fExec, client)
		Expect(err).To(MatchError(ContainSubstring("already allocated")))
		Expect(fExec.addIndex).To(BeZero())

		// The override loaded, but ADD never created eth0 or the VLAN at net3.
		link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "net3"}}
		Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkAdd(link) })).To(Succeed())
		defer func() {
			Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkDel(link) })).To(Succeed())
		}()
		for range 2 {
			fExec.delIndex = 0
			Expect(CmdDel(args, fExec, client)).To(Succeed())
			Expect(fExec.delIndex).To(Equal(2), "only the bridge and VLAN IPAM should run")
		}
	})

	DescribeTable("cleans up an uncached host-device link", func(chained, withIPAM bool, deviceID, staticSelector string) {
		const network = `"name":"named","cniVersion":"0.4.0"`
		fields := `"type":"host-device","device":"eth1"`
		resourceName, sibling := "vendor/vf", ""
		if staticSelector != "" {
			// The unannotated host-device still needs cleanup after VLAN filtering.
			resourceName = ""
			fields = `"type":"host-device",` + staticSelector
			sibling = `,{"type":"vlan","master":"eth1","vlanId":54}`
		}
		if withIPAM {
			fields += `,"ipam":{"type":"host-local","subnet":"192.0.2.0/24"}`
		}
		expectedFields := fields
		if resourceName != "" {
			fields += `,"capabilities":{"deviceID":true,"ips":true}`
			expectedFields += `,"capabilities":{"ips":true}`
		}
		if withIPAM && resourceName != "" {
			// ADD's allocation masked the stale selectors, but DEL still needs IPAM.
			expectedFields += `,"runtimeConfig":{"other":"keep"}`
			fields += `,"pciBusID":"0000:99:00.1","runtimeConfig":{"deviceID":"stale","other":"keep"}`
		}
		config := `{` + network + `,` + fields + `}`
		if chained {
			config = `{` + network + `,"plugins":[{` + fields + `}` + sibling + `]}`
		}
		cniArgs := map[string]interface{}{"example": "value"}
		net := &types.NetworkSelectionElement{InterfaceRequest: "net1", CNIArgs: &cniArgs}
		delegate, err := types.LoadDelegateNetConf([]byte(config), net, deviceID, resourceName)
		Expect(err).NotTo(HaveOccurred())
		delegate.ResourceName, delegate.DeviceAllocated = resourceName, deviceID != ""
		conf := types.GetDefaultNetConf()
		conf.CNIDir, conf.Delegates = tmpDir, []*types.DelegateNetConf{delegate}
		args := &skel.CmdArgs{ContainerID: "retry", Netns: testNS.Path()}
		fExec := newFakeExec()
		// A newly assigned PCI address could point at a VFIO device and suppress link removal.
		expected := `{` + network + `,` + expectedFields + `,"args":{"cni":{"example":"value"}}}`
		fExec.addPlugin040([]string{"CNI_CONTAINERID=retry"}, "net1", expected, nil, nil)
		fExec.plugins["net1"].expectedBinary = "host-device"
		fallback := delFallback{overrideFailed: resourceName == "", byInterface: map[string]*libcni.NetworkAttachment{}}
		if !fallback.overrideFailed {
			// A sibling's ADD record survives the first DEL.
			fallback.byInterface["eth0"] = &libcni.NetworkAttachment{}
		}
		link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "net1"}}
		Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkAdd(link) })).To(Succeed())
		Expect(delPlugins(fExec, nil, args, &types.K8sArgs{}, conf, 0, fallback)).To(Succeed())
		Expect(fExec.delIndex).To(Equal(1))

		// The fake executor doesn't move the link back like host-device does.
		Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkDel(link) })).To(Succeed())
		fExec.delIndex = 0
		if !withIPAM {
			Expect(delPlugins(fExec, nil, args, &types.K8sArgs{}, conf, 0, fallback)).To(Succeed())
			Expect(fExec.delIndex).To(BeZero())
			return
		}

		// The link may have disappeared before its address was released.
		fExec.plugins["net1"].expectedBinary = "host-local"
		fExec.plugins["net1"].err = fmt.Errorf("IPAM unavailable")
		Expect(delPlugins(fExec, nil, args, &types.K8sArgs{}, conf, 0, fallback)).To(MatchError(ContainSubstring("IPAM unavailable")))
		fExec.plugins["net1"].err = nil
		fExec.delIndex = 0
		Expect(delPlugins(fExec, nil, args, &types.K8sArgs{}, conf, 0, fallback)).To(Succeed())
		Expect(fExec.delIndex).To(Equal(1))
	},
		Entry("without using a rediscovered VF", false, false, "0000:01:00.1", ""),
		Entry("with IPAM and no VF allocation", false, true, "", ""),
		Entry("with IPAM and a rediscovered VF in a conflist", true, true, "0000:01:00.1", ""),
		Entry("with a named device in an unannotated chain", true, true, "", `"device":"eth1"`),
		Entry("with a PCI device in an unannotated chain", true, true, "", `"pciBusID":"0000:01:00.1"`),
		Entry("with an unannotated PCI device and no IPAM", false, false, "", `"pciBusID":"0000:01:00.1"`),
	)

	DescribeTable("handles default network errors when reconstructing delegates without a cache", func(clusterNetwork, override, masterIf, expectedError string, wantDeleted int) {
		pod := testhelpers.NewFakePod("testpod", "kube-system/secondary,kube-system/no-ipam,kube-system/chain,kube-system/child", override)
		client := NewFakeClientInfo()
		_, err := client.AddPod(pod)
		Expect(err).NotTo(HaveOccurred(), "create the pod with default-network annotation %q", override)

		fExec := newFakeExec()
		// A resource annotation alone does not mean DEL needs an allocated VF.
		for i, net := range []struct {
			name, fields string
			skipDEL      bool
		}{
			{"automatic", `"type":"host-device"`, true},
			{"bridge", `"type":"bridge"`, false},
			{"macvlan", `"type":"macvlan","master":"eth1"`, false},
			{"ipvlan", `"type":"ipvlan","master":"eth1"`, false},
			{"vlan", `"type":"vlan","master":"eth1","vlanId":51,"ipam":{"type":"host-local","subnet":"192.0.2.0/24"}`, false},
			{"named", `"type":"host-device","device":"eth1"`, true},
			{"mac", `"type":"host-device","hwaddr":"02:00:00:00:00:01"`, true},
			{"path", `"type":"host-device","kernelpath":"/sys/devices/pci0000:00/0000:00:01.0"`, true},
			{"secondary", `"type":"host-device"`, true},
			{"no-ipam", `"type":"vlan","master":"eth1","vlanId":52`, true},
			{"chain", `"plugins":[{"type":"bridge"},{"type":"vlan","master":"eth1","vlanId":53}]`, false},
			{"child", `"type":"vlan","master":"eth0","linkInContainer":true,"vlanId":54,"ipam":{"type":"host-local","subnet":"192.0.2.0/24"}`, false},
		} {
			config := fmt.Sprintf(`{"name":%q,"cniVersion":"0.4.0",%s}`, net.name, net.fields)
			nad := testhelpers.NewFakeNetAttachDefAnnotation("kube-system", net.name, config)
			if net.name == "chain" || net.name == "child" {
				nad.Annotations = nil
			}
			if net.name == "chain" {
				// The invalid VLAN must not prevent the bridge's DEL.
				config = `{"name":"chain","cniVersion":"0.4.0","type":"bridge"}`
			}
			_, err = client.AddNetAttachDef(nad)
			Expect(err).NotTo(HaveOccurred(), "create NAD %s", net.name)
			var delErr error
			if net.skipDEL {
				delErr = fmt.Errorf("unexpected DEL for %s without an ADD record", net.name)
				config = ""
			}
			ifName := fmt.Sprintf("net%d", i+1)
			fExec.addPlugin040(nil, ifName, config, nil, delErr)
			if net.name == "child" {
				// The name is occupied, but VLAN would fail looking up eth0 before IPAM.
				link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: ifName}}
				Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkAdd(link) })).To(Succeed())
				defer func() {
					Expect(testNS.Do(func(ns.NetNS) error { return netlink.LinkDel(link) })).To(Succeed())
				}()
			}
			if net.name == "child" || net.name == "vlan" {
				fExec.plugins[ifName].expectedBinary = "host-local"
			}
		}
		const cluster = `{"name":"cluster","type":"bridge","cniVersion":"0.4.0"}`
		_, err = client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef("kube-system", "cluster", cluster))
		Expect(err).NotTo(HaveOccurred())
		fExec.addPlugin040(nil, masterIf, cluster, &cni040.Result{CNIVersion: "0.4.0"}, nil)
		args := &skel.CmdArgs{
			ContainerID: "missing-override", Netns: testNS.Path(), IfName: "eth0",
			Args: fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", pod.Name, pod.Namespace),
			StdinData: []byte(fmt.Sprintf(`{"name":"multus","type":"multus","cniVersion":"0.4.0","clusterNetwork":%q,
				"defaultNetworks":["automatic","bridge","macvlan","ipvlan","vlan","named","mac","path"],
				"multusNamespace":"kube-system","cniDir":%q,"confDir":%q}`, clusterNetwork, tmpDir, tmpDir)),
		}

		_, err = CmdAdd(args, fExec, client)
		Expect(err).To(MatchError(ContainSubstring(expectedError)), "ADD must reject the invalid default network")
		Expect(fExec.addIndex).To(BeZero(), "ADD must fail before running delegates")
		err = CmdDel(args, fExec, client)
		if wantDeleted > 0 {
			Expect(err).NotTo(HaveOccurred(), "DEL must clean up the available configured networks")
		} else {
			Expect(err).To(MatchError(ContainSubstring(expectedError)), "DEL must report the missing cluster network")
		}
		Expect(fExec.delIndex).To(Equal(wantDeleted), "DEL must invoke only reconstructed delegates")
	},
		Entry("skips host-device when the missing override prevented ADD", "cluster", "missing@uplink0", "uplink0", "cannot find a network-attachment-definition (missing)", 7),
		Entry("rejects an empty override list and deletes independent networks", "cluster", "[]", "eth0", "no default network is specified", 7),
		Entry("fails DEL when the configured cluster network is missing", "absent", "missing", "eth0", "failed to get clusterNetwork absent", 0),
	)

	It("Delete pod without cache", func() {
		tmpCNIDir := tmpDir + "/cniData"
		err := os.Mkdir(tmpCNIDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "0.4.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "cniDir": "%s",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "0.4.0",
	        "type": "weave-net"
	    }]
	}`, tmpCNIDir)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "0.4.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin040(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin040(nil, "net1", net1, &cni040.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni040.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)

		fKubeClient := NewFakeClientInfo()
		fKubeClient.AddPod(fakePod)
		_, err = fKubeClient.AddNetAttachDef(
			testhelpers.NewFakeNetAttachDef(fakePod.ObjectMeta.Namespace, "net1", net1))
		Expect(err).NotTo(HaveOccurred())
		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		By("Verify cache file existence")
		cacheFilePath := fmt.Sprintf("%s/%s", tmpCNIDir, "123456789")
		_, err = os.Stat(cacheFilePath)
		Expect(err).NotTo(HaveOccurred())

		err = os.Remove(cacheFilePath)
		Expect(err).NotTo(HaveOccurred())

		By("Delete and check pod/net count is incremented")
		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

})
