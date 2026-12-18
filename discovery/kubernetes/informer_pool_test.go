// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kubernetes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apiv1 "k8s.io/api/core/v1"
	disv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/apimachinery/pkg/watch"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

type actionCounter struct {
	mu      sync.Mutex
	lists   map[string]int
	watches map[string]int
}

func newActionCounter(clientset *fake.Clientset) *actionCounter {
	ac := &actionCounter{
		lists:   make(map[string]int),
		watches: make(map[string]int),
	}
	clientset.PrependReactor("list", "*", func(action kubetesting.Action) (bool, runtime.Object, error) {
		ac.mu.Lock()
		ac.lists[action.GetResource().Resource]++
		ac.mu.Unlock()
		return false, nil, nil
	})
	clientset.PrependWatchReactor("*", func(action kubetesting.Action) (bool, watch.Interface, error) {
		ac.mu.Lock()
		ac.watches[action.GetResource().Resource]++
		ac.mu.Unlock()
		return false, nil, nil
	})
	return ac
}

func (ac *actionCounter) listCount(resource string) int {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.lists[resource]
}

func (ac *actionCounter) watchCount(resource string) int {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.watches[resource]
}

func makeSharedFakeDiscovery(
	clientset kubernetes.Interface,
	clientKey string,
	pool *InformerPool,
	role Role,
	nsDiscovery NamespaceDiscovery,
	selectors []SelectorConfig,
	attachMetadata AttachMetadataConfig,
) (*Discovery, *kubernetesMetrics) {
	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	metrics := newDiscovererMetrics(reg, refreshMetrics)
	if err := metrics.Register(); err != nil {
		panic(err)
	}
	kubeMetrics := metrics.(*kubernetesMetrics)

	return &Discovery{
		client:             clientset,
		clientKey:          clientKey,
		pool:               pool,
		logger:             promslog.NewNopLogger(),
		role:               role,
		namespaceDiscovery: &nsDiscovery,
		discoverers:        make([]discovery.Discoverer, 0),
		selectors:          mapSelector(selectors),
		ownNamespace:       "own-ns",
		attachMetadata:     attachMetadata,
		metrics:            kubeMetrics,
	}, kubeMetrics
}

type runningDiscoverer struct {
	d      *Discovery
	cancel context.CancelFunc
	done   chan struct{}

	mu  sync.Mutex
	tgs map[string]*targetgroup.Group
}

func startRunningDiscoverer(t *testing.T, d *Discovery) *runningDiscoverer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan []*targetgroup.Group, 64)
	rd := &runningDiscoverer{
		d:      d,
		cancel: cancel,
		done:   make(chan struct{}),
		tgs:    make(map[string]*targetgroup.Group),
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			select {
			case <-ctx.Done():
				return
			case groups := <-ch:
				rd.mu.Lock()
				for _, tg := range groups {
					if tg == nil {
						continue
					}
					if len(tg.Targets) == 0 {
						delete(rd.tgs, tg.Source)
					} else {
						cp := *tg
						rd.tgs[tg.Source] = &cp
					}
				}
				rd.mu.Unlock()
			}
		}
	}()

	go func() {
		d.Run(ctx, ch)
		cancel()
		<-readDone
		close(rd.done)
	}()

	t.Cleanup(func() {
		rd.stop()
	})

	require.Eventually(t, func() bool {
		d.RLock()
		n := len(d.discoverers)
		d.RUnlock()
		return n > 0 && d.hasSynced()
	}, 10*time.Second, 10*time.Millisecond)

	return rd
}

func (rd *runningDiscoverer) stop() {
	rd.cancel()
	<-rd.done
}

func (rd *runningDiscoverer) snapshot() map[string]*targetgroup.Group {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	out := make(map[string]*targetgroup.Group, len(rd.tgs))
	for k, v := range rd.tgs {
		cp := *v
		out[k] = &cp
	}
	return out
}

func (p *InformerPool) entryCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

