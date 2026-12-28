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
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	cni100 "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	k8s "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/k8sclient"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	testhelpers "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/testing"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kapi "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	informerfactory "k8s.io/client-go/informers"
	v1coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	restfake "k8s.io/client-go/rest/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	netdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	netdefclient "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned"
	netfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	netdefinformer "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/informers/externalversions"
	netdefinformerv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/informers/externalversions/k8s.cni.cncf.io/v1"
)

func newPodInformer(ctx context.Context, kclient kubernetes.Interface) cache.SharedIndexInformer {
	informerFactory := informerfactory.NewSharedInformerFactory(kclient, 0*time.Second)

	podInformer := informerFactory.InformerFor(&kapi.Pod{}, func(c kubernetes.Interface, resyncPeriod time.Duration) cache.SharedIndexInformer {
		return v1coreinformers.NewFilteredPodInformer(
			c,
			kapi.NamespaceAll,
			resyncPeriod,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
			nil)
	})

	informerFactory.Start(ctx.Done())

	// Note: Do NOT call WaitForCacheSync here with fake clients in K8s 1.34+.
	// WaitForCacheSync waits for bookmark events that fake clients don't send, causing 20s timeouts.
	// Fake clients also don't properly populate informer caches via LIST/WATCH operations.
	// Tests must manually populate informer caches using informer.GetStore().Add().

	return podInformer
}

