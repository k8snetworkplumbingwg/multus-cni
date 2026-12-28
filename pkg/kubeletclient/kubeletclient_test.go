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

// disable dot-imports only for testing
//revive:disable:dot-imports
import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sTypes "k8s.io/apimachinery/pkg/types"

	mtypes "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

var (
	socketDir  string
	socketName string
	fakeServer *fakeResourceServer
)

type fakeResourceServer struct {
	podresourcesapi.UnimplementedPodResourcesListerServer
	server    *grpc.Server
	listCalls int32
}

// TODO: This is stub code for test, but we may need to change for the testing we use this API in the future...
func (m *fakeResourceServer) GetAllocatableResources(_ context.Context, _ *podresourcesapi.AllocatableResourcesRequest) (*podresourcesapi.AllocatableResourcesResponse, error) {
	return &podresourcesapi.AllocatableResourcesResponse{}, nil
}

// TODO: This is stub code for test, but we may need to change for the testing we use this API in the future...
func (m *fakeResourceServer) Get(_ context.Context, _ *podresourcesapi.GetPodResourcesRequest) (*podresourcesapi.GetPodResourcesResponse, error) {
	return &podresourcesapi.GetPodResourcesResponse{}, nil
}

func (m *fakeResourceServer) List(_ context.Context, _ *podresourcesapi.ListPodResourcesRequest) (*podresourcesapi.ListPodResourcesResponse, error) {
	atomic.AddInt32(&m.listCalls, 1)
	devs := []*podresourcesapi.ContainerDevices{
		{
			ResourceName: "resource",
			DeviceIds:    []string{"dev0", "dev1"},
		},
	}

	resp := &podresourcesapi.ListPodResourcesResponse{
		PodResources: []*podresourcesapi.PodResources{
			{
				Name:      "pod-name",
				Namespace: "pod-namespace",
				Containers: []*podresourcesapi.ContainerResources{
					{
						Name:    "container-name",
						Devices: devs,
					},
				},
			},
		},
	}
	return resp, nil
}

func TestKubeletclient(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Kubeletclient Suite")
}

var testKubeletSocket *url.URL

// CreateListener creates a listener on the specified endpoint.
// based from k8s.io/kubernetes/pkg/kubelet/util
func CreateListener(addr string) (net.Listener, error) {
	// Unlink to cleanup the previous socket file.
	err := unix.Unlink(addr)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to unlink socket file %q: %v", addr, err)
	}

	if err := os.MkdirAll(filepath.Dir(addr), 0750); err != nil {
		return nil, fmt.Errorf("error creating socket directory %q: %v", filepath.Dir(addr), err)
	}

	// Create the socket on a tempfile and move it to the destination socket to handle improper cleanup
	file, err := os.CreateTemp(filepath.Dir(addr), "")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary file: %v", err)
	}

	if err := os.Remove(file.Name()); err != nil {
		return nil, fmt.Errorf("failed to remove temporary file: %v", err)
	}

	l, err := net.Listen(unixProtocol, file.Name())
	if err != nil {
		return nil, err
	}

	if err = os.Rename(file.Name(), addr); err != nil {
		return nil, fmt.Errorf("failed to move temporary file to addr %q: %v", addr, err)
	}

	return l, nil
}

func setUp() error {
	tempSocketDir, err := os.MkdirTemp("", "kubelet-resource-client")
	if err != nil {
		return err
	}
	testingPodResourcesPath := filepath.Join(tempSocketDir, defaultPodResourcesPath)

	if err := os.MkdirAll(testingPodResourcesPath, os.ModeDir); err != nil {
		return err
	}

	socketDir = testingPodResourcesPath
	socketName = filepath.Join(socketDir, "kubelet.sock")
	testKubeletSocket = localEndpoint(filepath.Join(socketDir, "kubelet"))

	fakeServer = &fakeResourceServer{server: grpc.NewServer()}
	podresourcesapi.RegisterPodResourcesListerServer(fakeServer.server, fakeServer)
	lis, err := CreateListener(socketName)
	if err != nil {
		return err
	}
	go fakeServer.server.Serve(lis)
	return nil
}

func tearDown(path string) error {
	if fakeServer != nil {
		fakeServer.server.Stop()
	}
	err := os.RemoveAll(path)
	return err
}