func makeTestPod(namespace, name, ip, nodeName string, port int32) *apiv1.Pod {
	return &apiv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("uid-" + namespace + "-" + name),
			Labels: map[string]string{
				"app": name,
			},
		},
		Spec: apiv1.PodSpec{
			NodeName: nodeName,
			Containers: []apiv1.Container{
				{
					Name:  "metrics",
					Image: "prom/app:latest",
					Ports: []apiv1.ContainerPort{
						{
							Name:          "http-metrics",
							Protocol:      apiv1.ProtocolTCP,
							ContainerPort: port,
						},
					},
				},
			},
		},
		Status: apiv1.PodStatus{
			Phase:  apiv1.PodRunning,
			PodIP:  ip,
			HostIP: "10.0.0.1",
		},
	}
}

func TestInformerPoolSharesSixEquivalentPodWatches(t *testing.T) {
	pod1 := makeTestPod("default", "pod-1", "10.1.0.1", "node-1", 8080)
	pod2 := makeTestPod("kube-system", "pod-2", "10.1.0.2", "node-2", 9090)

	clientset := fake.NewClientset(pod1, pod2)
	fakeDisc, _ := clientset.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.FakedServerVersion = &version.Info{GitVersion: "v1.28.0"}
	counter := newActionCounter(clientset)

	pool := NewInformerPool()
	const numJobs = 6
	runners := make([]*runningDiscoverer, numJobs)
	for i := range numJobs {
		d, _ := makeSharedFakeDiscovery(
			clientset,
			"cluster-a",
			pool,
			RolePod,
			NamespaceDiscovery{},
			nil,
			AttachMetadataConfig{},
		)
		runners[i] = startRunningDiscoverer(t, d)
	}

	for i := range numJobs {
		require.Eventually(t, func() bool {
			return len(runners[i].snapshot()) == 2
		}, 10*time.Second, 10*time.Millisecond)
	}

	baseline := runners[0].snapshot()
	for i := 1; i < numJobs; i++ {
		requireTargetGroups(t, baseline, runners[i].snapshot())
	}

	require.Equal(t, 1, counter.listCount("pods"))
	require.Equal(t, 1, counter.watchCount("pods"))
	require.Equal(t, 1, pool.entryCount())

	// Stopping 5 of the 6 consumers must keep the shared watch active for the remaining consumer.
	for i := range numJobs - 1 {
		runners[i].stop()
	}
	require.Equal(t, 1, pool.entryCount())

	pod3 := makeTestPod("default", "pod-3", "10.1.0.3", "node-1", 8081)
	_, err := clientset.CoreV1().Pods("default").Create(context.Background(), pod3, metav1.CreateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return len(runners[numJobs-1].snapshot()) == 3
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, counter.listCount("pods"))
	require.Equal(t, 1, counter.watchCount("pods"))

	// Stopping the last consumer stops and evicts the pooled informer.
	runners[numJobs-1].stop()
	require.Equal(t, 0, pool.entryCount())

	// A new consumer after eviction starts a fresh watch.
	dNext, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{},
		nil,
		AttachMetadataConfig{},
	)
	rNext := startRunningDiscoverer(t, dNext)
	require.Eventually(t, func() bool {
		return len(rNext.snapshot()) == 3
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 2, counter.listCount("pods"))
	require.Equal(t, 2, counter.watchCount("pods"))
	rNext.stop()
	require.Equal(t, 0, pool.entryCount())
}

