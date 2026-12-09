//go:build kwokcheck

package kwok_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/noderoll"
)

// envScale names the size of the cluster of TestKwokScale, as a share of
// the full size: 1 is 200 nodes, 5,040 pods, 60 namespaces, 200 budgets,
// and 300 Warning events.
const envScale = "REFRESH_KWOK_SCALE"

const (
	// scaleCommandLimit bounds one command of refresh on the large
	// cluster. A command that is quadratic in the pods or the budgets
	// takes longer.
	scaleCommandLimit = 20 * time.Second
	// scaleSnapshotLimit bounds one snapshot of the node observer.
	scaleSnapshotLimit = 5 * time.Second
	// scaleBuildLimit bounds each wait for the cluster to reach its size,
	// and the cleanup.
	scaleBuildLimit = 3 * time.Minute
	// scaleWorkers is how many requests of the test are in flight.
	scaleWorkers = 48
	// labelBudget is the label of a pod that names its budget.
	labelBudget = "budget"
)

// scaleShape is the size of the cluster of TestKwokScale.
type scaleShape struct {
	webNodes, apiNodes int
	namespaces         int
	podsPerNamespace   int
	events             int
}

// scaleOf returns the full size times the share of envScale.
func scaleOf(t *testing.T) scaleShape {
	t.Helper()
	share := 1.0
	if raw := os.Getenv(envScale); raw != "" {
		var err error
		if share, err = strconv.ParseFloat(raw, 64); err != nil || share <= 0 {
			t.Fatalf("%s=%q is not a share above 0", envScale, raw)
		}
	}
	of := func(full int) int { return max(1, int(float64(full)*share)) }
	return scaleShape{webNodes: of(150), apiNodes: of(50), namespaces: of(60), podsPerNamespace: 84, events: of(300)}
}

// scaleBudget is one budget of the large cluster and the pods under it.
type scaleBudget struct {
	namespace, name string
	pods            int
	// tight budgets need every pod, so they allow no disruption. The
	// others let two pods go.
	tight bool
	// apiOnly budgets have every pod on a node of api: a roll of web does
	// not meet them.
	apiOnly bool
}

func (b scaleBudget) id() string { return b.namespace + "/" + b.name }

// scalePlan lays out the budgets: four in every third namespace and three
// in the others, which is 200 in 60 namespaces. One budget in five is
// tight. The first budget of every second namespace is on api only.
func scalePlan(shape scaleShape) []scaleBudget {
	var out []scaleBudget
	for i := range shape.namespaces {
		groups := 3
		if i%3 == 0 {
			groups = 4
		}
		for k := range groups {
			pods := shape.podsPerNamespace / groups
			if k < shape.podsPerNamespace%groups {
				pods++
			}
			out = append(out, scaleBudget{
				namespace: fmt.Sprintf("kwokcheck-scale-%02d", i), name: fmt.Sprintf("b%d", k),
				pods: pods, tight: (i+k)%5 == 0, apiOnly: k == 0 && i%2 == 0,
			})
		}
	}
	return out
}

// scaleClient returns a client that does not pace its requests: the test
// makes thousands of objects.
func (c *cluster) scaleClient(t *testing.T, qps float32, burst int) kubernetes.Interface {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", c.kubeconfig)
	if err != nil {
		t.Fatalf("the config of %s: %v", c.kubeconfig, err)
	}
	cfg.QPS, cfg.Burst = qps, burst
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("the client of %s: %v", c.kubeconfig, err)
	}
	return client
}

