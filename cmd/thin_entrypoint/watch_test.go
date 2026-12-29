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

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onsi/gomega"
)

const (
	testPrimaryV031 = `{"cniVersion":"0.3.1","name":"primary","plugins":[{"type":"bridge"}]}`
	testPrimaryV100 = `{"cniVersion":"1.0.0","name":"primary","plugins":[{"type":"bridge"}]}`
)

type runFixture struct {
	opt     Options
	primary string
	custom  string
	ca      string
	token   string
}

func newRunFixture(t *testing.T) runFixture {
	t.Helper()
	g := gomega.NewWithT(t)
	root := t.TempDir()
	bin := filepath.Join(root, "multus")
	g.Expect(os.WriteFile(bin, []byte("fake-multus"), 0755)).To(gomega.Succeed())
	f := runFixture{
		opt: Options{
			CNIBinDir:                root,
			CNIConfDir:               root,
			MultusBinFile:            bin,
			MultusCNIConfDir:         filepath.Join(root, "secondary"),
			SkipMultusBinaryCopy:     true,
			MultusConfFile:           "auto",
			MultusAutoconfigDir:      root,
			MultusKubeConfigFileHost: "/etc/cni/net.d/multus.d/multus.kubeconfig",
		},
		primary: filepath.Join(root, "10-primary.conflist"),
		custom:  filepath.Join(root, "custom", "00-multus.conf"),
		ca:      filepath.Join(root, "ca.crt"),
		token:   filepath.Join(root, "token"),
	}
	writeFixture(t, f.ca, "test-ca-content")
	writeFixture(t, f.token, "test-token-1")
	return f
}

func (f runFixture) start(t *testing.T) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.opt.run(ctx, f.ca, f.token) }()
	synctest.Wait()
	return cancel, done
}

func tick() {
	time.Sleep(time.Second)
	synctest.Wait()
}

func writeFixture(t *testing.T, path, contents string) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(os.WriteFile(path+".tmp", []byte(contents), 0600)).To(gomega.Succeed())
	g.Expect(os.Rename(path+".tmp", path)).To(gomega.Succeed())
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	gomega.NewWithT(t).Expect(err).NotTo(gomega.HaveOccurred())
	return string(data)
}

func requireRunning(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("entrypoint returned unexpectedly")
	default:
	}
}

func expectMissing(t *testing.T, path string) {
	t.Helper()
	_, err := os.Stat(path)
	gomega.NewWithT(t).Expect(os.IsNotExist(err)).To(gomega.BeTrue(), "expected %s to not exist", path)
}

func TestRunRefreshesKubeconfigWithoutConfigWatch(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_PROTOCOL", "https")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")

	cases := []struct {
		name          string
		custom        bool
		cleanup       bool
		skipWatch     bool
		forceWatch    bool
		mutatePrimary bool
		mutateCustom  bool
	}{
		{name: "auto default"},
		{name: "auto skip force cleanup", cleanup: true, skipWatch: true, forceWatch: true, mutatePrimary: true},
		{name: "explicit cleanup", custom: true, cleanup: true, mutateCustom: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRunFixture(t)
			if tc.custom {
				gomega.NewWithT(t).Expect(os.MkdirAll(filepath.Dir(f.custom), 0755)).To(gomega.Succeed())
				writeFixture(t, f.custom, `{"cniVersion":"0.3.1","name":"multus","type":"multus","kubeconfig":"/etc/kubeconfig"}`)
				f.opt.MultusConfFile = f.custom
			} else {
				writeFixture(t, f.primary, testPrimaryV031)
			}
			f.opt.CleanupConfigOnExit = tc.cleanup
			f.opt.SkipMultusConfWatch = tc.skipWatch
			f.opt.ForceConfigWatch = tc.forceWatch

			synctest.Test(t, func(t *testing.T) {
				cancel, done := f.start(t)
				defer cancel()
				g := gomega.NewWithT(t)

				kubePath := filepath.Join(f.opt.CNIConfDir, "multus.d", "multus.kubeconfig")
				confPath := filepath.Join(f.opt.CNIConfDir, "00-multus.conf")
				conflistPath := filepath.Join(f.opt.CNIConfDir, "00-multus.conflist")

				initialConf := readFixture(t, confPath)
				g.Expect(readFixture(t, kubePath)).To(gomega.ContainSubstring("test-token-1"))

				// Rotate the token while the primary/custom source changes: the
				// kubeconfig must refresh and the published config must not.
				if tc.mutatePrimary {
					writeFixture(t, f.primary, testPrimaryV100)
				}
				if tc.mutateCustom {
					writeFixture(t, f.custom, `{"cniVersion":"0.3.1","name":"multus","type":"multus","kubeconfig":"/etc/other-kubeconfig"}`)
				}
				writeFixture(t, f.token, "test-token-2")
				tick()
				requireRunning(t, done)

				kube := readFixture(t, kubePath)
				g.Expect(kube).To(gomega.ContainSubstring("test-token-2"))
				g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))
				expectMissing(t, conflistPath)

				// An empty token must keep the last good kubeconfig.
				writeFixture(t, f.token, "")
				tick()
				requireRunning(t, done)
				g.Expect(readFixture(t, kubePath)).To(gomega.Equal(kube))

				// Restore the token and rotate the CA.
				writeFixture(t, f.token, "test-token-3")
				writeFixture(t, f.ca, "test-ca-content-2")
				tick()
				requireRunning(t, done)

				kube = readFixture(t, kubePath)
				g.Expect(kube).To(gomega.ContainSubstring("test-token-3"))
				g.Expect(kube).To(gomega.ContainSubstring(base64.StdEncoding.EncodeToString([]byte("test-ca-content-2"))))
				g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))

				cancel()
				<-done

				if tc.cleanup {
					expectMissing(t, confPath)
					expectMissing(t, conflistPath)
				} else {
					g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))
				}
			})
		})
	}
}