func TestInformerPoolLateJoinerAndDynamicIndexersAcrossRoles(t *testing.T) {
	isController := true
	node := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-1",
			Labels: map[string]string{"topology.kubernetes.io/zone": "us-central1-a"},
		},
	}
	ns := &apiv1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "default",
			Labels: map[string]string{"team": "observability"},
		},
	}
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-75d8b",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "apps/v1",
					Kind:       "Deployment",
					Name:       "web",
					Controller: &isController,
				},
			},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "batch-1",
			Namespace: "default",
		},
	}
	pod := makeTestPod("default", "web-75d8b-abc", "10.2.0.10", "node-1", 8080)
	pod.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: "apps/v1",
			Kind:       "ReplicaSet",
			Name:       "web-75d8b",
			Controller: &isController,
		},
	}
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web",
			Namespace: "default",
		},
		Spec: apiv1.ServiceSpec{
			Type:      apiv1.ServiceTypeClusterIP,
			ClusterIP: "10.96.0.10",
			Ports: []apiv1.ServicePort{
				{Name: "http-metrics", Port: 80, Protocol: apiv1.ProtocolTCP},
			},
		},
	}
	portName := "http-metrics"
	portNum := int32(8080)
	proto := apiv1.ProtocolTCP
	eps := &disv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-slice-1",
			Namespace: "default",
			Labels: map[string]string{
				disv1.LabelServiceName: "web",
			},
		},
		AddressType: disv1.AddressTypeIPv4,
		Ports: []disv1.EndpointPort{
			{Name: &portName, Port: &portNum, Protocol: &proto},
		},
		Endpoints: []disv1.Endpoint{
			{
				Addresses: []string{"10.2.0.10"},
				TargetRef: &apiv1.ObjectReference{
					Kind:      "Pod",
					Namespace: "default",
					Name:      pod.Name,
				},
			},
		},
	}

	clientset := fake.NewClientset(node, ns, rs, job, pod, svc, eps)
	fakeDisc, _ := clientset.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.FakedServerVersion = &version.Info{GitVersion: "v1.28.0"}
	counter := newActionCounter(clientset)

	pool := NewInformerPool()

	// Start RoleEndpointSlice first: it acquires the Pod informer with no Pod indexers.
	dSlice, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RoleEndpointSlice,
		NamespaceDiscovery{Names: []string{"default"}},
		nil,
		AttachMetadataConfig{},
	)
	rSlice := startRunningDiscoverer(t, dSlice)
	require.Eventually(t, func() bool {
		return len(rSlice.snapshot()) == 1
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, counter.listCount("pods"))
	require.Equal(t, 1, counter.watchCount("pods"))

	// Now join late with RolePod and attach_metadata enabled: this reuses the
	// already-running Pod informer and dynamically adds node, namespace,
	// replicaset, and job indexers.
	dPod, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		nil,
		AttachMetadataConfig{
			Node:      true,
			Namespace: true,
			PodMetadataConfig: PodMetadataConfig{
				Deployment: true,
				Job:        true,
			},
		},
	)
	rPod := startRunningDiscoverer(t, dPod)
	require.Eventually(t, func() bool {
		snap := rPod.snapshot()
		tg := snap["pod/default/web-75d8b-abc"]
		if tg == nil || len(tg.Targets) == 0 {
			return false
		}
		return tg.Labels[model.LabelName("__meta_kubernetes_pod_node_name")] == "node-1" &&
			tg.Labels[model.LabelName("__meta_kubernetes_node_label_topology_kubernetes_io_zone")] == "us-central1-a" &&
			tg.Labels[model.LabelName("__meta_kubernetes_namespace_label_team")] == "observability" &&
			tg.Labels[model.LabelName("__meta_kubernetes_pod_controller_kind")] == "ReplicaSet" &&
			tg.Labels[model.LabelName("__meta_kubernetes_pod_controller_name")] == "web-75d8b" &&
			tg.Labels[model.LabelName("__meta_kubernetes_pod_deployment_name")] == "web"
	}, 10*time.Second, 10*time.Millisecond)

	// Pod informer was shared between RoleEndpointSlice and RolePod!
	require.Equal(t, 1, counter.listCount("pods"))
	require.Equal(t, 1, counter.watchCount("pods"))

	// Updating Node labels triggers the dynamically registered nodeIndex on the shared Pod informer.
	nodeUpdated := node.DeepCopy()
	nodeUpdated.Labels["topology.kubernetes.io/zone"] = "us-central1-b"
	_, err := clientset.CoreV1().Nodes().Update(context.Background(), nodeUpdated, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		tg := rPod.snapshot()["pod/default/web-75d8b-abc"]
		return tg != nil && tg.Labels[model.LabelName("__meta_kubernetes_node_label_topology_kubernetes_io_zone")] == "us-central1-b"
	}, 10*time.Second, 10*time.Millisecond)

	rSlice.stop()
	rPod.stop()
	require.Equal(t, 0, pool.entryCount())
}