// scaleEach calls do for 0 to n-1, scaleWorkers at once, and fails the
// test with the first error.
func scaleEach(t *testing.T, what string, n int, do func(i int) error) {
	t.Helper()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	next := make(chan int)
	for range scaleWorkers {
		wg.Go(func() {
			for i := range next {
				if err := do(i); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	if first != nil {
		t.Fatalf("%s: %v", what, first)
	}
}

// scaleCluster is the large cluster of TestKwokScale.
type scaleCluster struct {
	*cluster
	fast    kubernetes.Interface
	shape   scaleShape
	budgets []scaleBudget
	nodes   []string // web first, then api
}

// scaleBuild makes the large cluster and returns when every node is Ready
// and every budget counts its pods as healthy. It logs how long each part
// took. The pods are bound to their nodes as they are created, so the
// scheduler has nothing to do, and KWOK runs them.
func scaleBuild(t *testing.T, c *cluster) *scaleCluster {
	t.Helper()
	s := &scaleCluster{cluster: c, fast: c.scaleClient(t, -1, 0), shape: scaleOf(t)}
	s.budgets = scalePlan(s.shape)
	ctx := t.Context()
	t.Cleanup(func() { s.cleanup(t) })

	start := time.Now()
	for i := range s.shape.webNodes {
		s.nodes = append(s.nodes, fmt.Sprintf("web-%03d", i))
	}
	for i := range s.shape.apiNodes {
		s.nodes = append(s.nodes, fmt.Sprintf("api-%03d", i))
	}
	scaleEach(t, "creating the nodes", len(s.nodes), func(i int) error {
		n := node(strings.SplitN(s.nodes[i], "-", 2)[0], s.nodes[i])
		n.Annotations = map[string]string{annotationFake: "fake"}
		_, err := s.fast.CoreV1().Nodes().Create(ctx, n, metav1.CreateOptions{})
		return err
	})
	scaleEach(t, "creating the namespaces", s.shape.namespaces, func(i int) error {
		_, err := s.fast.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("kwokcheck-scale-%02d", i), Labels: owned(nil)},
		}, metav1.CreateOptions{})
		return err
	})
	t.Logf("%d nodes and %d namespaces created in %s", len(s.nodes), s.shape.namespaces, since(start))

	start = time.Now()
	pods := s.pods()
	scaleEach(t, "creating the pods", len(pods), func(i int) error {
		_, err := s.fast.CoreV1().Pods(pods[i].Namespace).Create(ctx, pods[i], metav1.CreateOptions{})
		return err
	})
	t.Logf("%d pods created in %s", len(pods), since(start))
	scaleEach(t, "creating the budgets", len(s.budgets), func(i int) error {
		b := s.budgets[i]
		// The pods have no controller, so a budget is a minAvailable
		// count: the disruption controller computes no other for them.
		spec := minAvailable(intstr.FromInt32(int32(b.pods - 2)))
		if b.tight {
			spec = minAvailable(intstr.FromInt32(int32(b.pods)))
		}
		spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{labelBudget: b.name}}
		_, err := s.fast.PolicyV1().PodDisruptionBudgets(b.namespace).Create(ctx, &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: b.name}, Spec: spec,
		}, metav1.CreateOptions{})
		return err
	})
	scaleEach(t, "creating the events", s.shape.events, func(i int) error {
		_, err := s.fast.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: fmt.Sprintf("scale-%03d", i), Labels: owned(nil)},
			InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: s.nodes[i%len(s.nodes)]},
			Type:           corev1.EventTypeWarning, Reason: "FailedDraining", Message: "cannot evict a pod", LastTimestamp: metav1.Now(),
		}, metav1.CreateOptions{})
		return err
	})
	s.settle(t)
	t.Logf("every pod runs and every budget counts its pods %s after the pods were created", since(start))
	return s
}

// since is the time since start, in milliseconds.
func since(start time.Time) time.Duration { return time.Since(start).Round(time.Millisecond) }

// pods returns the pods of the plan. The pods of a budget go to the nodes
// in turn: to those of api for a budget that is on api only, and to all
// of them otherwise.
func (s *scaleCluster) pods() []*corev1.Pod {
	var out []*corev1.Pod
	turn := 0
	for _, b := range s.budgets {
		nodes := s.nodes
		if b.apiOnly {
			nodes = s.nodes[s.shape.webNodes:]
		}
		for j := range b.pods {
			spec := podSpec("")
			spec.NodeSelector, spec.NodeName = nil, nodes[turn%len(nodes)]
			turn++
			out = append(out, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: b.namespace, Name: fmt.Sprintf("%s-%03d", b.name, j), Labels: map[string]string{labelBudget: b.name}},
				Spec:       spec,
			})
		}
	}
	return out
}