func TestRunKeepsActiveConfigDuringPrimaryChanges(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_PROTOCOL", "https")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")

	f := newRunFixture(t)
	writeFixture(t, f.primary, testPrimaryV031)
	f.opt.CleanupConfigOnExit = true

	synctest.Test(t, func(t *testing.T) {
		cancel, done := f.start(t)
		defer cancel()
		g := gomega.NewWithT(t)

		root := f.opt.CNIConfDir
		confPath := filepath.Join(root, "00-multus.conf")
		conflistPath := filepath.Join(root, "00-multus.conflist")
		kubePath := filepath.Join(root, "multus.d", "multus.kubeconfig")
		fallback := filepath.Join(root, "20-fallback.conflist")

		initialConf := readFixture(t, confPath)

		// A wrong-type cniVersion is rejected while the kubeconfig refreshes.
		writeFixture(t, f.primary, `{"cniVersion":0.3,"name":"primary","plugins":[{"type":"bridge"}]}`)
		writeFixture(t, f.token, "test-token-2")
		tick()
		requireRunning(t, done)
		g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))
		g.Expect(readFixture(t, kubePath)).To(gomega.ContainSubstring("test-token-2"))

		// The selected primary disappearing must not promote the fallback.
		g.Expect(os.Remove(f.primary)).To(gomega.Succeed())
		writeFixture(t, fallback, `{"cniVersion":"0.3.1","name":"fallback","plugins":[{"type":"bridge"}]}`)
		writeFixture(t, f.token, "test-token-3")
		tick()
		requireRunning(t, done)
		g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))
		g.Expect(readFixture(t, kubePath)).To(gomega.ContainSubstring("test-token-3"))

		// A restored primary at a newer version still cannot publish while the
		// destination is blocked: the last good config stays in place.
		writeFixture(t, f.primary, testPrimaryV100)
		g.Expect(os.Mkdir(conflistPath, 0755)).To(gomega.Succeed())
		tick()
		requireRunning(t, done)
		g.Expect(readFixture(t, confPath)).To(gomega.Equal(initialConf))
		g.Expect(os.Remove(conflistPath)).To(gomega.Succeed())

		// With the destination writable again, regeneration proceeds even
		// though the token file is missing.
		g.Expect(os.Remove(f.token)).To(gomega.Succeed())
		tick()
		requireRunning(t, done)

		expectMissing(t, confPath)
		var generated struct {
			CNIVersion string `json:"cniVersion"`
			Plugins    []struct {
				Type      string `json:"type"`
				Delegates []struct {
					CNIVersion string `json:"cniVersion"`
					Name       string `json:"name"`
				} `json:"delegates"`
			} `json:"plugins"`
		}
		g.Expect(json.Unmarshal([]byte(readFixture(t, conflistPath)), &generated)).To(gomega.Succeed())
		g.Expect(generated.CNIVersion).To(gomega.Equal("1.0.0"))
		g.Expect(generated.Plugins).To(gomega.HaveLen(1))
		g.Expect(generated.Plugins[0].Type).To(gomega.Equal("multus"))
		g.Expect(generated.Plugins[0].Delegates).To(gomega.HaveLen(1))
		g.Expect(generated.Plugins[0].Delegates[0].Name).To(gomega.Equal("primary"))
		g.Expect(generated.Plugins[0].Delegates[0].CNIVersion).To(gomega.Equal("1.0.0"))

		// Restoring the token and cancelling runs the original cleanup.
		writeFixture(t, f.token, "test-token-4")
		cancel()
		<-done
		expectMissing(t, confPath)
		expectMissing(t, conflistPath)
	})
}