func TestInformerPoolIsolationAndSelectorCanonicalization(t *testing.T) {
	pod := makeTestPod("default", "pod-1", "10.1.0.1", "node-1", 8080)
	clientset := fake.NewClientset(pod)
	fakeDisc, _ := clientset.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.FakedServerVersion = &version.Info{GitVersion: "v1.28.0"}
	counter := newActionCounter(clientset)

	pool := NewInformerPool()

	// Equivalent label selectors in different order should share a single informer.
	d1, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		[]SelectorConfig{{Role: RolePod, Label: "b=2,a=1"}},
		AttachMetadataConfig{},
	)
	d2, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		[]SelectorConfig{{Role: RolePod, Label: "a=1,b=2"}},
		AttachMetadataConfig{},
	)
	r1 := startRunningDiscoverer(t, d1)
	r2 := startRunningDiscoverer(t, d2)
	require.Equal(t, 1, counter.listCount("pods"))

	// Different selector must NOT share.
	dDiffSel, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		[]SelectorConfig{{Role: RolePod, Label: "a=1"}},
		AttachMetadataConfig{},
	)
	rDiffSel := startRunningDiscoverer(t, dDiffSel)
	require.Equal(t, 2, counter.listCount("pods"))

	// Different namespace scope must NOT share.
	dDiffNS, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-a",
		pool,
		RolePod,
		NamespaceDiscovery{},
		[]SelectorConfig{{Role: RolePod, Label: "a=1,b=2"}},
		AttachMetadataConfig{},
	)
	rDiffNS := startRunningDiscoverer(t, dDiffNS)
	require.Equal(t, 3, counter.listCount("pods"))

	// Different client identity must NOT share.
	dDiffClient, _ := makeSharedFakeDiscovery(
		clientset,
		"cluster-b",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		[]SelectorConfig{{Role: RolePod, Label: "a=1,b=2"}},
		AttachMetadataConfig{},
	)
	rDiffClient := startRunningDiscoverer(t, dDiffClient)
	require.Equal(t, 4, counter.listCount("pods"))

	// Empty clientKey (uncomparable client) must NOT share even with another empty clientKey.
	dUnknown1, _ := makeSharedFakeDiscovery(
		clientset,
		"",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		nil,
		AttachMetadataConfig{},
	)
	dUnknown2, _ := makeSharedFakeDiscovery(
		clientset,
		"",
		pool,
		RolePod,
		NamespaceDiscovery{Names: []string{"default"}},
		nil,
		AttachMetadataConfig{},
	)
	rUnknown1 := startRunningDiscoverer(t, dUnknown1)
	rUnknown2 := startRunningDiscoverer(t, dUnknown2)
	require.Equal(t, 6, counter.listCount("pods"))

	r1.stop()
	r2.stop()
	rDiffSel.stop()
	rDiffNS.stop()
	rDiffClient.stop()
	rUnknown1.stop()
	rUnknown2.stop()
	require.Equal(t, 0, pool.entryCount())
}