// settle returns when every node is Ready and the disruption controller
// counts every pod of every budget as healthy: KWOK then runs every pod.
func (s *scaleCluster) settle(t *testing.T) {
	t.Helper()
	want := map[string]int32{}
	for _, b := range s.budgets {
		want[b.id()] = int32(b.pods)
	}
	last := ""
	err := wait.PollUntilContextTimeout(t.Context(), 500*time.Millisecond, scaleBuildLimit, true, func(ctx context.Context) (bool, error) {
		nodes, err := s.fast.CoreV1().Nodes().List(ctx, ownedSelector)
		if err != nil {
			return false, err
		}
		ready := 0
		for i := range nodes.Items {
			if nodeReady(&nodes.Items[i]) {
				ready++
			}
		}
		budgets, err := s.fast.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		synced := 0
		for _, b := range budgets.Items {
			if b.Status.ObservedGeneration == b.Generation && b.Status.CurrentHealthy == want[b.Namespace+"/"+b.Name] && b.Status.ExpectedPods == b.Status.CurrentHealthy {
				synced++
			}
		}
		last = fmt.Sprintf("%d of %d nodes Ready, %d of %d budgets count their pods", ready, len(s.nodes), synced, len(s.budgets))
		return ready == len(s.nodes) && synced == len(s.budgets), nil
	})
	if err != nil {
		t.Fatalf("the cluster did not reach its size: %v (%s)", err, last)
	}
}

// cleanup deletes the large cluster, and returns when its namespaces are
// gone: the reset of the next test lists what each namespace of these
// checks holds, one request after the other.
func (s *scaleCluster) cleanup(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), scaleBuildLimit)
	defer cancel()
	start := time.Now()
	core := s.fast.CoreV1()
	var wg sync.WaitGroup
	for i := range s.shape.namespaces {
		wg.Go(func() {
			ns := fmt.Sprintf("kwokcheck-scale-%02d", i)
			_ = core.Pods(ns).DeleteCollection(ctx, now, metav1.ListOptions{})
			_ = s.fast.PolicyV1().PodDisruptionBudgets(ns).DeleteCollection(ctx, now, metav1.ListOptions{})
			if err := core.Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("deleting the namespace %s: %v", ns, err)
			}
		})
	}
	wg.Wait()
	if err := core.Events(metav1.NamespaceDefault).DeleteCollection(ctx, now, ownedSelector); err != nil {
		t.Errorf("deleting the events: %v", err)
	}
	if err := core.Nodes().DeleteCollection(ctx, now, ownedSelector); err != nil {
		t.Errorf("deleting the nodes: %v", err)
	}
	err := wait.PollUntilContextTimeout(ctx, 250*time.Millisecond, scaleBuildLimit, true, func(ctx context.Context) (bool, error) {
		namespaces, err := core.Namespaces().List(ctx, ownedSelector)
		if err != nil {
			return false, err
		}
		left := slices.ContainsFunc(namespaces.Items, func(ns corev1.Namespace) bool { return strings.HasPrefix(ns.Name, "kwokcheck-scale-") })
		return !left, nil
	})
	if err != nil {
		t.Errorf("the namespaces of the large cluster did not go: %v", err)
	}
	t.Logf("the large cluster was deleted in %s", since(start))
}

// tight returns the budgets of the plan that allow no disruption: the ones
// with a pod on a node of web, and all of them. The pods of a budget go to
// the nodes in turn, so some budgets have every pod on api by their place
// in that turn too.
func (s *scaleCluster) tight() (onWeb, all []string) {
	isTight := map[string]bool{}
	for _, b := range s.budgets {
		if b.tight {
			isTight[b.id()] = true
			all = append(all, b.id())
		}
	}
	for _, pod := range s.pods() {
		id := pod.Namespace + "/" + pod.Labels[labelBudget]
		if isTight[id] && strings.HasPrefix(pod.Spec.NodeName, web+"-") && !slices.Contains(onWeb, id) {
			onWeb = append(onWeb, id)
		}
	}
	slices.Sort(onWeb)
	slices.Sort(all)
	return onWeb, all
}