func TestRunKeepsPublishedHashWhenObsoleteRemovalFails(t *testing.T) {
	f := newRunFixture(t)
	writeFixture(t, f.primary, testPrimaryV031)
	f.opt.CleanupConfigOnExit = true

	synctest.Test(t, func(t *testing.T) {
		cancel, done := f.start(t)
		defer cancel()
		g := gomega.NewWithT(t)

		active := filepath.Join(f.opt.CNIConfDir, "00-multus.conf")
		obsolete := filepath.Join(f.opt.CNIConfDir, "00-multus.conflist")
		blocker := filepath.Join(obsolete, "blocker")
		original := readFixture(t, active)
		g.Expect(os.Mkdir(obsolete, 0700)).To(gomega.Succeed())
		writeFixture(t, blocker, "keep the directory nonempty")

		writeFixture(t, f.primary, `{"cniVersion":"0.3.1","name":"updated-primary","plugins":[{"type":"bridge"}]}`)
		tick()
		requireRunning(t, done)
		g.Expect(readFixture(t, active)).To(gomega.ContainSubstring("updated-primary"))

		// Cleanup is still blocked, but the watcher must notice the rollback.
		writeFixture(t, f.primary, testPrimaryV031)
		tick()
		requireRunning(t, done)
		g.Expect(readFixture(t, active)).To(gomega.Equal(original))

		// Retry the pending removal without requiring another primary edit.
		g.Expect(os.Remove(blocker)).To(gomega.Succeed())
		tick()
		expectMissing(t, obsolete)
		g.Expect(readFixture(t, active)).To(gomega.Equal(original))
	})
}

func TestCreateMultusConfigKeepsExplicitVersionPin(t *testing.T) {
	f := newRunFixture(t)
	writeFixture(t, f.primary, testPrimaryV100)

	g := gomega.NewWithT(t)
	sentinel := filepath.Join(f.opt.CNIConfDir, "00-multus.conf")
	writeFixture(t, sentinel, "sentinel")

	f.opt.CNIVersion = "0.3.1"
	err := f.opt.createMultusConfig(&multusConfigState{})
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring(`Multus cni version is "0.3.1"`))
	g.Expect(readFixture(t, sentinel)).To(gomega.Equal("sentinel"))
	expectMissing(t, filepath.Join(f.opt.CNIConfDir, "00-multus.conflist"))
}

func TestCreateMultusConfigRetriesSourceRenameAfterPublication(t *testing.T) {
	f := newRunFixture(t)
	writeFixture(t, f.primary, testPrimaryV031)
	f.opt.RenameConfFile = true
	g := gomega.NewWithT(t)
	oldSource := f.primary + ".old"
	g.Expect(os.Mkdir(oldSource, 0700)).To(gomega.Succeed())

	var config multusConfigState
	g.Expect(f.opt.createMultusConfig(&config)).To(gomega.HaveOccurred())
	active := filepath.Join(f.opt.CNIConfDir, "00-multus.conf")
	before, err := os.Stat(active)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	g.Expect(os.Remove(oldSource)).To(gomega.Succeed())
	g.Expect(f.opt.createMultusConfig(&config)).To(gomega.Succeed())
	expectMissing(t, f.primary)
	g.Expect(readFixture(t, oldSource)).To(gomega.Equal(testPrimaryV031))
	after, err := os.Stat(active)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(os.SameFile(before, after)).To(gomega.BeTrue(), "retry must not republish the config")
}

func TestCreateMultusConfigRenamesNewSourceWithoutRepublishing(t *testing.T) {
	f := newRunFixture(t)
	writeFixture(t, f.primary, testPrimaryV031)
	f.opt.RenameConfFile = true
	g := gomega.NewWithT(t)
	g.Expect(os.Mkdir(f.primary+".old", 0700)).To(gomega.Succeed())

	var config multusConfigState
	g.Expect(f.opt.createMultusConfig(&config)).To(gomega.HaveOccurred())
	active := filepath.Join(f.opt.CNIConfDir, "00-multus.conf")
	before, err := os.Stat(active)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// The new first source has the same contents as the published config.
	newSource := filepath.Join(f.opt.MultusAutoconfigDir, "05-primary.conflist")
	writeFixture(t, newSource, testPrimaryV031)
	g.Expect(f.opt.createMultusConfig(&config)).To(gomega.Succeed())
	expectMissing(t, newSource)
	g.Expect(readFixture(t, newSource+".old")).To(gomega.Equal(testPrimaryV031))
	g.Expect(readFixture(t, f.primary)).To(gomega.Equal(testPrimaryV031))
	after, err := os.Stat(active)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(os.SameFile(before, after)).To(gomega.BeTrue(), "source change must not republish identical config")
}