func TestInformerPoolWatchFailuresCountFanOut(t *testing.T) {
	clientset := fake.NewClientset()
	fakeDisc, _ := clientset.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.FakedServerVersion = &version.Info{GitVersion: "v1.28.0"}

	var failWatch sync.Mutex
	shouldFailWatch := false
	fw := watch.NewFake()
	clientset.PrependWatchReactor("pods", func(kubetesting.Action) (bool, watch.Interface, error) {
		failWatch.Lock()
		fail := shouldFailWatch
		failWatch.Unlock()
		if fail {
			return true, nil, apierrors.NewUnauthorized("unauthorized")
		}
		return true, fw, nil
	})

	pool := NewInformerPool()
	d1, m1 := makeSharedFakeDiscovery(clientset, "cluster-a", pool, RolePod, NamespaceDiscovery{}, nil, AttachMetadataConfig{})
	d2, m2 := makeSharedFakeDiscovery(clientset, "cluster-a", pool, RolePod, NamespaceDiscovery{}, nil, AttachMetadataConfig{})

	r1 := startRunningDiscoverer(t, d1)
	r2 := startRunningDiscoverer(t, d2)

	before1 := prom_testutil.ToFloat64(m1.failuresCount)
	before2 := prom_testutil.ToFloat64(m2.failuresCount)

	// Switch subsequent Watch calls to return Unauthorized and close the active watch stream;
	// reflector reconnects and invokes watchErrorHandler, fanning out to both active consumers.
	failWatch.Lock()
	shouldFailWatch = true
	failWatch.Unlock()
	fw.Stop()

	require.Eventually(t, func() bool {
		return prom_testutil.ToFloat64(m1.failuresCount) > before1 &&
			prom_testutil.ToFloat64(m2.failuresCount) > before2
	}, 10*time.Second, 10*time.Millisecond)

	r1.stop()
	r2.stop()
}

func TestBuildClientKeyCredentialIsolation(t *testing.T) {
	u, err := url.Parse("https://127.0.0.1:6443")
	require.NoError(t, err)

	base := func() *SDConfig {
		cfg := DefaultSDConfig
		cfg.APIServer = config.URL{URL: u}
		cfg.Role = RolePod
		return &cfg
	}

	newMetrics := func() discovery.DiscovererMetrics {
		reg := prometheus.NewRegistry()
		rm := discovery.NewRefreshMetrics(reg)
		m := newDiscovererMetrics(reg, rm)
		require.NoError(t, m.Register())
		return m
	}

	c1 := base()
	c1.HTTPClientConfig.BearerToken = "token-1"
	d1, err := New(promslog.NewNopLogger(), newMetrics(), c1)
	require.NoError(t, err)

	c1Same := base()
	c1Same.HTTPClientConfig.BearerToken = "token-1"
	d1Same, err := New(promslog.NewNopLogger(), newMetrics(), c1Same)
	require.NoError(t, err)

	c2 := base()
	c2.HTTPClientConfig.BearerToken = "token-2"
	d2, err := New(promslog.NewNopLogger(), newMetrics(), c2)
	require.NoError(t, err)

	require.NotEmpty(t, d1.clientKey)
	require.Equal(t, d1.clientKey, d1Same.clientKey)
	require.NotEqual(t, d1.clientKey, d2.clientKey)

	// Kubeconfig impersonation & credential differences must also produce distinct keys.
	dir := t.TempDir()
	writeKubeconfig := func(name, token, impersonateUser string) string {
		path := filepath.Join(dir, name)
		kc := clientcmdapi.NewConfig()
		kc.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:6443"}
		kc.AuthInfos["u"] = &clientcmdapi.AuthInfo{
			Token:       token,
			Impersonate: impersonateUser,
		}
		kc.Contexts["ctx"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
		kc.CurrentContext = "ctx"
		require.NoError(t, clientcmd.WriteToFile(*kc, path))
		return path
	}

	kc1 := &SDConfig{Role: RolePod, KubeConfig: writeKubeconfig("kc1", "tok-a", "")}
	kc1Dup := &SDConfig{Role: RolePod, KubeConfig: writeKubeconfig("kc1dup", "tok-a", "")}
	kcDiffToken := &SDConfig{Role: RolePod, KubeConfig: writeKubeconfig("kc2", "tok-b", "")}
	kcImpersonate := &SDConfig{Role: RolePod, KubeConfig: writeKubeconfig("kc3", "tok-a", "alice")}

	dkc1, err := New(promslog.NewNopLogger(), newMetrics(), kc1)
	require.NoError(t, err)
	dkc1Dup, err := New(promslog.NewNopLogger(), newMetrics(), kc1Dup)
	require.NoError(t, err)
	dkcDiffToken, err := New(promslog.NewNopLogger(), newMetrics(), kcDiffToken)
	require.NoError(t, err)
	dkcImpersonate, err := New(promslog.NewNopLogger(), newMetrics(), kcImpersonate)
	require.NoError(t, err)

	require.NotEmpty(t, dkc1.clientKey)
	require.Equal(t, dkc1.clientKey, dkc1Dup.clientKey)
	require.NotEqual(t, dkc1.clientKey, dkcDiffToken.clientKey)
	require.NotEqual(t, dkc1.clientKey, dkcImpersonate.clientKey)

	// BearerTokenFile rotation / modification updates file fingerprint.
	tokFile := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(tokFile, []byte("v1"), 0o600))
	cFile1 := base()
	cFile1.HTTPClientConfig.BearerTokenFile = tokFile
	dFile1, err := New(promslog.NewNopLogger(), newMetrics(), cFile1)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(tokFile, []byte("v2-longer"), 0o600))
	dFile2, err := New(promslog.NewNopLogger(), newMetrics(), cFile1)
	require.NoError(t, err)
	require.NotEqual(t, dFile1.clientKey, dFile2.clientKey)
}