// scaleRequest is one request that refresh sent to the Kubernetes API.
type scaleRequest struct {
	method, path, query string
	status              int
	// bytes is the size of the answer as it was sent, which is compressed
	// when encoding says so.
	bytes    int
	encoding string
	took     time.Duration
}

// scaleProxy is an HTTP proxy in front of the API server that records
// each request. It ends the TLS of refresh itself and makes its own
// connection to the API server, with the credentials of the kubeconfig of
// the cluster. The TCP proxy of the chaos tests cannot count a request:
// it sees only the bytes of a TLS connection.
type scaleProxy struct {
	server     *httptest.Server
	kubeconfig string

	mu       sync.Mutex
	requests []scaleRequest
}

// scaleMeter counts the bytes of an answer.
type scaleMeter struct {
	http.ResponseWriter
	status, bytes int
}

func (m *scaleMeter) WriteHeader(status int) {
	m.status = status
	m.ResponseWriter.WriteHeader(status)
}

func (m *scaleMeter) Write(p []byte) (int, error) {
	n, err := m.ResponseWriter.Write(p)
	m.bytes += n
	return n, err
}

// Flush lets the reverse proxy send a part of an answer at once.
func (m *scaleMeter) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// newScaleProxy starts the proxy and writes a kubeconfig whose server it
// is. It stops when the test ends.
func (c *cluster) newScaleProxy(t *testing.T) *scaleProxy {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", c.kubeconfig)
	if err != nil {
		t.Fatalf("the config of %s: %v", c.kubeconfig, err)
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatalf("the transport to %s: %v", cfg.Host, err)
	}
	target, err := url.Parse(cfg.Host)
	if err != nil {
		t.Fatalf("the API server %q: %v", cfg.Host, err)
	}
	p := &scaleProxy{}
	forward := httputil.NewSingleHostReverseProxy(target)
	forward.Transport, forward.FlushInterval = transport, -1
	p.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		meter := &scaleMeter{ResponseWriter: w, status: http.StatusOK}
		forward.ServeHTTP(meter, r)
		p.mu.Lock()
		p.requests = append(p.requests, scaleRequest{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, status: meter.status,
			bytes: meter.bytes, encoding: meter.Header().Get("Content-Encoding"), took: time.Since(start),
		})
		p.mu.Unlock()
	}))
	p.server.EnableHTTP2 = true
	p.server.StartTLS()
	t.Cleanup(p.server.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.server.Certificate().Raw})
	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters["kwok-counted"] = &clientcmdapi.Cluster{Server: p.server.URL, CertificateAuthorityData: ca}
	kubeconfig.AuthInfos["kwok-counted"] = &clientcmdapi.AuthInfo{}
	kubeconfig.Contexts["kwok-counted"] = &clientcmdapi.Context{Cluster: "kwok-counted", AuthInfo: "kwok-counted"}
	kubeconfig.CurrentContext = "kwok-counted"
	p.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*kubeconfig, p.kubeconfig); err != nil {
		t.Fatalf("writing %s: %v", p.kubeconfig, err)
	}
	return p
}

// take returns the requests since the last call.
func (p *scaleProxy) take() []scaleRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.requests
	p.requests = nil
	return out
}

// onProxy is onKwok with the counting proxy between the command and the
// API server.
func (c *cluster) onProxy(t *testing.T, p *scaleProxy) *cmdtest.Fake {
	t.Helper()
	e := cmdtest.NewFake(t, newWorld(p.server.URL), region)
	t.Setenv("KUBECONFIG", p.kubeconfig)
	e.Factory.Now = time.Now
	return e
}

