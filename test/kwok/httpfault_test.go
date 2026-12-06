//go:build kwokcheck

package kwok_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/noderoll"
)

// httpFault is what the proxy does to one request in place of plain
// forwarding. The zero value forwards.
type httpFault struct {
	// status, when set, is the answer: that status code with the Status
	// object that an API server sends with it. The request does not reach
	// the API server.
	status int
	// retryAfter is the Retry-After header of that answer, in seconds.
	// "" sends none.
	retryAfter string
	// page makes the body of that answer an HTML page, as a load balancer
	// in front of an API server sends.
	page bool
	// truncated answers 200 with a JSON list that ends in the middle of an
	// item. The HTTP message itself is complete.
	truncated bool
	// empty answers a list with a list of no items: the list of the real
	// server for a label that no object has. The server lies.
	empty bool
	// delay holds the request for that long, then forwards it.
	delay time.Duration
	// expired answers a watch with a stream of one event: an error that
	// says the resource version is too old, as 410 Gone.
	expired bool
	// closes ends the stream of a watch with no error, as a server does,
	// once closeAfter events went through. A watch that starts with the
	// objects that exist gets them all first, with the bookmark that ends
	// them: the count starts after it. early counts from the first event,
	// so such a watch ends before its bookmark.
	closes, early bool
	closeAfter    int
}

// The kinds of request that a rule matches.
const (
	// httpLists: a request that is not a watch.
	httpLists = iota + 1
	httpWatches
)

// The resources that refresh reads, as httpResource names them: the plural
// name, then the API group when it has one.
const (
	httpNodes       = "nodes"
	httpPods        = "pods"
	httpEvents      = "events"
	httpBudgets     = "poddisruptionbudgets.policy"
	httpDeployments = "deployments.apps"
	httpNodeMetrics = "nodes.metrics.k8s.io"
	httpEvery       = ""
)

// httpRule gives a fault to the requests that it matches: by method, by
// resource, by kind of request, and by count.
type httpRule struct {
	fault httpFault
	// method is the HTTP method, and resource one of the names above. ""
	// matches every one.
	method, resource string
	// path, when set, is a part of the request path, such as
	// "/namespaces/default/".
	path string
	// kind is httpLists or httpWatches. Zero matches both.
	kind int
	// first, when above zero, limits the rule to that many requests that
	// match, counted from the moment the rule was set.
	first int

	// seen counts the requests that matched, and hit the ones of them that
	// got the fault.
	seen, hit int
}

// httpResource returns the resource that a request path names, such as
// "pods" for /api/v1/namespaces/default/pods, and whether the request is a
// watch.
func httpResource(r *http.Request) (resource string, watch bool) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	group := ""
	switch {
	case len(parts) >= 3 && parts[0] == "api":
		parts = parts[2:]
	case len(parts) >= 4 && parts[0] == "apis":
		group, parts = parts[1], parts[3:]
	default:
		return strings.Join(parts, "/"), false
	}
	if len(parts) >= 3 && parts[0] == "namespaces" {
		parts = parts[2:]
	}
	resource = parts[0]
	if group != "" {
		resource += "." + group
	}
	return resource, r.URL.Query().Get("watch") == "true"
}

// httpProxy is an HTTPS reverse proxy in front of the API server of the
// KWOK cluster that answers requests with faults of HTTP.
//
// The proxy of proxy_test.go forwards bytes, and TLS runs from refresh to
// the API server, so it cannot see a request. This one ends TLS itself. It
// serves a certificate of its own, from a certificate authority that the
// test makes and that its kubeconfig trusts. It opens its own connection
// to the API server with the credentials of the admin, so the client needs
// none. Both sides speak HTTP/2, as refresh and an API server do, and the
// proxy flushes each chunk of a watch at once.
type httpProxy struct {
	t      *testing.T
	server *httptest.Server
	// ca is the certificate of the authority that signed the certificate
	// of the proxy, as PEM.
	ca []byte

	mu    sync.Mutex
	rules []*httpRule
	// requests counts the requests since the rules were set, as
	// "list pods" and "watch nodes".
	requests map[string]int
	// streams are the watches that are open now, with what ends each.
	streams map[int]context.CancelFunc
	next    int
}

// httpCloseAfter is the context key of the httpEventLimit of a watch.
type httpCloseAfter struct{}