func newNetDefInformer(ctx context.Context, client netdefclient.Interface) cache.SharedIndexInformer {
	informerFactory := netdefinformer.NewSharedInformerFactory(client, 0*time.Second)

	netdefInformer := informerFactory.InformerFor(&netdefv1.NetworkAttachmentDefinition{}, func(client netdefclient.Interface, resyncPeriod time.Duration) cache.SharedIndexInformer {
		return netdefinformerv1.NewNetworkAttachmentDefinitionInformer(
			client,
			kapi.NamespaceAll,
			resyncPeriod,
			cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	})

	informerFactory.Start(ctx.Done())

	// Note: Do NOT call WaitForCacheSync here with fake clients in K8s 1.34+.
	// WaitForCacheSync waits for bookmark events that fake clients don't send, causing 20s timeouts.
	// Fake clients also don't properly populate informer caches via LIST/WATCH operations.
	// Tests must manually populate informer caches using informer.GetStore().Add().

	return netdefInformer
}

var _ = Describe("multus operations cniVersion 1.0.0 config", func() {
	var testNS ns.NetNS
	var tmpDir string
	resultCNIVersion := "1.0.0"
	configPath := "/tmp/foo.multus.conf"
	var ctx context.Context
	var cancel context.CancelFunc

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

		ctx, cancel = context.WithCancel(context.TODO())
	})

	AfterEach(func() {
		cancel()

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
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "cniDir": %q,
	    "readinessindicatorfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "1.0.0",
	        "type": "other-plugin"
	    }]
	}`, tmpDir)),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni100.Result{
			CNIVersion: "0.4.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin100(nil, "net1", expectedConf2, expectedResult2, nil)

		result, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		err = CmdCheck(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.chkIndex).To(Equal(2))

		By("falling back to static delegates when the scratch cache is missing")
		path := filepath.Join(tmpDir, args.ContainerID)
		Expect(os.Rename(path, path+".bak")).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(4))
		Expect(os.Rename(path+".bak", path)).To(Succeed())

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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "1.0.0",
	        "type": "other-plugin"
	    }]
	}`),
		}
		// Netns is given garbage value

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin100(nil, "net1", expectedConf2, expectedResult2, nil)

		_, err := CmdAdd(args, fExec, nil)
		Expect(err).To(MatchError("[//:weave1]: error adding container to network \"weave1\": DelegateAdd: cannot set \"weave-net\" interface name to \"eth0\": validateIfName: no net namespace fsdadfad found: failed to Statfs \"fsdadfad\": no such file or directory"))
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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "1.0.0",
	        "type": "other-plugin"
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		// other1 just returns empty result
		expectedResult2 := &cni100.Result{
			CNIVersion: "0.4.0",
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin100(nil, "net1", expectedConf2, expectedResult2, nil)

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
	        "cniVersion": "1.0.0",
		"plugins": [{
	        "type": "weave-net",
	        "cniVersion": "1.0.0",
		"name": "weave-net-name"
		}]
	    },{
	        "name": "other1",
	        "cniVersion": "1.0.0",
		"plugins": [{
	        "type": "other-plugin",
	        "cniVersion": "1.0.0",
		"name": "other-name"
		}]
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin100(nil, "net1", expectedConf2, expectedResult2, nil)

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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    },{
	        "name": "other1",
	        "cniVersion": "1.0.0",
	        "type": "other-plugin"
	    }]
	`),
		}
		// Missing close bracket in StdinData

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		expectedResult2 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.5/24"),
			},
			},
		}
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
	    "type": "other-plugin"
	}`
		fExec.addPlugin100(nil, "net1", expectedConf2, expectedResult2, nil)

		_, err := CmdAdd(args, fExec, nil)
		Expect(err).To(HaveOccurred())

		err = CmdDel(args, fExec, nil)
		Expect(err).To(HaveOccurred())
	})

	It("executes delegates and cleans up on failure", func() {
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		expectedConf2 := `{
	    "name": "other1",
	    "cniVersion": "1.0.0",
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
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		// This plugin invocation should fail
		err := fmt.Errorf("expected plugin failure")
		fExec.addPlugin100(nil, "net1", expectedConf2, nil, err)

		_, err = CmdAdd(args, fExec, nil)
		Expect(fExec.addIndex).To(Equal(2))
		Expect(fExec.delIndex).To(Equal(2))
		Expect(err).To(MatchError("[//:other1]: error adding container to network \"other1\": expected plugin failure"))
	})

	It("executes delegates and cleans up on failure with missing name field", func() {
		expectedConf1 := `{
		    "name": "weave1",
		    "cniVersion": "1.0.0",
		    "type": "weave-net"
		}`
		expectedConf2 := `{
		    "name": "",
		    "cniVersion": "1.0.0",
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
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)

		// This plugin invocation should fail
		err := fmt.Errorf("missing network name")
		fExec.addPlugin100(nil, "net1", expectedConf2, nil, err)

		_, err = CmdAdd(args, fExec, nil)
		Expect(fExec.addIndex).To(Equal(1))
		Expect(fExec.delIndex).To(Equal(1))
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("executes delegates with runtimeConfigs", func(conflist, capabilities bool) {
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
		"cniVersion": "1.0.0"
	}`
		if !capabilities {
			net1 = `{"name":"net1","type":"mynet","cniVersion":"1.0.0"}`
		}
		if conflist {
			net1 = fmt.Sprintf(`{"name":"net1","cniVersion":"1.0.0","plugins":[%s]}`, net1)
		}
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "cniVersion": "1.0.0",
	    "cniDir": %q,
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    }]
	}`, tmpDir)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: resultCNIVersion,
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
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
		"cniVersion": "1.0.0"
	}`
		if !capabilities {
			expectedNet1 = net1
		}
		expectedEnv := []string{
			fmt.Sprintf("CNI_ARGS=IgnoreUnknown=true;K8S_POD_NAMESPACE=%s;K8S_POD_NAME=%s;"+
				"K8S_POD_INFRA_CONTAINER_ID=;K8S_POD_UID=;MAC=c2:11:22:33:44:66;IP=10.0.0.1", fakePod.Namespace, fakePod.Name),
		}
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin100(expectedEnv, "net1", expectedNet1, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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
		r := result.(*cni100.Result)
		// plugin 1 is the masterplugin
		Expect(reflect.DeepEqual(r, expectedResult1)).To(BeTrue())

		By("checking the scratch cache lacks bandwidth and port mappings as in older releases")
		delegates, _, err := loadDelegates(args.ContainerID, tmpDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(delegates).To(HaveLen(2))
		Expect(delegates[1].BandwidthRequest).To(BeNil())
		Expect(delegates[1].PortMappingsRequest).To(BeNil())

		By("passing the same CNI_ARGS and runtime config to CHECK as to ADD")
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(len(fExec.plugins)))

		// Bandwidth and port mappings need the libcni cache, but the delegate
		// still has the requested addresses for CNI_ARGS.
		if capabilities {
			fExec.plugins["net1"].expectedConf = `{
				"name":"net1","type":"mynet","cniVersion":"1.0.0",
				"capabilities":{"mac":true,"ips":true,"bandwidth":true,"portMappings":true},
				"runtimeConfig":{"ips":["10.0.0.1"],"mac":"c2:11:22:33:44:66"}
			}`
		}
		path := filepath.Join(tmpDir, "results", "net1-"+args.ContainerID+"-net1")
		Expect(path).To(BeAnExistingFile())

		By("replaying MAC and IP when libcni has only a result")
		Expect(os.WriteFile(path, []byte(`{"cniVersion":"1.0.0"}`), 0600)).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(2 * len(fExec.plugins)))

		By("replaying MAC and IP without the libcni cache")
		Expect(os.Remove(path)).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(3 * len(fExec.plugins)))
	},
		Entry("for a single plugin", false, true),
		Entry("for a single plugin without capabilities", false, false),
		Entry("for a conflist", true, true),
	)

	It("executes delegates and kubernetes networks", func() {
		fakePod := testhelpers.NewFakePod("testpod", "net1,net2", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "1.0.0"
	}`
		net2 := `{
		"name": "net2",
		"type": "mynet2",
		"cniVersion": "1.0.0"
	}`
		net3 := `{
		"name": "net3",
		"type": "mynet3",
		"cniVersion": "1.0.0"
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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin100(nil, "net1", net1, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.3/24"),
			},
			},
		}, nil)
		fExec.addPlugin100(nil, "net2", net2, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.4/24"),
			},
			},
		}, nil)

		clientInfo := NewFakeClientInfo()
		_, err := clientInfo.AddPod(fakePod)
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
		"cniVersion": "1.0.0"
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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin100(nil, "net1", net1, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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
		clientInfo.DeletePod(fakePod.ObjectMeta.Namespace, fakePod.ObjectMeta.Name)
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
	        "cniVersion": "1.0.0",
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
	    "cniVersion": "1.0.0",
	    "type": "firstPlugin",
	    "runtimeConfig": {
		    "portMappings": [
	            {"hostPort": 8080, "containerPort": 80, "protocol": "tcp"}
			]
	    }
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, nil, nil)
		_, err := CmdAdd(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes clusterNetwork delegate", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "kube-system/net1")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "1.0.0"
	}`
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "cniVersion": "1.0.0",
	    "cniDir": %q,
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "defaultNetworks": [],
	    "clusterNetwork": "net1",
	    "delegates": []
	}`, tmpDir)),
		}

		fExec := newFakeExec()
		fExec.addPlugin100(nil, "eth0", net1, expectedResult1, nil)

		fKubeClient := NewFakeClientInfo()
		fKubeClient.AddPod(fakePod)
		_, err := fKubeClient.AddNetAttachDef(testhelpers.NewFakeNetAttachDef("kube-system", "net1", net1))
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(1))

		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("checks cached conflists and skips networks that do not support CHECK", func() {
		client := NewFakeClientInfo()
		_, err := client.AddPod(testhelpers.NewFakePod("testpod", "", ""))
		Expect(err).NotTo(HaveOccurred())
		args := &skel.CmdArgs{
			ContainerID: "check-cache",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        "K8S_POD_NAME=testpod;K8S_POD_NAMESPACE=test",
			StdinData: []byte(fmt.Sprintf(`{
				"name":"multus","type":"multus","cniVersion":"1.0.0",
				"clusterNetwork":"primary","cniDir":%q,
				"defaultNetworks":["legacy","disabled","extra"]
			}`, tmpDir)),
		}
		for name, config := range map[string]string{
			"primary":  `{"name":"primary","cniVersion":"1.0.0","plugins":[{"type":"bridge","bridge":"br0"}]}`,
			"legacy":   `{"name":"legacy","cniVersion":"0.3.1","type":"macvlan"}`,
			"disabled": `{"name":"disabled","cniVersion":"1.0.0","disableCheck":true,"plugins":[{"type":"bridge"}]}`,
			"extra":    `{"name":"extra","cniVersion":"0.4.0","type":"macvlan"}`,
		} {
			_, err := client.AddNetAttachDef(testhelpers.NewFakeNetAttachDef("kube-system", name, config))
			Expect(err).NotTo(HaveOccurred())
		}
		fExec := newFakeExec()
		result := &cni100.Result{CNIVersion: "1.0.0"}
		fExec.addPlugin100(nil, "eth0", `{"name":"primary","type":"bridge","bridge":"br0","cniVersion":"1.0.0"}`, result, nil)
		fExec.addPlugin100(nil, "net1", "", result, nil)
		fExec.addPlugin100(nil, "net2", "", result, nil)
		fExec.addPlugin100(nil, "net3", `{"name":"extra","type":"macvlan","cniVersion":"0.4.0"}`, result, nil)
		_, err = CmdAdd(args, fExec, client)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(4))
		fExec.plugins["net1"].err = errors.New("unexpected legacy CHECK")
		fExec.plugins["net2"].err = errors.New("unexpected disabled CHECK")
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(2))

		By("letting libcni handle a legacy result-only cache")
		path := filepath.Join(tmpDir, "results", "primary-"+args.ContainerID+"-eth0")
		Expect(path).To(BeAnExistingFile())
		Expect(os.WriteFile(path, []byte(`{"cniVersion":"1.0.0"}`), 0600)).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(4))

		By("reporting a malformed result instead of skipping the check")
		Expect(os.WriteFile(path, []byte("{"), 0600)).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(HaveOccurred())
		Expect(fExec.chkIndex).To(Equal(4))

		By("still calling the plugin without a cached result")
		Expect(os.Remove(path)).To(Succeed())
		Expect(CmdCheck(args, fExec, nil)).To(Succeed())
		Expect(fExec.chkIndex).To(Equal(6))
	})

	It("does not report successful CHECK without a usable cluster network cache", func() {
		args := &skel.CmdArgs{
			ContainerID: "check-cache",
			IfName:      "eth0",
			StdinData:   []byte(fmt.Sprintf(`{"clusterNetwork":"primary","cniDir":%q}`, tmpDir)),
		}
		cachePath := filepath.Join(tmpDir, args.ContainerID)
		Expect(CmdCheck(args, newFakeExec(), nil)).To(MatchError(ContainSubstring(cachePath)))
		for _, data := range []string{"[", "[]", "[null]"} {
			Expect(saveScratchNetConf(args.ContainerID, tmpDir, []byte(data))).To(Succeed())
			Expect(CmdCheck(args, newFakeExec(), nil)).To(MatchError(ContainSubstring(cachePath)))
		}
	})

	It("executes clusterNetwork delegate with a shared informer", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "kube-system/net1")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "1.0.0"
	}`
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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
		fExec.addPlugin100(nil, "eth0", net1, expectedResult1, nil)

		fKubeClient := NewFakeClientInfo()

		podInformer := newPodInformer(ctx, fKubeClient.Client)
		netdefInformer := newNetDefInformer(ctx, fKubeClient.NetClient)
		fKubeClient.SetK8sClientInformers(podInformer, netdefInformer)

		// In K8s 1.34+, fake clients don't properly populate informer caches via LIST/WATCH.
		// Manually add objects to both the fake client AND the informer cache stores.
		fKubeClient.AddPod(fakePod)
		err := podInformer.GetStore().Add(fakePod)
		Expect(err).NotTo(HaveOccurred())

		netDef := testhelpers.NewFakeNetAttachDef("kube-system", "net1", net1)
		_, err = fKubeClient.AddNetAttachDef(netDef)
		Expect(err).NotTo(HaveOccurred())
		err = netdefInformer.GetStore().Add(netDef)
		Expect(err).NotTo(HaveOccurred())

		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.addIndex).To(Equal(len(fExec.plugins)))
		Expect(reflect.DeepEqual(result, expectedResult1)).To(BeTrue())

		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	Context("refreshing Pod network selections during ADD", func() {
		defaultConfig := `{"cniVersion":"1.0.0","name":"default","type":"bridge"}`
		config := `{"cniVersion":"1.0.0","name":"rail-a","type":"sriov","deviceID":"0000:03:00.1"}`
		var pod *kapi.Pod
		var fKubeClient *k8s.ClientInfo
		var podInformer, netdefInformer cache.SharedIndexInformer
		var args *skel.CmdArgs
		var fExec *fakeExec

		// withResourceClaims makes a pod look like a DRA pod. Resource claims in
		// the spec are present from pod creation, so the informer copy carries
		// them and that is what the refresh condition is evaluated against.
		withResourceClaims := func(p *kapi.Pod) *kapi.Pod {
			p.Spec.ResourceClaims = []kapi.PodResourceClaim{{Name: "devices"}}
			return p
		}

		// withExtendedResourceClaimStatus models a DRA-backed extended resource
		// request: spec.resourceClaims stays empty and the implicit ResourceClaim
		// is recorded in the status by the scheduler.
		withExtendedResourceClaimStatus := func(p *kapi.Pod) *kapi.Pod {
			p.Status.ExtendedResourceClaimStatus = &kapi.PodExtendedResourceClaimStatus{ResourceClaimName: "generated-claim"}
			return p
		}

		BeforeEach(func() {
			pod = withResourceClaims(testhelpers.NewFakePod("testpod", "rail-a@net1", ""))
			fKubeClient = NewFakeClientInfo()
			_, err := fKubeClient.AddPod(pod)
			Expect(err).NotTo(HaveOccurred())
			podInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &kapi.Pod{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			Expect(podInformer.GetStore().Add(withResourceClaims(testhelpers.NewFakePod(pod.Name, "", "")))).To(Succeed())
			netdefInformer = cache.NewSharedIndexInformer(&cache.ListWatch{}, &netdefv1.NetworkAttachmentDefinition{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			Expect(netdefInformer.GetStore().Add(testhelpers.NewFakeNetAttachDef("test", "rail-a", config))).To(Succeed())
			fKubeClient.SetK8sClientInformers(podInformer, netdefInformer)
			args = &skel.CmdArgs{
				ContainerID: "live-read-container", Netns: testNS.Path(), IfName: "eth0",
				Args:      fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s;K8S_POD_UID=%s", pod.Name, pod.Namespace, pod.UID),
				StdinData: []byte(fmt.Sprintf(`{"cniVersion":"1.0.0","name":"multus","type":"multus","cniDir":%q,"delegates":[%s]}`, tmpDir, defaultConfig)),
			}
			fExec = newFakeExec()
			fExec.addPlugin100(nil, "eth0", defaultConfig, &cni100.Result{CNIVersion: "1.0.0"}, nil)
			fExec.addPlugin100(nil, "net1", config, &cni100.Result{CNIVersion: "1.0.0"}, nil)
		})

		DescribeTable("uses the fresh selection and cached NAD", func(cachedSelection string, staticPod bool) {
			cachedPod := withResourceClaims(testhelpers.NewFakePod(pod.Name, cachedSelection, ""))
			Expect(podInformer.GetStore().Update(cachedPod)).To(Succeed())
			if staticPod {
				pod.UID = "mirror-pod-uid"
				pod.Annotations[k8s.ConfigSourceAnnotationKey] = "file"
				_, err := fKubeClient.Client.CoreV1().Pods(pod.Namespace).Update(ctx, pod, metav1.UpdateOptions{})
				Expect(err).NotTo(HaveOccurred())
			}

			_, err := CmdAdd(args, fExec, fKubeClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(fExec.addIndex).To(Equal(2))
			Expect(fKubeClient.PodInformer).To(BeIdenticalTo(podInformer))
			Expect(fKubeClient.NetDefInformer).To(BeIdenticalTo(netdefInformer))
			Expect(cachedPod.Annotations).To(Equal(testhelpers.NewFakePod(pod.Name, cachedSelection, "").Annotations))
			Expect(fKubeClient.NetClient.(*netfake.Clientset).Actions()).To(BeEmpty())
		},
			Entry("when the cached Pod lacks the network selection", "", false),
			Entry("when the cached Pod has an old network selection", "old-network@net1", false),
			Entry("when a static Pod has a different mirror UID", "", true),
		)

		It("appends the networks the live API adds on top of the cached selection", func() {
			// The cached Pod carries one network; the DRA patch appends a second one.
			config2 := `{"cniVersion":"1.0.0","name":"rail-b","type":"sriov","deviceID":"0000:03:00.2"}`
			Expect(netdefInformer.GetStore().Add(testhelpers.NewFakeNetAttachDef("test", "rail-b", config2))).To(Succeed())
			fExec.addPlugin100(nil, "net2", config2, &cni100.Result{CNIVersion: "1.0.0"}, nil)

			Expect(podInformer.GetStore().Update(withResourceClaims(testhelpers.NewFakePod(pod.Name, "rail-a@net1", "")))).To(Succeed())
			livePod := withResourceClaims(testhelpers.NewFakePod(pod.Name, "rail-a@net1,rail-b@net2", ""))
			_, err := fKubeClient.Client.CoreV1().Pods(pod.Namespace).Update(ctx, livePod, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())

			_, err = CmdAdd(args, fExec, fKubeClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(fExec.addIndex).To(Equal(3), "default plus both live networks must run")
			Expect(fKubeClient.NetClient.(*netfake.Clientset).Actions()).To(BeEmpty())
		})

		DescribeTable("handles live Pod refresh failures before executing delegates", func(livePod *kapi.Pod, apiErr error, expectedError string) {
			fKubeClient.Client.(*fake.Clientset).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, livePod, apiErr
			})

			result, err := CmdAdd(args, fExec, fKubeClient)
			if expectedError != "" {
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
				Expect(result).To(BeNil())
			} else {
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Version()).To(Equal("1.0.0"))
			}
			Expect(fExec.addIndex).To(BeZero())
			Expect(fExec.delIndex).To(BeZero())
		},
			Entry("returns API errors without using stale annotations", nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "testpod", errors.New("denied")), "forbidden"),
			Entry("rejects a replacement Pod UID", &kapi.Pod{ObjectMeta: metav1.ObjectMeta{UID: "replacement-uid"}}, nil, `expected pod UID "testUID" but got "replacement-uid"`),
			Entry("returns an empty result when the Pod was deleted", nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "testpod"), ""),
		)

		It("bounds the live Pod refresh with a deadline", func() {
			var deadline time.Time
			apiClient, err := kubernetes.NewForConfigAndClient(&rest.Config{Host: "http://api.test"}, restfake.CreateHTTPClient(func(request *http.Request) (*http.Response, error) {
				deadline, _ = request.Context().Deadline()
				return nil, errors.New("API read failed")
			}))
			Expect(err).NotTo(HaveOccurred())
			fKubeClient.Client = apiClient

			_, err = CmdAdd(args, fExec, fKubeClient)
			Expect(err).To(MatchError(ContainSubstring("API read failed")))
			Expect(deadline).NotTo(BeZero())
			Expect(fExec.addIndex).To(BeZero())
		})

		It("keeps the cached selection for a Pod without resource claims", func() {
			// Pods without resource claims are never patched mid-flight: ADD must
			// use the cached selection and must not read the Pod from the API.
			fKubeClient.Client.(*fake.Clientset).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				Fail("live Pod read without resource claims")
				return true, nil, nil
			})
			Expect(podInformer.GetStore().Update(testhelpers.NewFakePod(pod.Name, "rail-a@net1", ""))).To(Succeed())

			_, err := CmdAdd(args, fExec, fKubeClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(fExec.addIndex).To(Equal(2), "the cached selection must be used")
		})

		It("uses the fresh selection for a Pod with only a DRA-backed extended-resource claim", func() {
			// An extended resource request backed by DRA leaves spec.resourceClaims
			// empty; only the scheduler-generated claim in the status marks the Pod.
			cachedPod := withExtendedResourceClaimStatus(testhelpers.NewFakePod(pod.Name, "old-network@net1", ""))
			Expect(podInformer.GetStore().Update(cachedPod)).To(Succeed())

			_, err := CmdAdd(args, fExec, fKubeClient)
			Expect(err).NotTo(HaveOccurred())
			Expect(fExec.addIndex).To(Equal(2), "the patched live selection must be used")
			Expect(cachedPod.Annotations).To(Equal(testhelpers.NewFakePod(pod.Name, "old-network@net1", "").Annotations))
		})
	})

	It("executes clusterNetwork delegate after the Pod appears in the informer", func() {
		fakePod := testhelpers.NewFakePod("testpod", "", "kube-system/net1")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "1.0.0"
	}`
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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
		fExec.addPlugin100(nil, "eth0", net1, expectedResult1, nil)

		fKubeClient := NewFakeClientInfo()

		podInformer := newPodInformer(ctx, fKubeClient.Client)
		netdefInformer := newNetDefInformer(ctx, fKubeClient.NetClient)
		fKubeClient.SetK8sClientInformers(podInformer, netdefInformer)

		// In K8s 1.34+, fake clients don't properly populate informer caches via LIST/WATCH.
		// Manually add NetAttachDef to both fake client AND informer cache.
		netDef := testhelpers.NewFakeNetAttachDef("kube-system", "net1", net1)
		_, err := fKubeClient.AddNetAttachDef(netDef)
		Expect(err).NotTo(HaveOccurred())
		err = netdefInformer.GetStore().Add(netDef)
		Expect(err).NotTo(HaveOccurred())

		_, err = fKubeClient.AddPod(fakePod)
		Expect(err).NotTo(HaveOccurred())
		podReady := make(chan error, 1)
		timer := time.AfterFunc(informerPollDuration, func() {
			podReady <- podInformer.GetStore().Add(fakePod)
		})
		defer timer.Stop()

		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(<-podReady).To(Succeed())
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
		"cniVersion": "1.0.0"
	}`
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        fmt.Sprintf("K8S_POD_NAME=%s;K8S_POD_NAMESPACE=%s", fakePod.ObjectMeta.Name, fakePod.ObjectMeta.Namespace),
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "cniVersion": "1.0.0",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "cniDir": "%s",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    }]
	}`, tmpCNIDir)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin100(nil, "net1", net1, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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

		By("propagating CHECK errors from the pod's secondary network")
		fExec.plugins["net1"].err = errors.New("secondary network unavailable")
		Expect(CmdCheck(args, fExec, nil)).To(MatchError(fExec.plugins["net1"].err))
		Expect(fExec.chkIndex).To(Equal(2))
		fExec.plugins["net1"].err = nil

		By("Delete and check net count is not incremented")
		err = CmdDel(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.delIndex).To(Equal(len(fExec.plugins)))
	})

	It("Delete pod without cache", func() {
		tmpCNIDir := tmpDir + "/cniData"
		err := os.Mkdir(tmpCNIDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		fakePod := testhelpers.NewFakePod("testpod", "net1", "")
		net1 := `{
		"name": "net1",
		"type": "mynet",
		"cniVersion": "1.0.0"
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
	        "cniVersion": "1.0.0",
	        "type": "weave-net"
	    }]
	}`, tmpCNIDir)),
		}

		fExec := newFakeExec()
		expectedResult1 := &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
				Address: *testhelpers.EnsureCIDR("1.1.1.2/24"),
			},
			},
		}
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.0.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "eth0", expectedConf1, expectedResult1, nil)
		fExec.addPlugin100(nil, "net1", net1, &cni100.Result{
			CNIVersion: "1.0.0",
			IPs: []*cni100.IPConfig{{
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

var _ = Describe("multus operations cniVersion 1.1.0 config", func() {
	var testNS ns.NetNS
	var tmpDir string
	configPath := "/tmp/foo.multus.conf"
	var cancel context.CancelFunc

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
		_, cancel = context.WithCancel(context.TODO())
	})

	AfterEach(func() {
		cancel()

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
	    "defaultnetworkfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.1.0",
		"plugins": [{
	            "type": "weave-net"
	        }]
	    },{
	        "name": "other1",
	        "cniVersion": "1.1.0",
		"plugins": [{
	            "type": "other-plugin"
		}]
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedConf1 := `{
	    "name": "weave1",
	    "cniVersion": "1.1.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "", expectedConf1, nil, nil)

		err := CmdStatus(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		// we only execute once for cluster network, not additional one
		Expect(fExec.statusIndex).To(Equal(1))
	})

	It("returns empty add result using top-level cniVersion when pod is not found", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			Args:        "K8S_POD_NAME=missing-pod;K8S_POD_NAMESPACE=default",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "kubeconfig": "/etc/kubernetes/node-kubeconfig.yaml",
	    "cniVersion": "1.1.0",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.1.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		fExec := newFakeExec()
		fKubeClient := NewFakeClientInfo()

		result, err := CmdAdd(args, fExec, fKubeClient)
		Expect(err).NotTo(HaveOccurred())
		r, ok := result.(*cni100.Result)
		Expect(ok).To(BeTrue())
		Expect(r.CNIVersion).To(Equal("1.1.0"))
		Expect(fExec.addIndex).To(Equal(0))
	})

	It("propagates delegate STATUS errors", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
		}
		k8sArgs := &types.K8sArgs{
			K8S_POD_NAMESPACE:          cnitypes.UnmarshallableString("default"),
			K8S_POD_NAME:               cnitypes.UnmarshallableString("pod"),
			K8S_POD_INFRA_CONTAINER_ID: cnitypes.UnmarshallableString("sandbox"),
			K8S_POD_UID:                cnitypes.UnmarshallableString("uid"),
		}

		delegateConf, err := types.LoadDelegateNetConf([]byte(`{
	    "name": "weave1",
	    "cniVersion": "1.1.0",
	    "type": "weave-net"
	}`), nil, "", "")
		Expect(err).NotTo(HaveOccurred())
		rt, _ := types.CreateCNIRuntimeConf(args, k8sArgs, args.IfName, nil, delegateConf)

		fExec := newFakeExec()
		expectedConf := `{
	    "name": "weave1",
	    "cniVersion": "1.1.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "", expectedConf, nil, &cnitypes.Error{Code: 50, Msg: "status failed"})

		err = DelegateStatus(fExec, delegateConf, rt, &types.NetConf{BinDir: "/bin", CNIDir: tmpDir})
		Expect(err).To(HaveOccurred())
		var cniErr *cnitypes.Error
		Expect(errors.As(err, &cniErr)).To(BeTrue())
		Expect(cniErr.Code).To(Equal(uint(50)))
		Expect(cniErr.Msg).To(Equal("status failed"))
	})

	It("propagates CmdStatus errors for single plugin delegates", func() {
		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "defaultnetworkfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.1.0",
	        "type": "weave-net"
	    }]
	}`),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedConf := `{
	    "name": "weave1",
	    "cniVersion": "1.1.0",
	    "type": "weave-net"
	}`
		fExec.addPlugin100(nil, "", expectedConf, nil, &cnitypes.Error{Code: 50, Msg: "status failed"})

		err := CmdStatus(args, fExec, nil)
		Expect(err).To(HaveOccurred())
		var cniErr *cnitypes.Error
		Expect(errors.As(err, &cniErr)).To(BeTrue())
		Expect(cniErr.Code).To(Equal(uint(50)))
		Expect(cniErr.Msg).To(Equal("status failed"))
	})

	It("executes delegates with CNI GC", func() {
		tmpCNIDir := tmpDir + "/cniData"
		err := os.Mkdir(tmpCNIDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		cniCacheDir := filepath.Join(tmpCNIDir, "/results")
		err = os.Mkdir(cniCacheDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		//create fake cniResult file
		err = os.WriteFile(filepath.Join(cniCacheDir, "cbr0-3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755-eth0"), []byte(`{"kind":"cniCacheV1","containerId":"3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755","config":"eyJjbmlWZXJzaW9uIjoiMC4zLjEiLCJuYW1lIjoiY2JyMCIsInBsdWdpbnMiOlt7ImNhcGFiaWxpdGllcyI6eyJpby5rdWJlcm5ldGVzLmNyaS5wb2QtYW5ub3RhdGlvbnMiOnRydWV9LCJkZWxlZ2F0ZSI6eyJoYWlycGluTW9kZSI6dHJ1ZSwiaXNEZWZhdWx0R2F0ZXdheSI6dHJ1ZX0sInR5cGUiOiJmbGFubmVsIn0seyJjYXBhYmlsaXRpZXMiOnsicG9ydE1hcHBpbmdzIjp0cnVlfSwidHlwZSI6InBvcnRtYXAifV19","ifName":"eth0","networkName":"cbr0","netns":"/var/run/netns/8b8677c8-8929-4746-8206-514069760f6e","cniArgs":[["IgnoreUnknown","true"],["K8S_POD_NAMESPACE","default"],["K8S_POD_NAME","macvlan"],["K8S_POD_INFRA_CONTAINER_ID","3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755"],["K8S_POD_UID","f0bfbd5b-096d-48ef-998c-da26743dd0cb"],["IgnoreUnknown","1"],["K8S_POD_NAMESPACE","default"],["K8S_POD_NAME","macvlan"],["K8S_POD_INFRA_CONTAINER_ID","3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755"],["K8S_POD_UID","f0bfbd5b-096d-48ef-998c-da26743dd0cb"]],"result":{"cniVersion":"0.3.1","dns":{},"interfaces":[{"mac":"ea:19:25:a2:a1:93","name":"cni0"},{"mac":"ba:76:61:2f:8b:ca","name":"vethc42d3d18"},{"mac":"7e:57:6a:9b:6b:b5","name":"eth0","sandbox":"/var/run/netns/8b8677c8-8929-4746-8206-514069760f6e"}],"ips":[{"address":"10.244.1.4/24","gateway":"10.244.1.1","interface":2,"version":"4"}],"routes":[{"dst":"10.244.0.0/16"},{"dst":"0.0.0.0/0","gw":"10.244.1.1"}]}}`), 0666)
		Expect(err).NotTo(HaveOccurred())
		err = os.WriteFile(filepath.Join(cniCacheDir, "macvlan-conf-1-3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755-net1"), []byte(`{"kind":"cniCacheV1","containerId":"3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755","config":"eyJjbmlWZXJzaW9uIjoiMC4zLjEiLCJpcGFtIjp7ImFkZHJlc3NlcyI6W3siYWRkcmVzcyI6IjEwLjEuMS4xMDEvMjQifV0sInR5cGUiOiJzdGF0aWMifSwibWFzdGVyIjoiZXRoMSIsIm1vZGUiOiJicmlkZ2UiLCJuYW1lIjoibWFjdmxhbi1jb25mLTEiLCJ0eXBlIjoibWFjdmxhbiJ9","ifName":"net1","networkName":"macvlan-conf-1","netns":"/var/run/netns/8b8677c8-8929-4746-8206-514069760f6e","cniArgs":[["IgnoreUnknown","true"],["K8S_POD_NAMESPACE","default"],["K8S_POD_NAME","macvlan"],["K8S_POD_INFRA_CONTAINER_ID","3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755"],["K8S_POD_UID","f0bfbd5b-096d-48ef-998c-da26743dd0cb"],["IgnoreUnknown","1"],["K8S_POD_NAMESPACE","default"],["K8S_POD_NAME","macvlan"],["K8S_POD_INFRA_CONTAINER_ID","3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755"],["K8S_POD_UID","f0bfbd5b-096d-48ef-998c-da26743dd0cb"]],"result":{"cniVersion":"0.3.1","dns":{},"interfaces":[{"mac":"36:b3:c5:29:ad:b8","name":"net1","sandbox":"/var/run/netns/8b8677c8-8929-4746-8206-514069760f6e"}],"ips":[{"address":"10.1.1.101/24","interface":0,"version":"4"}]}}`), 0666)
		Expect(err).NotTo(HaveOccurred())

		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "defaultnetworkfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "cniDir": "%s",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.1.0",
		"plugins": [{
	            "type": "weave-net"
	        }]
	    },{
	        "name": "other1",
	        "cniVersion": "1.1.0",
		"plugins": [{
	            "type": "other-plugin"
		}]
	    }]
	}`, tmpCNIDir)),
		}

		logging.SetLogLevel("verbose")

		fExec := newFakeExec()
		expectedConf1 := `{
			"cni.dev/attachments": [
				{
					"containerID": "3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755",
					"ifname": "eth0"
				},
				{
					"containerID": "3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755",
					"ifname": "net1"
				}
			],
			"cni.dev/valid-attachments": [
				{
					"containerID": "3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755",
					"ifname": "eth0"
				},
				{
					"containerID": "3f6940ab5ab43bc522569d15b23f8c1bbde1d7678b080398506924fc01d72755",
					"ifname": "net1"
				}
			],
			"cniVersion": "1.1.0",
			"name": "weave1",
			"type": "weave-net"
		}`
		fExec.addPlugin100(nil, "", expectedConf1, nil, nil)

		err = CmdGC(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		// we only execute once for cluster network, not additional one
		Expect(fExec.gcIndex).To(Equal(1))
		err = os.RemoveAll(tmpCNIDir)
		Expect(err).NotTo(HaveOccurred())
	})

	It("executes single plugin delegates with CNI GC", func() {
		tmpCNIDir := tmpDir + "/cniData-single"
		err := os.Mkdir(tmpCNIDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		cniCacheDir := filepath.Join(tmpCNIDir, "/results")
		err = os.Mkdir(cniCacheDir, 0777)
		Expect(err).NotTo(HaveOccurred())

		args := &skel.CmdArgs{
			ContainerID: "123456789",
			Netns:       testNS.Path(),
			IfName:      "eth0",
			StdinData: []byte(fmt.Sprintf(`{
	    "name": "node-cni-network",
	    "type": "multus",
	    "defaultnetworkfile": "/tmp/foo.multus.conf",
	    "defaultnetworkwaitseconds": 3,
	    "cniDir": "%s",
	    "delegates": [{
	        "name": "weave1",
	        "cniVersion": "1.1.0",
	        "type": "weave-net"
	    }]
	}`, tmpCNIDir)),
		}

		fExec := newFakeExec()
		fExec.addPlugin100(nil, "", "", nil, nil)

		err = CmdGC(args, fExec, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(fExec.gcIndex).To(Equal(1))

		err = os.RemoveAll(tmpCNIDir)
		Expect(err).NotTo(HaveOccurred())
	})
})