// scaleRun runs one command of refresh through the counting proxy. It
// logs the time, and the requests by path with the size of the largest
// answer, and fails the test when the command took longer than
// scaleCommandLimit or a request failed. It returns the fake, for what
// the command printed, and the error of the run.
func (s *scaleCluster) scaleRun(t *testing.T, p *scaleProxy, args ...string) (*cmdtest.Fake, error) {
	t.Helper()
	e := s.onProxy(t, p)
	p.take()
	start := time.Now()
	err := e.Run(cmdutiltest.Context(t), args...)
	took := time.Since(start)
	requests := p.take()
	if took > scaleCommandLimit {
		t.Errorf("%v took %s, more than %s", args, took.Round(time.Millisecond), scaleCommandLimit)
	}
	type group struct {
		count, limited, largest int
		slowest                 time.Duration
		encoding                string
	}
	groups := map[string]*group{}
	total := 0
	for _, r := range requests {
		// The pod lists of the namespaces are one line.
		path := r.method + " " + r.path
		if strings.HasPrefix(r.path, "/api/v1/namespaces/kwokcheck-scale-") {
			path = r.method + " /api/v1/namespaces/kwokcheck-scale-*/" + r.path[strings.LastIndex(r.path, "/")+1:]
		}
		g := groups[path]
		if g == nil {
			g = &group{}
			groups[path] = g
		}
		g.count++
		total += r.bytes
		if strings.Contains(r.query, "limit=") {
			g.limited++
		}
		if r.bytes >= g.largest {
			g.largest, g.encoding = r.bytes, r.encoding
		}
		g.slowest = max(g.slowest, r.took)
		// A KWOK cluster has no metrics-server: that list is a 404.
		if r.status >= http.StatusBadRequest && !strings.HasPrefix(r.path, "/apis/metrics.k8s.io/") {
			t.Errorf("%v: %s %s?%s answered %d", args, r.method, r.path, r.query, r.status)
		}
	}
	t.Logf("%v: exit %d in %s, %d Kubernetes requests, %d bytes of answers", args, cmdutil.ExitCode(err), took.Round(time.Millisecond), len(requests), total)
	for _, path := range slices.Sorted(maps.Keys(groups)) {
		g := groups[path]
		t.Logf("  %3d x %s: %d with a limit, largest answer %d bytes (%q), slowest %s", g.count, path, g.limited, g.largest, g.encoding, g.slowest.Round(time.Millisecond))
	}
	return e, err
}

