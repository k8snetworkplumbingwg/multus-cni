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

package multus

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	cniversion "github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/testutils"
	netdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	netfake "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/fake"
	k8s "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/k8sclient"
	kapi "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type recordingExec struct {
	addIfNames []string
	delIfNames []string
}

func (r *recordingExec) ExecPlugin(_ context.Context, _ string, _ []byte, environ []string) ([]byte, error) {
	var cmd, ifname, netns string
	for _, kv := range environ {
		switch {
		case len(kv) > 12 && kv[:12] == "CNI_COMMAND=":
			cmd = kv[12:]
		case len(kv) > 11 && kv[:11] == "CNI_IFNAME=":
			ifname = kv[11:]
		case len(kv) > 10 && kv[:10] == "CNI_NETNS=":
			netns = kv[10:]
		}
	}
	switch cmd {
	case "ADD":
		r.addIfNames = append(r.addIfNames, ifname)
		return []byte(fmt.Sprintf(`{"cniVersion":"1.0.0","interfaces":[{"name":%q,"mac":"02:00:00:00:00:01","sandbox":%q}],"ips":[{"interface":0,"address":"192.0.2.10/24"}]}`, ifname, netns)), nil
	case "DEL":
		r.delIfNames = append(r.delIfNames, ifname)
	}
	return []byte(`{"cniVersion":"1.0.0"}`), nil
}

func (r *recordingExec) FindInPath(plugin string, _ []string) (string, error) {
	return "/opt/cni/bin/" + plugin, nil
}

func (r *recordingExec) Decode(_ []byte) (cniversion.PluginInfo, error) {
	return nil, nil
}

func TestCmdAddAndDelSkipClusterNetwork(t *testing.T) {
	testNS, err := testutils.NewNS()
	if err != nil {
		t.Fatalf("failed to create test netns (run as root or under unshare -rn): %v", err)
	}
	defer func() {
		_ = testNS.Close()
		_ = testutils.UnmountNS(testNS)
	}()

	cniDir := t.TempDir()
	containerID := "isolated-sandbox-id"
	isolatedVal := kapi.PodNetworkIsolated

	pod := &kapi.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "iso",
			UID:       "uid-1",
			Annotations: map[string]string{
				netdefv1.NetworkAttachmentAnnot: `[{"name":"macvlan-net","interface":"net1"}]`,
			},
		},
		Spec: kapi.PodSpec{
			PodNetwork: &isolatedVal,
		},
	}
	nad := &netdefv1.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "macvlan-net",
		},
		Spec: netdefv1.NetworkAttachmentDefinitionSpec{
			Config: `{"cniVersion":"1.0.0","name":"macvlan-net","type":"macvlan"}`,
		},
	}

	exec := &recordingExec{}
	k8sFake := fake.NewSimpleClientset(pod)
	netFake := netfake.NewSimpleClientset()
	if _, err := netFake.K8sCniCncfIoV1().NetworkAttachmentDefinitions("default").Create(context.Background(), nad, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create NAD: %v", err)
	}
	kubeClient := &k8s.ClientInfo{
		Client:    k8sFake,
		NetClient: netFake,
	}

	stdin := []byte(fmt.Sprintf(`{"cniVersion":"1.0.0","name":"multus-cni-network","type":"multus","cniDir":%q,"skipClusterNetwork":true}`, cniDir))
	args := &skel.CmdArgs{
		ContainerID: containerID,
		Netns:       testNS.Path(),
		IfName:      "",
		Args:        fmt.Sprintf("K8S_POD_NAME=iso;K8S_POD_NAMESPACE=default;K8S_POD_INFRA_CONTAINER_ID=%s;K8S_POD_UID=uid-1", containerID),
		Path:        "/opt/cni/bin",
		StdinData:   stdin,
	}

	if _, err := CmdAdd(args, exec, kubeClient); err != nil {
		t.Fatalf("CmdAdd failed: %v", err)
	}
	if len(exec.addIfNames) != 1 || exec.addIfNames[0] != "net1" {
		t.Fatalf("expected ADD only for secondary interface net1, got %v", exec.addIfNames)
	}

	updatedPod, err := k8sFake.CoreV1().Pods("default").Get(context.Background(), "iso", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to fetch updated pod: %v", err)
	}
	var statuses []netdefv1.NetworkStatus
	if err := json.Unmarshal([]byte(updatedPod.Annotations[netdefv1.NetworkStatusAnnot]), &statuses); err != nil {
		t.Fatalf("failed to unmarshal network-status annotation %q: %v", updatedPod.Annotations[netdefv1.NetworkStatusAnnot], err)
	}
	if len(statuses) != 1 || statuses[0].Default || statuses[0].Interface != "net1" {
		t.Fatalf("unexpected network-status annotation: %+v", statuses)
	}

	if err := CmdDel(args, exec, kubeClient); err != nil {
		t.Fatalf("CmdDel failed: %v", err)
	}
	if len(exec.delIfNames) != 1 || exec.delIfNames[0] != "net1" {
		t.Fatalf("expected DEL only for secondary interface net1, got %v", exec.delIfNames)
	}
	if _, err := os.Stat(filepath.Join(cniDir, containerID)); !os.IsNotExist(err) {
		t.Errorf("expected cached delegate file to be removed, stat err=%v", err)
	}

	// Also verify unnamed secondary delegate gets net0 on both ADD and DEL (not master plugin).
	pod2 := &kapi.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "iso2",
			UID:       "uid-2",
			Annotations: map[string]string{
				netdefv1.NetworkAttachmentAnnot: "macvlan-net",
			},
		},
		Spec: kapi.PodSpec{
			PodNetwork: &isolatedVal,
		},
	}
	if _, err := k8sFake.CoreV1().Pods("default").Create(context.Background(), pod2, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create pod2: %v", err)
	}
	exec2 := &recordingExec{}
	args2 := &skel.CmdArgs{
		ContainerID: "isolated-sandbox-id-2",
		Netns:       testNS.Path(),
		IfName:      "",
		Args:        "K8S_POD_NAME=iso2;K8S_POD_NAMESPACE=default;K8S_POD_INFRA_CONTAINER_ID=isolated-sandbox-id-2;K8S_POD_UID=uid-2",
		Path:        "/opt/cni/bin",
		StdinData:   stdin,
	}
	if _, err := CmdAdd(args2, exec2, kubeClient); err != nil {
		t.Fatalf("CmdAdd(iso2) failed: %v", err)
	}
	if err := CmdDel(args2, exec2, kubeClient); err != nil {
		t.Fatalf("CmdDel(iso2) failed: %v", err)
	}
	if len(exec2.addIfNames) != 1 || exec2.addIfNames[0] != "net0" || len(exec2.delIfNames) != 1 || exec2.delIfNames[0] != "net0" {
		t.Fatalf("expected net0 on both ADD and DEL, got add=%v del=%v", exec2.addIfNames, exec2.delIfNames)
	}
}