var _ = BeforeSuite(func() {
	err := setUp()
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	err := tearDown(socketDir)
	Expect(err).NotTo(HaveOccurred())
})

var _ = Describe("Kubelet resource endpoint data read operations", func() {

	Context("GetResourceClient()", func() {
		It("should return no error", func() {
			_, err := GetResourceClient(testKubeletSocket.Path, nil)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should fail with missing file", func() {
			_, err := GetResourceClient("unix:/sampleSocketString", nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error reading file"))
		})
	})
	Context("GetPodResourceMap() with valid pod name and namespace", func() {
		It("should return no error with device plugin resource", func() {
			podUID := k8sTypes.UID("970a395d-bb3b-11e8-89df-408d5c537d23")
			fakePod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-name",
					Namespace: "pod-namespace",
					UID:       podUID,
				},
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name: "container-name",
						},
					},
				},
			}
			client, err := getKubeletClient(testKubeletSocket, fakePod)
			Expect(err).NotTo(HaveOccurred())

			outputRMap := map[string]*mtypes.ResourceInfo{
				"resource": {DeviceIDs: []string{"dev0", "dev1"}},
			}
			resourceMap, err := client.GetPodResourceMap(fakePod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap).ShouldNot(BeNil())
			Expect(resourceMap).To(Equal(outputRMap))
		})

		It("should return an error with garbage socket value", func() {
			u, err := url.Parse("/badfilepath!?//")
			Expect(err).NotTo(HaveOccurred())
			_, err = getKubeletClient(u, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("getKubeletClient() cache", func() {
		BeforeEach(func() {
			// Start each spec with an empty cache and a clean call counter.
			resourceCache.Lock()
			resourceCache.socket = ""
			resourceCache.resources = nil
			resourceCache.expiry = time.Time{}
			resourceCache.Unlock()
			atomic.StoreInt32(&fakeServer.listCalls, 0)
		})

		It("serves a cached snapshot to a second request for the same pod without calling kubelet again", func() {
			fakePod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-name", Namespace: "pod-namespace"}}

			_, err := getKubeletClient(testKubeletSocket, fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = getKubeletClient(testKubeletSocket, fakePod)
			Expect(err).NotTo(HaveOccurred())

			Expect(atomic.LoadInt32(&fakeServer.listCalls)).To(Equal(int32(1)))
		})

		It("refetches when the cached snapshot lacks the requested pod", func() {
			// The fake kubelet only ever reports "pod-name"/"pod-namespace",
			// so a request for a pod it never allocated devices to always
			// misses the cache and re-lists, instead of silently returning
			// another pod's stale snapshot.
			fakePod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-name", Namespace: "pod-namespace"}}
			otherPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other-pod", Namespace: "other-namespace"}}

			_, err := getKubeletClient(testKubeletSocket, fakePod)
			Expect(err).NotTo(HaveOccurred())
			_, err = getKubeletClient(testKubeletSocket, otherPod)
			Expect(err).NotTo(HaveOccurred())

			Expect(atomic.LoadInt32(&fakeServer.listCalls)).To(Equal(int32(2)))
		})

		It("does not serve a cache entry built for a different socket", func() {
			resourceCache.Lock()
			resourceCache.socket = "/some/other/socket"
			resourceCache.resources = []*podresourcesapi.PodResources{{Name: "pod-name", Namespace: "pod-namespace"}}
			resourceCache.expiry = time.Now().Add(resourceCacheTTL)
			resourceCache.Unlock()

			_, err := getKubeletClient(testKubeletSocket, nil)
			Expect(err).NotTo(HaveOccurred())

			Expect(atomic.LoadInt32(&fakeServer.listCalls)).To(Equal(int32(1)))
		})
	})

	Context("GetPodResourceMap() with empty podname", func() {
		It("should return error", func() {
			podUID := k8sTypes.UID("970a395d-bb3b-11e8-89df-408d5c537d23")
			fakePod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "",
					Namespace: "pod-namespace",
					UID:       podUID,
				},
			}
			client, err := getKubeletClient(testKubeletSocket, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = client.GetPodResourceMap(fakePod)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("GetPodResourceMap() with empty namespace", func() {
		It("should return error", func() {
			podUID := k8sTypes.UID("970a395d-bb3b-11e8-89df-408d5c537d23")
			fakePod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-name",
					Namespace: "",
					UID:       podUID,
				},
			}
			client, err := getKubeletClient(testKubeletSocket, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = client.GetPodResourceMap(fakePod)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("GetPodResourceMap() with non-existent podname and namespace", func() {
		It("should return no error", func() {
			podUID := k8sTypes.UID("970a395d-bb3b-11e8-89df-408d5c537d23")
			fakePod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "whateverpod",
					Namespace: "whatevernamespace",
					UID:       podUID,
				},
			}

			client, err := getKubeletClient(testKubeletSocket, nil)
			Expect(err).NotTo(HaveOccurred())

			emptyRMap := map[string]*mtypes.ResourceInfo{}
			resourceMap, err := client.GetPodResourceMap(fakePod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap).ShouldNot(BeNil())
			Expect(resourceMap).To(Equal(emptyRMap))
		})
	})

	Context("GetPodResourceMap() DeviceID ordering", func() {
		pod := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-name", Namespace: "pod-namespace"},
		}

		It("sorts IDs within a container and does not mutate kubelet-owned slices", func() {
			c0IDs := []string{"0000:03:00.5", "0000:03:00.1"}
			rc := &kubeletClient{
				resources: []*podresourcesapi.PodResources{
					{
						Name:      "pod-name",
						Namespace: "pod-namespace",
						Containers: []*podresourcesapi.ContainerResources{
							{
								Name: "ctr-0",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: c0IDs},
								},
							},
							{
								Name: "ctr-1",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:00.9"}},
								},
							},
						},
					},
				},
			}

			resourceMap, err := rc.GetPodResourceMap(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap["sriov"].DeviceIDs).To(Equal([]string{"0000:03:00.1", "0000:03:00.5", "0000:03:00.9"}))
			Expect(c0IDs).To(Equal([]string{"0000:03:00.5", "0000:03:00.1"}))
		})

		It("does not reorder devices across containers", func() {
			rc := &kubeletClient{
				resources: []*podresourcesapi.PodResources{
					{
						Name:      "pod-name",
						Namespace: "pod-namespace",
						Containers: []*podresourcesapi.ContainerResources{
							{
								Name: "ctr-0",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:00.5"}},
								},
							},
							{
								Name: "ctr-1",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:00.1"}},
								},
							},
						},
					},
				},
			}

			resourceMap, err := rc.GetPodResourceMap(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap["sriov"].DeviceIDs).To(Equal([]string{"0000:03:00.5", "0000:03:00.1"}))
		})

		// Each container requests two devices of the same resource name. IDs are
		// sorted inside a container; container blocks stay in kubelet order.
		It("sorts within each container when both have multiple devices of the same resource", func() {
			rc := &kubeletClient{
				resources: []*podresourcesapi.PodResources{
					{
						Name:      "pod-name",
						Namespace: "pod-namespace",
						Containers: []*podresourcesapi.ContainerResources{
							{
								Name: "ctr-0",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:02.3", "0000:03:02.0"}},
								},
							},
							{
								Name: "ctr-1",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:02.5", "0000:03:02.1"}},
								},
							},
						},
					},
				},
			}

			resourceMap, err := rc.GetPodResourceMap(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap["sriov"].DeviceIDs).To(Equal([]string{
				"0000:03:02.0", "0000:03:02.3",
				"0000:03:02.1", "0000:03:02.5",
			}))
		})

		It("aggregates then sorts multiple ContainerDevices rows for the same resource on one container", func() {
			rc := &kubeletClient{
				resources: []*podresourcesapi.PodResources{
					{
						Name:      "pod-name",
						Namespace: "pod-namespace",
						Containers: []*podresourcesapi.ContainerResources{
							{
								Name: "ctr-0",
								Devices: []*podresourcesapi.ContainerDevices{
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:00.5", "0000:03:00.1"}},
									{ResourceName: "sriov", DeviceIds: []string{"0000:03:00.9", "0000:03:00.2"}},
								},
							},
						},
					},
				},
			}

			resourceMap, err := rc.GetPodResourceMap(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(resourceMap["sriov"].DeviceIDs).To(Equal([]string{
				"0000:03:00.1", "0000:03:00.2", "0000:03:00.5", "0000:03:00.9",
			}))
		})
	})
})