// scaleRefused asks the eviction API, with a dry run, about every pod of
// the large cluster, scaleWorkers at once. It returns the budgets of the
// pods that the API refuses on the nodes of web, and on any node.
func (s *scaleCluster) scaleRefused(t *testing.T) (onWeb, anywhere []string) {
	t.Helper()
	ctx := t.Context()
	var pods []corev1.Pod
	opts := metav1.ListOptions{LabelSelector: labelBudget, Limit: 1000}
	for {
		page, err := s.fast.CoreV1().Pods("").List(ctx, opts)
		if err != nil {
			t.Fatalf("listing the pods: %v", err)
		}
		pods = append(pods, page.Items...)
		if opts.Continue = page.Continue; opts.Continue == "" {
			break
		}
	}
	var mu sync.Mutex
	onWebSet, all := map[string]bool{}, map[string]bool{}
	scaleEach(t, "asking the eviction API", len(pods), func(i int) error {
		pod := &pods[i]
		err := s.fast.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
			Body(&policyv1.Eviction{
				TypeMeta:      metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
				ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
				DeleteOptions: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
			}).MaxRetries(0).Do(ctx).Error()
		switch {
		case err == nil:
			return nil
		case !apierrors.IsTooManyRequests(err):
			return fmt.Errorf("evicting %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		budget := pod.Namespace + "/" + pod.Labels[labelBudget]
		mu.Lock()
		defer mu.Unlock()
		all[budget] = true
		if strings.HasPrefix(pod.Spec.NodeName, web+"-") {
			onWebSet[budget] = true
		}
		return nil
	})
	t.Logf("the eviction API answered for %d pods, every pod of the cluster", len(pods))
	return slices.Sorted(maps.Keys(onWebSet)), slices.Sorted(maps.Keys(all))
}

// TestKwokScale runs refresh against a large cluster: by default 200
// nodes, 5,040 pods in 60 namespaces, 200 budgets, and 300 Warning events
// (REFRESH_KWOK_SCALE is a share of that). It checks four things.
//
// A command stays under scaleCommandLimit, with the number of requests
// and the size of the answers in the log.
//
// The gate is right at this size: the budgets that the DrainBlockers check
// names are the budgets of the pods that the eviction API refuses, on web
// for a roll of web and on every node for "cluster describe".
//
// The log says which list requests have a limit. refresh pages no list of
// the health checks today, and "nodegroup describe --show-workloads" reads
// every pod of the cluster in one answer.
//
// The node observer fills the caches of its watches of a nodegroup of 150
// nodes within noderoll.SyncLimit, and a snapshot is fast, also while
// nodes drain.
func TestKwokScale(t *testing.T) {
	started := time.Now()
	c := connect(t)
	s := scaleBuild(t, c)
	c.addSystemPods("dns", web, 2, true)
	proxy := c.newScaleProxy(t)

	start := time.Now()
	refusedOnWeb, refusedAnywhere := s.scaleRefused(t)
	t.Logf("the eviction API refuses pods of %d budgets on web and of %d budgets in the cluster, asked in %s", len(refusedOnWeb), len(refusedAnywhere), since(start))
	tightOnWeb, tight := s.tight()
	if diff := cmp.Diff(tightOnWeb, refusedOnWeb); diff != "" {
		t.Errorf("the budgets that the eviction API refuses on web (-the plan of the test +the API):\n%s", diff)
	}
	if diff := cmp.Diff(tight, refusedAnywhere); diff != "" {
		t.Errorf("the budgets that the eviction API refuses (-the plan of the test +the API):\n%s", diff)
	}

	t.Run("the gate of a roll", func(t *testing.T) {
		e, err := s.scaleRun(t, proxy, "nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json")
		var doc apidoc.Plan
		decode(t, e, &doc)
		if len(doc.Clusters) != 1 || doc.Clusters[0].Gate == nil {
			t.Fatalf("the plan has no gate for one cluster (the run: %v)\n%s", err, e.Err)
		}
		gate := doc.Clusters[0].Gate
		if exit := cmdutil.ExitCode(err); exit != exitcode.Blocked {
			t.Errorf("exit code = %d, want %d; the gate: %s", exit, exitcode.Blocked, gate.Decision)
		}
		for _, r := range kubeResults(gate) {
			if r.Outcome == apidoc.HealthUnreadable {
				t.Errorf("%s could not read: %s", r.Name, r.Message)
			}
		}
		if diff := cmp.Diff(refusedOnWeb, result(t, gate, "DrainBlockers").Findings); diff != "" {
			t.Errorf("the findings of DrainBlockers for a roll of web (-the eviction API +refresh):\n%s", diff)
		}
		if nodes := result(t, gate, "Nodes"); nodes.Outcome != apidoc.HealthPass {
			t.Errorf("Nodes = %s %q", nodes.Outcome, nodes.Message)
		}
	})
	t.Run("cluster describe --check-readiness", func(t *testing.T) {
		e, err := s.scaleRun(t, proxy, "cluster", "describe", clusterName, "--check-readiness", "-o", "json")
		var doc struct {
			Cluster struct {
				Health apidoc.Health `json:"health"`
			} `json:"cluster"`
		}
		decode(t, e, &doc)
		checks := doc.Cluster.Health.Checks
		i := slices.IndexFunc(checks, func(r apidoc.HealthResult) bool { return r.Name == "DrainBlockers" })
		if i < 0 {
			t.Fatalf("cluster describe has no DrainBlockers check (the run: %v): %+v", err, checks)
		}
		if diff := cmp.Diff(refusedAnywhere, checks[i].Findings); diff != "" {
			t.Errorf("the findings of DrainBlockers for the cluster (-the eviction API +refresh):\n%s", diff)
		}
	})
	t.Run("nodegroup describe --show-workloads", func(t *testing.T) {
		e, err := s.scaleRun(t, proxy, "nodegroup", "describe", web, "-c", clusterName, "--show-workloads", "-o", "plain")
		if err != nil {
			t.Fatalf("the run: %v\n%s", err, e.Err)
		}
		onWeb := 2 // the system pods
		for _, pod := range s.pods() {
			if strings.HasPrefix(pod.Spec.NodeName, web+"-") {
				onWeb++
			}
		}
		if want := fmt.Sprintf("workloads.pods\t%d\n", onWeb); !strings.Contains(e.Out.String(), want) {
			t.Errorf("stdout has no %q:\n%s", want, e.Out)
		}
		// The size of that one list of every pod, as JSON before gzip.
		start := time.Now()
		raw, err := s.fast.CoreV1().RESTClient().Get().AbsPath("/api/v1/pods").DoRaw(t.Context())
		if err != nil {
			t.Fatalf("listing every pod: %v", err)
		}
		t.Logf("one list of every pod with no limit: %d bytes of JSON in %s", len(raw), since(start))
	})
	t.Run("the node observer", s.observer)
	t.Logf("the test took %s before its cleanup", since(started))
}

// decode reads the one JSON document that a command printed.
func decode(t *testing.T, e *cmdtest.Fake, doc any) {
	t.Helper()
	if err := json.Unmarshal(e.Out.Bytes(), doc); err != nil {
		t.Fatalf("the command printed no document: %v\nstdout:\n%.2000s\nstderr:\n%s", err, e.Out, e.Err)
	}
}

// observer attaches the node observer of a roll to web, with a client
// that paces its requests as the client of refresh does (50 a second, in
// bursts of 100).
func (s *scaleCluster) observer(t *testing.T) {
	client := s.scaleClient(t, 50, 100)
	start := time.Now()
	obs, err := noderoll.Attach(t.Context(), client, web, noderoll.Identity{}, noderoll.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer obs.Close()
	attached := time.Since(start)
	t.Logf("the observer attached to %d nodes in %s", s.shape.webNodes, attached.Round(time.Millisecond))
	if !obs.Watching() {
		t.Fatalf("the caches of the watches did not fill within %s: the observer lists", noderoll.SyncLimit)
	}
	snapshot := func(what string) noderoll.Snapshot {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), scaleCommandLimit)
		defer cancel()
		start := time.Now()
		snap, err := obs.Snapshot(ctx)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("a snapshot %s: %v", what, err)
		}
		t.Logf("a snapshot %s: %s, %d nodes, %d draining, %d warnings", what, took.Round(time.Microsecond), snap.Total, snap.Draining, len(snap.Warnings))
		if took > scaleSnapshotLimit {
			t.Errorf("a snapshot %s took %s, more than %s", what, took.Round(time.Millisecond), scaleSnapshotLimit)
		}
		return snap
	}
	if snap := snapshot("of a nodegroup at rest"); snap.Total != s.shape.webNodes {
		t.Errorf("the snapshot has %d nodes, want %d", snap.Total, s.shape.webNodes)
	}
	snapshot("again")

	// A tenth of the nodes drain. The observer then lists the pods of
	// each of them.
	draining := s.nodes[:max(1, s.shape.webNodes/10)]
	c := *s.cluster
	c.t = t
	c.cordon(draining...)
	var snap noderoll.Snapshot
	c.eventually(fmt.Sprintf("a snapshot with %d draining nodes", len(draining)), func(context.Context) (bool, error) {
		snap = snapshot("while nodes drain")
		return snap.Draining == len(draining), nil
	})
	pods := 0
	for _, n := range snap.Nodes {
		pods += n.Pods
	}
	if pods == 0 {
		t.Errorf("the draining nodes hold no pod in the snapshot")
	}
	t.Logf("the %d draining nodes hold %d pods", len(draining), pods)
}