// httpInitialEventsEnd is the annotation of the bookmark that ends the
// objects that a watch with sendInitialEvents starts with.
const httpInitialEventsEnd = `"k8s.io/initial-events-end"`

// httpNewProxy starts a proxy in front of the API server of c. It stops
// when the test ends.
func (c *cluster) httpNewProxy(t *testing.T) *httpProxy {
	t.Helper()
	admin, err := clientcmd.BuildConfigFromFlags("", c.kubeconfig)
	if err != nil {
		t.Fatalf("the config of %s: %v", c.kubeconfig, err)
	}
	// The transport holds the client certificate of the admin and trusts
	// the certificate authority of the cluster.
	upstream, err := rest.TransportFor(admin)
	if err != nil {
		t.Fatalf("the transport to the API server: %v", err)
	}
	target, err := url.Parse(c.server)
	if err != nil {
		t.Fatalf("the API server %q: %v", c.server, err)
	}
	p := &httpProxy{t: t, requests: map[string]int{}, streams: map[int]context.CancelFunc{}}
	forward := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Header.Del("Authorization")
		},
		Transport: upstream,
		// A watch is a response that never ends. Nothing of it may wait in
		// a buffer.
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if limit, ok := resp.Request.Context().Value(httpCloseAfter{}).(*httpEventLimit); ok && resp.StatusCode == http.StatusOK {
				limit.body = resp.Body
				resp.Body = limit
			}
			return nil
		},
		// The default handler logs. A request that the test cut is no
		// news.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	var certificate tls.Certificate
	p.ca, certificate = httpCertificates(t)
	p.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.serve(forward, w, r) }))
	p.server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	p.server.EnableHTTP2 = true
	p.server.Config.ErrorLog = log.New(io.Discard, "", 0)
	p.server.StartTLS()
	t.Cleanup(func() {
		p.dropWatches()
		p.server.CloseClientConnections()
		p.server.Close()
	})
	return p
}

// httpCertificates makes a certificate authority and a serving certificate
// for 127.0.0.1 that it signs. It returns the certificate of the authority
// as PEM, and the serving certificate with its key.
func httpCertificates(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	valid := func(c *x509.Certificate) *x509.Certificate {
		c.NotBefore, c.NotAfter, c.BasicConstraintsValid = time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour), true
		return c
	}
	authority := valid(&x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kwokcheck proxy CA"},
		IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	})
	serving := valid(&x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "kwokcheck proxy"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	authorityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("the key of the certificate authority: %v", err)
	}
	servingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("the key of the proxy: %v", err)
	}
	authorityDER, err := x509.CreateCertificate(rand.Reader, authority, authority, &authorityKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatalf("the certificate of the authority: %v", err)
	}
	servingDER, err := x509.CreateCertificate(rand.Reader, serving, authority, &servingKey.PublicKey, authorityKey)
	if err != nil {
		t.Fatalf("the certificate of the proxy: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authorityDER}),
		tls.Certificate{Certificate: [][]byte{servingDER}, PrivateKey: servingKey}
}

// url is the address of the proxy, as the server of a kubeconfig and as
// the endpoint of a cluster.
func (p *httpProxy) url() string { return p.server.URL }

// kubeconfig writes a kubeconfig whose server is the proxy, and returns
// its path. It trusts the certificate authority of the proxy and holds no
// credential: the proxy authenticates to the API server.
func (p *httpProxy) kubeconfig(t *testing.T) string {
	t.Helper()
	const name = "kwok-http"
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[name] = &clientcmdapi.Cluster{Server: p.url(), CertificateAuthorityData: p.ca}
	cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{}
	cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	cfg.CurrentContext = name
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// client returns a client that reaches the API server through the proxy.
func (p *httpProxy) client(t *testing.T) kubernetes.Interface {
	t.Helper()
	cfg, err := clientcmd.BuildConfigFromFlags("", p.kubeconfig(t))
	if err != nil {
		t.Fatalf("the config through the proxy: %v", err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("the client through the proxy: %v", err)
	}
	return client
}

// set makes rules the rules of the requests that come from now on, and
// starts the counts again. The first rule that matches a request decides.
func (p *httpProxy) set(rules ...httpRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules = nil
	for _, rule := range rules {
		p.rules = append(p.rules, &rule)
	}
	p.requests = map[string]int{}
}

// hits returns how many requests got a fault since the rules were set.
func (p *httpProxy) hits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, rule := range p.rules {
		n += rule.hit
	}
	return n
}

// hitsOf returns how many requests got the fault of the first rule.
func (p *httpProxy) hitsOf() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rules[0].hit
}

// counts returns the requests since the rules were set.
func (p *httpProxy) counts() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.requests)
}