func TestDiscoveryManagerSharesPodInformerAcrossDistinctConfigs(t *testing.T) {
	var podLists, podWatches int
	var mu sync.Mutex

	podList := &apiv1.PodList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items: []apiv1.Pod{
			*makeTestPod("default", "pod-1", "10.3.0.1", "node-1", 8080),
		},
	}
	nodeList := &apiv1.NodeList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"},
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items: []apiv1.Node{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "node-1",
					Labels: map[string]string{"role": "worker"},
				},
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "true" {
			if r.URL.Path == "/api/v1/pods" {
				mu.Lock()
				podWatches++
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/pods":
			mu.Lock()
			podLists++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(podList)
		case "/api/v1/nodes":
			_ = json.NewEncoder(w).Encode(nodeList)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	apiURL, err := url.Parse(srv.URL)
	require.NoError(t, err)

	// Two non-identical SDConfigs (different AttachMetadata, so discovery.Manager
	// creates two separate Providers) that watch the same cluster-wide Pods.
	cfg1 := DefaultSDConfig
	cfg1.APIServer = config.URL{URL: apiURL}
	cfg1.Role = RolePod

	cfg2 := DefaultSDConfig
	cfg2.APIServer = config.URL{URL: apiURL}
	cfg2.Role = RolePod
	cfg2.AttachMetadata = AttachMetadataConfig{Node: true}

	ctx, cancel := context.WithCancel(context.Background())
	mgrDone := make(chan error, 1)
	reg := prometheus.NewRegistry()
	sdMetrics, err := discovery.CreateAndRegisterSDMetrics(reg)
	require.NoError(t, err)

	mgr := discovery.NewManager(ctx, promslog.NewNopLogger(), reg, sdMetrics, discovery.Updatert(50*time.Millisecond))
	go func() {
		mgrDone <- mgr.Run()
	}()

	var latestMu sync.Mutex
	var latest map[string][]*targetgroup.Group
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		for {
			select {
			case <-ctx.Done():
				return
			case m, ok := <-mgr.SyncCh():
				if !ok {
					return
				}
				latestMu.Lock()
				latest = m
				latestMu.Unlock()
			}
		}
	}()

	require.NoError(t, mgr.ApplyConfig(map[string]discovery.Configs{
		"job-a": {&cfg1},
		"job-b": {&cfg2},
	}))

	require.Eventually(t, func() bool {
		latestMu.Lock()
		defer latestMu.Unlock()
		return len(latest["job-a"]) == 1 && len(latest["job-b"]) == 1 &&
			latest["job-b"][0].Labels[model.LabelName("__meta_kubernetes_node_label_role")] == "worker"
	}, 10*time.Second, 20*time.Millisecond)

	mu.Lock()
	gotLists := podLists
	gotWatches := podWatches
	mu.Unlock()
	require.Equal(t, 1, gotLists, "expected both jobs in discovery.Manager to share 1 Pod LIST")
	require.Equal(t, 1, gotWatches, "expected both jobs in discovery.Manager to share 1 Pod WATCH")

	cancel()
	<-syncDone
	<-mgrDone
}
