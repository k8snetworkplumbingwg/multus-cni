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

// disable dot-imports only for testing
//revive:disable:dot-imports
import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	k8s "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/k8sclient"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("GetPod request timeout", func() {
	const delay = 400 * time.Millisecond

	var (
		server  *httptest.Server
		client  *k8s.ClientInfo
		k8sArgs *types.K8sArgs
	)

	BeforeEach(func() {
		// An API server that answers every request for the pod after the delay.
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			Expect(json.NewEncoder(w).Encode(&v1.Pod{
				TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "slow", Namespace: "test", UID: "slow-uid"},
			})).To(Succeed())
		}))
		clientset, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
		Expect(err).NotTo(HaveOccurred())
		client = &k8s.ClientInfo{Client: clientset}
		k8sArgs = &types.K8sArgs{K8S_POD_NAMESPACE: "test", K8S_POD_NAME: "slow", K8S_POD_UID: "slow-uid"}
	})

	AfterEach(func() {
		server.Close()
	})

	It("fails with the default timeout when the API server answers slower than 250 ms", func() {
		_, err := GetPod(client, k8sArgs, false)
		Expect(err).To(HaveOccurred())
	})

	It("gets the pod when podRequestTimeoutMs is longer than the answer time", func() {
		n := &types.NetConf{PodRequestTimeoutMs: 2000}
		pod, err := getPod(client, k8sArgs, false, n.PodRequestTimeout())
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Name).To(Equal("slow"))
	})
})