// dropWatches ends every watch that is open, in the middle of its stream.
func (p *httpProxy) dropWatches() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, cancel := range p.streams {
		cancel()
	}
}

// pick counts a request and returns its fault.
func (p *httpProxy) pick(method, path, resource string, watch bool) httpFault {
	p.mu.Lock()
	defer p.mu.Unlock()
	verb := "list"
	if watch {
		verb = "watch"
	}
	p.requests[verb+" "+resource]++
	for _, rule := range p.rules {
		switch {
		case rule.method != "" && rule.method != method,
			rule.resource != httpEvery && rule.resource != resource,
			!strings.Contains(path, rule.path),
			rule.kind == httpLists && watch,
			rule.kind == httpWatches && !watch:
			continue
		}
		rule.seen++
		if rule.first > 0 && rule.seen > rule.first {
			return httpFault{}
		}
		rule.hit++
		return rule.fault
	}
	return httpFault{}
}

// serve answers one request: with its fault, or with the answer of the
// API server.
func (p *httpProxy) serve(forward http.Handler, w http.ResponseWriter, r *http.Request) {
	resource, watch := httpResource(r)
	f := p.pick(r.Method, r.URL.Path, resource, watch)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-r.Context().Done():
			return
		}
	}
	switch {
	case f.status != 0:
		httpAnswer(w, f, resource)
		return
	case f.truncated:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"List","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[{"metadata":{"name":"cut-he`)
		return
	case f.expired && watch:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "ERROR", "object": httpStatus(http.StatusGone, resource)})
		return
	case f.empty && !watch:
		query := r.URL.Query()
		selector := "refresh.drod.dev/no-object-has-this-label"
		if given := query.Get("labelSelector"); given != "" {
			selector = given + "," + selector
		}
		query.Set("labelSelector", selector)
		r.URL.RawQuery = query.Encode()
	}
	if !watch {
		forward.ServeHTTP(w, r)
		return
	}
	// The events of a watch are counted by line, so the stream must be
	// JSON, and not compressed.
	r.Header.Set("Accept", "application/json")
	r.Header.Del("Accept-Encoding")
	ctx, cancel := context.WithCancel(r.Context())
	p.mu.Lock()
	id := p.next
	p.next++
	p.streams[id] = cancel
	p.mu.Unlock()
	defer func() {
		cancel()
		p.mu.Lock()
		delete(p.streams, id)
		p.mu.Unlock()
	}()
	if f.closes {
		initial := !f.early && r.URL.Query().Get("sendInitialEvents") == "true"
		ctx = context.WithValue(ctx, httpCloseAfter{}, &httpEventLimit{left: f.closeAfter, initial: initial, done: !initial && f.closeAfter <= 0})
	}
	forward.ServeHTTP(w, r.WithContext(ctx))
}

// httpStatus returns the Status object that an API server sends with a
// status code.
func httpStatus(code int, resource string) metav1.Status {
	var err *apierrors.StatusError
	switch code {
	case http.StatusUnauthorized:
		err = apierrors.NewUnauthorized("Unauthorized")
	case http.StatusForbidden:
		err = apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", errors.New("the proxy forbids it"))
	case http.StatusGone:
		err = apierrors.NewResourceExpired("too old resource version: 1 (2)")
	case http.StatusTooManyRequests:
		err = apierrors.NewTooManyRequests("too many requests, please try again later", 1)
	case http.StatusServiceUnavailable:
		err = apierrors.NewServiceUnavailable("the server is currently unable to handle the request")
	case http.StatusGatewayTimeout:
		err = apierrors.NewTimeoutError("request did not complete within the allowed timeout", 0)
	default:
		err = apierrors.NewInternalError(errors.New("the proxy fails"))
		err.ErrStatus.Code = int32(code)
	}
	status := err.Status()
	status.Kind, status.APIVersion = "Status", "v1"
	return status
}

// httpAnswer writes the answer of a fault with a status code.
func httpAnswer(w http.ResponseWriter, f httpFault, resource string) {
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	if f.page {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(f.status)
		_, _ = fmt.Fprintf(w, "<html><body><h1>%d %s</h1></body></html>\n", f.status, http.StatusText(f.status))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	_ = json.NewEncoder(w).Encode(httpStatus(f.status, resource))
}

// httpEventLimit is the body of a watch that ends, with no error, once
// left events went through. An event of a JSON watch is one line.
type httpEventLimit struct {
	body io.ReadCloser
	left int
	// initial says that the stream is in the objects that the watch starts
	// with: the count starts after the bookmark that ends them. line is
	// the line that is read now, to find that bookmark.
	initial bool
	line    []byte
	done    bool
}

func (l *httpEventLimit) Read(p []byte) (int, error) {
	if l.done {
		return 0, io.EOF
	}
	n, err := l.body.Read(p)
	for i := range n {
		if l.initial {
			l.line = append(l.line, p[i])
		}
		if p[i] != '\n' {
			continue
		}
		if l.initial {
			l.initial = !bytes.Contains(l.line, []byte(httpInitialEventsEnd))
			l.line = l.line[:0]
		} else {
			l.left--
		}
		if !l.initial && l.left <= 0 {
			l.done = true
			return i + 1, nil
		}
	}
	return n, err
}

func (l *httpEventLimit) Close() error { return l.body.Close() }

// What a run under a fault of HTTP must come to.
const (
	// httpSafe: the one rule of the fault tests, and nothing more.
	httpSafe = iota
	// httpExact: the fault loses no answer, so the gate blocks on the
	// budget, with every check read: exit 3.
	httpExact
	// httpUnread: a read failed, so a check is Unreadable, the gate
	// blocks, and the run exits 4 with the failure in its document.
	httpUnread
	// httpOpen: the server lies about what it holds. No client can tell,
	// so the test asserts nothing about the gate and logs what refresh
	// says.
	httpOpen
)

// httpCase is one fault of the gate matrix.
type httpCase struct {
	name string
	rule httpRule
	// timeout is the --timeout of the run. "" is 20s.
	timeout string
	// within bounds the time of the run. Zero is 30 seconds.
	within time.Duration
	want   int
	// reason, when set, is the reason of every failure of the document.
	reason apidoc.Reason
	// unused says that no request may match the rule: refresh does not
	// read the resource.
	unused bool
	// without names the command that the case leaves out.
	without string
	// knownRealRun, when set, skips the check of the reason for the real
	// run: it is the known problem that the check shows.
	knownRealRun string
}

// httpGateCases returns the gate matrix: each fault on each resource that
// the gate reads and on every resource, on the first request only and on
// every request, without the combinations that are the same as another.
//
// What is left out, and why:
//
//   - The gate lists the nodes, the budgets, the deployments, and the node
//     metrics once in a run ("no fault" checks that). For a fault that the
//     client does not try again, "the first request" and "every request"
//     of such a resource are the same request. Only the pods, one list per
//     namespace, and "every resource" get both.
//   - 401, 503, 504, and a 503 page of a load balancer reach refresh as 403
//     and 500 do: an error with a status, which client-go does not try
//     again without a Retry-After header. They run on the budgets and on
//     every resource only.
//   - client-go tries a 429 and a 5xx with a Retry-After header again, up
//     to ten times. On the first request only, the second try gets the
//     answer. On every request the run takes ten times the header: the
//     "time" tests measure that once and do not repeat it per resource.
//   - The gate reads no event, so one case proves that and no other fault
//     runs on the events.
//   - A watch fault cannot reach the gate, which lists. The observer tests
//     have them.
func httpGateCases(namespace string) []httpCase {
	type target struct {
		name, resource string
		// many says that a run makes more than one request for it.
		many bool
	}
	targets := []target{
		{"nodes", httpNodes, false}, {"pods", httpPods, true}, {"budgets", httpBudgets, false},
		{"deployments", httpDeployments, false}, {"node metrics", httpNodeMetrics, false}, {"every resource", httpEvery, true},
	}
	narrow := []target{targets[2], targets[5]}

	var cases []httpCase
	add := func(fault string, f httpFault, on target, first bool, c httpCase) {
		c.rule = httpRule{fault: f, resource: on.resource}
		c.name = fault + " for " + on.name + ", every request"
		if first {
			c.rule.first = 1
			c.name = fault + " for " + on.name + ", the first request"
		}
		cases = append(cases, c)
	}
	// An error that client-go does not try again.
	errorFaults := []struct {
		name   string
		fault  httpFault
		reason apidoc.Reason
		on     []target
	}{
		{"403", httpFault{status: http.StatusForbidden}, apidoc.ReasonAccessDenied, targets},
		{"500", httpFault{status: http.StatusInternalServerError}, apidoc.ReasonServiceError, targets},
		{"a truncated body", httpFault{truncated: true}, "", targets},
		{"401", httpFault{status: http.StatusUnauthorized}, apidoc.ReasonAccessDenied, narrow},
		{"503", httpFault{status: http.StatusServiceUnavailable}, apidoc.ReasonServiceError, narrow},
		{"504", httpFault{status: http.StatusGatewayTimeout}, apidoc.ReasonTimeout, narrow},
		{"a 503 page", httpFault{status: http.StatusServiceUnavailable, page: true}, apidoc.ReasonServiceError, narrow},
	}
	for _, e := range errorFaults {
		for _, on := range e.on {
			add(e.name, e.fault, on, false, httpCase{want: httpUnread, reason: e.reason})
			if on.many {
				add(e.name, e.fault, on, true, httpCase{want: httpUnread, reason: e.reason})
			}
		}
	}
	add("500", httpFault{status: http.StatusInternalServerError}, target{"events", httpEvents, false}, false, httpCase{want: httpExact, unused: true})

	// An error that client-go tries again: the second try gets the answer.
	for _, on := range targets {
		add("429 with Retry-After", httpFault{status: http.StatusTooManyRequests, retryAfter: "1"}, on, true, httpCase{want: httpExact})
	}
	for _, on := range narrow {
		add("503 with Retry-After", httpFault{status: http.StatusServiceUnavailable, retryAfter: "1"}, on, true, httpCase{want: httpExact})
		// An answer that is slow and comes: nothing is lost.
		add("an answer after 2s", httpFault{delay: 2 * time.Second}, on, false, httpCase{want: httpExact})
		// An answer that does not come before the --timeout of the run.
		add("no answer for 60s", httpFault{delay: time.Minute}, on, false, httpCase{want: httpSafe, timeout: "5s", within: 10 * time.Second})
	}

	// A list with no items, in place of the real one. An empty list of the
	// budgets or of the pods hides the budget that blocks, and nothing
	// that refresh reads says so.
	for _, on := range append(targets, target{"events", httpEvents, false}) {
		c := httpCase{want: httpSafe, unused: on.resource == httpEvents}
		if on.resource == httpBudgets || on.resource == httpPods || on.resource == httpEvery {
			c.want = httpOpen
		}
		add("an empty list", httpFault{empty: true}, on, false, c)
	}
	// The smallest lie that opens the gate: the namespace of the budget
	// has no pod, so the budget covers none. Every check passes.
	cases = append(cases, httpCase{
		name: "an empty list for the pods of the namespace of the budget",
		rule: httpRule{fault: httpFault{empty: true}, resource: httpPods, path: "/namespaces/" + namespace + "/"},
		// The real run would start the roll under this fault.
		want: httpOpen, without: "real run",
	})
	return cases
}

// httpTimeCases returns the cases that measure how long a run takes while
// the API server asks every request to come again. client-go waits as
// long as the Retry-After header says and tries ten times. The --timeout
// of the run must still end it.
func httpTimeCases() []httpCase {
	again := func(status int, seconds string) httpRule {
		return httpRule{fault: httpFault{status: status, retryAfter: seconds}}
	}
	return []httpCase{
		{
			name: "every request gets 429 with Retry-After 1", rule: again(http.StatusTooManyRequests, "1"),
			timeout: "60s", within: 45 * time.Second, want: httpUnread, reason: apidoc.ReasonThrottled, without: "dry run with --yes",
		},
		{
			name: "every request gets 503 with Retry-After 1", rule: again(http.StatusServiceUnavailable, "1"),
			timeout: "60s", within: 45 * time.Second, want: httpUnread, reason: apidoc.ReasonServiceError, without: "dry run with --yes",
		},
		{
			name: "every request gets 429 with Retry-After 5, and the run has 8s", rule: again(http.StatusTooManyRequests, "5"),
			timeout: "8s", within: 14 * time.Second, want: httpUnread, reason: apidoc.ReasonTimeout, without: "dry run with --yes",
		},
	}
}

// httpRunner runs a command line of refresh through the proxy.
type httpRunner func(t *testing.T, args ...string) rbacOutcome

// TestKwokHTTPFaults puts a proxy that speaks HTTP between refresh and the
// API server, and answers the reads of refresh with the errors of an API
// server and of what stands in front of one, while a budget blocks the
// roll of web.
//
// The rule of TestKwokChaosGate holds for every fault but one: the roll
// does not start, the gate does not say Go, the run does not exit 0, it
// ends in bounded time, and it prints one document that its schema
// accepts. The one is a server that answers a list with no items: see
// httpOpen.
func TestKwokHTTPFaults(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)
	p := c.httpNewProxy(t)
	kubeconfig := p.kubeconfig(t)
	run := func(t *testing.T, args ...string) rbacOutcome {
		t.Helper()
		e := cmdtest.NewFake(t, newWorld(p.url()), region)
		t.Setenv("KUBECONFIG", kubeconfig)
		e.Factory.Now = time.Now
		return rbacRun(t, e, 90*time.Second, args...)
	}
	t.Run("no fault", func(t *testing.T) { httpNoFault(t, p, run) })
	t.Run("gate", func(t *testing.T) { httpRunCases(t, p, run, httpGateCases(c.namespace)) })
	t.Run("time", func(t *testing.T) { httpRunCases(t, p, run, httpTimeCases()) })
	t.Run("observer", func(t *testing.T) { httpObserver(t, c, p) })
}

// httpNoFault runs the commands through the proxy with no fault: the
// proxy changes nothing. The counts of the requests are what the matrix
// relies on: see httpGateCases.
func httpNoFault(t *testing.T, p *httpProxy, run httpRunner) {
	t.Helper()
	for _, command := range rbacCommands("20s") {
		t.Run(command.name, func(t *testing.T) {
			p.set()
			got := run(t, command.args...)
			counts := p.counts()
			t.Logf("%s; requests: %v", got, counts)
			rbacSafe(t, got)
			if got.exit != cmdutil.ExitBlocked || len(got.unreadable()) > 0 {
				t.Errorf("exit code = %d with the checks %q unreadable, want %d and none\nstderr:\n%s", got.exit, got.unreadable(), cmdutil.ExitBlocked, got.stderr)
			}
			for _, resource := range []string{httpNodes, httpBudgets, httpDeployments, httpNodeMetrics} {
				if counts["list "+resource] != 1 {
					t.Errorf("%d lists of %s, want 1", counts["list "+resource], resource)
				}
			}
			if counts["list "+httpPods] < 2 {
				t.Errorf("%d lists of pods, want one per namespace", counts["list "+httpPods])
			}
			for request := range counts {
				if strings.HasPrefix(request, "watch ") || request == "list "+httpEvents {
					t.Errorf("the gate made the request %q", request)
				}
			}
		})
	}
}

// httpRunCases runs the commands under each fault of cases.
func httpRunCases(t *testing.T, p *httpProxy, run httpRunner, cases []httpCase) {
	t.Helper()
	for _, tt := range cases {
		timeout := tt.timeout
		if timeout == "" {
			timeout = "20s"
		}
		for _, command := range rbacCommands(timeout) {
			if command.name == tt.without {
				continue
			}
			t.Run(tt.name+"/"+command.name, func(t *testing.T) {
				p.set(tt.rule)
				got := run(t, command.args...)
				t.Logf("%s; unreadable: %q; requests: %v", got, got.unreadable(), p.counts())
				if hits := p.hits(); (hits == 0) != tt.unused {
					t.Errorf("%d requests got the fault; the requests: %v", hits, p.counts())
				}
				tt.check(t, command.name, got)
			})
		}
	}
}

// check compares a run of the command under the fault of tt with what the
// case wants.
func (tt httpCase) check(t *testing.T, command string, got rbacOutcome) {
	t.Helper()
	within := tt.within
	if within == 0 {
		within = 30 * time.Second
	}
	if got.took > within {
		t.Errorf("the run took %s, want at most %s", got.took.Round(10*time.Millisecond), within)
	}
	if tt.want == httpOpen {
		if got.gate != nil {
			for _, r := range got.gate.Checks {
				t.Logf("%s: %s %q", r.Name, r.Outcome, r.Message)
			}
		}
		return
	}
	rbacSafe(t, got)
	switch tt.want {
	case httpExact:
		drain, _ := got.check("DrainBlockers")
		if got.exit != cmdutil.ExitBlocked || len(got.unreadable()) > 0 || drain.Outcome != apidoc.HealthFail {
			t.Errorf("exit code = %d, the checks %q unreadable, DrainBlockers %s; want %d, none, and Fail: the fault loses no answer\nstderr:\n%s",
				got.exit, got.unreadable(), drain.Outcome, cmdutil.ExitBlocked, got.stderr)
		}
	case httpUnread:
		if got.exit != cmdutil.ExitIncomplete {
			t.Errorf("exit code = %d, want %d: a read failed\nstderr:\n%s", got.exit, cmdutil.ExitIncomplete, got.stderr)
		}
		if got.gate == nil || got.gate.Decision != apidoc.GateBlock {
			t.Errorf("the gate does not say Block: %s", got)
		}
		if len(got.unreadable()) == 0 || len(got.failures) == 0 {
			t.Errorf("the checks %q are unreadable and the document has %d failures; want one of each at least", got.unreadable(), len(got.failures))
		}
		reasons := map[apidoc.Reason]int{}
		for _, f := range got.failures {
			reasons[f.Reason]++
		}
		t.Logf("the reasons of the failures: %v", reasons)
		if tt.reason == "" {
			return
		}
		t.Run("the reason of the failures", func(t *testing.T) {
			if tt.knownRealRun != "" && command == "real run" {
				t.Skip(tt.knownRealRun)
			}
			for _, f := range got.failures {
				if f.Reason != tt.reason {
					t.Errorf("the failure %s %s has the reason %s, want %s: %s", f.Kind, f.Name, f.Reason, tt.reason, f.Error)
				}
			}
		})
	}
}

// httpStaleLimit is how long a snapshot of the observer may lag behind the
// cluster while its watches are broken. The observer proves its cache with
// a list after 15 seconds with no event, and that list has 10 seconds.
const httpStaleLimit = 40 * time.Second

// httpObserver breaks the watches of the node observer of a roll with the
// faults of HTTP, and adds a node under each. The snapshots must come to
// show the node within httpStaleLimit, from the watch that recovered or
// from a list. When no list is allowed either, a snapshot must fail.
//
// Each fault gets an observer of its own: the reflector of an observer
// waits longer after each error, and a fault must not start inside the
// wait that the one before it caused.
func httpObserver(t *testing.T, c *cluster, p *httpProxy) {
	t.Helper()
	nodes := 2
	// shows waits for a snapshot with want nodes, and returns how long it
	// took. A snapshot that fails on the way is not the answer yet.
	shows := func(t *testing.T, obs *noderoll.Observer, want int) time.Duration {
		t.Helper()
		start := time.Now()
		var last string
		err := wait.PollUntilContextTimeout(t.Context(), 200*time.Millisecond, httpStaleLimit, true, func(ctx context.Context) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			snap, err := obs.Snapshot(ctx)
			last = fmt.Sprintf("%d nodes, error %v", snap.Total, err)
			return err == nil && snap.Total == want, nil
		})
		if err != nil {
			t.Fatalf("no snapshot showed %d nodes within %s; the last one: %s", want, httpStaleLimit, last)
		}
		return time.Since(start)
	}
	// attach returns an observer whose watches are in sync, with no fault.
	attach := func(t *testing.T) *noderoll.Observer {
		t.Helper()
		p.set()
		obs, err := noderoll.Attach(t.Context(), p.client(t), web, noderoll.Identity{}, noderoll.AttachOptions{})
		if err != nil {
			t.Fatalf("attach: %v", err)
		}
		t.Cleanup(obs.Close)
		if !obs.Watching() {
			t.Fatalf("the caches of the watches did not fill within %s", noderoll.SyncLimit)
		}
		shows(t, obs, nodes)
		return obs
	}
	// broken sets the rules, ends the watches that are open, adds a node,
	// and waits for a snapshot that shows it. The first rule must be the
	// one of the watch of the nodes.
	broken := func(t *testing.T, obs *noderoll.Observer, name string, rules []httpRule) {
		t.Helper()
		p.set(rules...)
		p.dropWatches()
		c.addNodes(web, name)
		nodes++
		took := shows(t, obs, nodes)
		c.eventually("the watch of the nodes to get the fault", func(context.Context) (bool, error) { return p.hitsOf() > 0, nil })
		t.Logf("a snapshot showed the new node after %s; %d requests got the fault; the requests: %v", took.Round(10*time.Millisecond), p.hits(), p.counts())
	}
	// watch returns the rules that give f to the watch of the nodes and to
	// the watch of the events, each for its first requests when first is
	// above zero.
	watch := func(f httpFault, first int) []httpRule {
		return []httpRule{
			{fault: f, resource: httpNodes, kind: httpWatches, first: first},
			{fault: f, resource: httpEvents, kind: httpWatches, first: first},
		}
	}

	t.Run("the next watches get 410 Gone", func(t *testing.T) {
		broken(t, attach(t), "web-gone", watch(httpFault{status: http.StatusGone}, 3))
	})
	t.Run("the next watches get an event that says 410", func(t *testing.T) {
		broken(t, attach(t), "web-expired", watch(httpFault{expired: true}, 3))
	})
	t.Run("the server closes every watch after one event", func(t *testing.T) {
		obs := attach(t)
		broken(t, obs, "web-closed-1", watch(httpFault{closes: true, closeAfter: 1}, 0))
		// The watches go on closing while more nodes join.
		c.addNodes(web, "web-closed-2", "web-closed-3")
		nodes += 2
		t.Logf("a snapshot showed two more nodes after %s; the requests: %v", shows(t, obs, nodes).Round(10*time.Millisecond), p.counts())
	})
	t.Run("the server closes every watch as soon as it is in sync", func(t *testing.T) {
		broken(t, attach(t), "web-closed-at-once", watch(httpFault{closes: true}, 0))
	})
	t.Run("the server closes every watch inside the objects that it starts with", func(t *testing.T) {
		obs := attach(t)
		start := time.Now()
		broken(t, obs, "web-closed-early", watch(httpFault{closes: true, early: true, closeAfter: 1}, 0))
		counts := p.counts()
		if sent := counts["watch "+httpNodes] + counts["watch "+httpEvents]; sent > 100 {
			t.Errorf("the observer sent %d watch requests in %s", sent, time.Since(start).Round(10*time.Millisecond))
		}
	})
	t.Run("every watch gets 403 after the first sync", func(t *testing.T) {
		broken(t, attach(t), "web-forbidden", watch(httpFault{status: http.StatusForbidden}, 0))
	})
	t.Run("every watch gets 500 after the first sync", func(t *testing.T) {
		broken(t, attach(t), "web-failing", watch(httpFault{status: http.StatusInternalServerError}, 0))
	})
	t.Run("every request gets 403 after the first sync", func(t *testing.T) {
		// Nothing can be read now. The observer may serve its cache for
		// as long as it takes to notice, and then every snapshot must
		// fail: the cache does not show the new node.
		obs := attach(t)
		p.set(httpRule{fault: httpFault{status: http.StatusForbidden}})
		p.dropWatches()
		c.addNodes(web, "web-unseen")
		nodes++
		start := time.Now()
		var failed time.Duration
		for time.Since(start) < httpStaleLimit && (failed == 0 || time.Since(start) < failed+5*time.Second) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			snap, err := obs.Snapshot(ctx)
			cancel()
			after := time.Since(start)
			switch {
			case err != nil && failed == 0:
				failed = after
				t.Logf("the first snapshot failed after %s: %v", after.Round(10*time.Millisecond), err)
			case err == nil && failed != 0:
				t.Errorf("after %s, a snapshot gave %d nodes with no error, after one that failed", after.Round(10*time.Millisecond), snap.Total)
			case err == nil && snap.Total == nodes:
				t.Errorf("a snapshot shows the new node while every request gets 403")
			}
			time.Sleep(200 * time.Millisecond)
		}
		if failed == 0 {
			t.Errorf("no snapshot failed in %s while every request gets 403: the snapshots give the nodes of before", httpStaleLimit)
		}
		p.set()
		t.Logf("after the fault ended, a snapshot showed the node after %s", shows(t, obs, nodes).Round(10*time.Millisecond))
	})
}
