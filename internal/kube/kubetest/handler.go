package kubetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// errNoMetricsServer is the answer of a cluster without metrics-server: the
// API server does not know the metrics resource.
var errNoMetricsServer = errors.New("no metrics-server")

// collection is one kind the server lists.
type collection struct {
	list, watch fleettest.Operation
	// kind and apiVersion are those of one item. The list's kind is kind
	// plus "List".
	kind, apiVersion string
	// items builds the items of the cluster, in a stable order.
	items func(c *fleettest.Cluster) []item
	// fields are the field names that a field selector can ask for: the
	// keys of item.fields of every item.
	fields []string
}

// item is one object of a list, with what the server needs to select it and
// to describe it.
type item struct {
	namespace, name string
	labels          map[string]string
	// fields are the values a field selector can ask for.
	fields map[string]string
	// object is the Kubernetes API object, and state what Answer.Items
	// reports of it.
	object any
	state  Item
}

// routes maps the path of a collection, without a namespace, to its
// collection.
var routes = map[string]collection{
	"/api/v1/namespaces": {list: fleettest.KubeListNamespaces, kind: "Namespace", apiVersion: "v1", items: namespaces,
		fields: []string{"metadata.name"}},
	"/api/v1/nodes": {list: fleettest.KubeListNodes, watch: fleettest.KubeWatchNodes, kind: "Node", apiVersion: "v1", items: nodes,
		fields: []string{"metadata.name", "spec.unschedulable"}},
	"/api/v1/pods": {list: fleettest.KubeListPods, kind: "Pod", apiVersion: "v1", items: pods,
		fields: []string{"metadata.name", "metadata.namespace", "spec.nodeName", "status.phase"}},
	"/api/v1/events": {list: fleettest.KubeListEvents, watch: fleettest.KubeWatchEvents, kind: "Event", apiVersion: "v1", items: events,
		fields: []string{"metadata.name", "metadata.namespace", "type", "reason", "involvedObject.kind", "involvedObject.name"}},
	"/apis/policy/v1/poddisruptionbudgets": {list: fleettest.KubeListPDBs, kind: "PodDisruptionBudget", apiVersion: "policy/v1", items: pdbs,
		fields: []string{"metadata.name", "metadata.namespace"}},
	"/apis/apps/v1/deployments": {list: fleettest.KubeListDeployments, kind: "Deployment", apiVersion: "apps/v1", items: deployments,
		fields: []string{"metadata.name", "metadata.namespace"}},
	"/apis/metrics.k8s.io/v1beta1/nodes": {list: fleettest.KubeListNodeMetrics, kind: "NodeMetrics", apiVersion: "metrics.k8s.io/v1beta1", items: nodeMetrics,
		fields: []string{"metadata.name"}},
}

// route finds the collection of a path, and the namespace of a namespaced
// path such as /api/v1/namespaces/{ns}/pods.
func route(path string) (res collection, namespace string, ok bool) {
	path = strings.TrimSuffix(path, "/")
	if res, ok = routes[path]; ok && res.items != nil {
		return res, "", true
	}
	const marker = "/namespaces/"
	i := strings.Index(path, marker)
	if i < 0 {
		return collection{}, "", false
	}
	namespace, rest, found := strings.Cut(path[i+len(marker):], "/")
	if !found {
		return collection{}, "", false
	}
	res, ok = routes[path[:i]+"/"+rest]
	return res, namespace, ok && res.items != nil
}

// status is the Kubernetes Status answer for a failed request.
type status struct {
	code    int
	reason  metav1.StatusReason
	message string
}

func (h *Handler) record(r Request) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	r.ID = len(h.requests) + 1
	h.requests = append(h.requests, r)
	return r.ID
}

func (h *Handler) answered(r Request, a Answer) {
	if h.OnAnswer != nil {
		h.OnAnswer(r, a)
	}
}

// fail answers a request with a Status.
func (h *Handler) fail(w http.ResponseWriter, r Request, e *status) {
	h.answered(r, Answer{Reason: string(e.reason)})
	writeStatus(w, e)
}

// drop ends a request by dropping its connection.
func (h *Handler) drop(r Request) {
	h.answered(r, Answer{Dropped: true})
	panic(http.ErrAbortHandler) // a plain return would answer 200
}

// ServeHTTP answers one Kubernetes API request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	res, namespace, ok := route(r.URL.Path)
	if !ok || r.Method != http.MethodGet {
		writeStatus(w, &status{http.StatusNotFound, metav1.StatusReasonNotFound, "kubetest does not serve " + r.Method + " " + r.URL.Path})
		return
	}
	q := r.URL.Query()
	watch := q.Get("watch") == "true" || q.Get("watch") == "1"
	req := Request{Operation: res.list, Namespace: namespace, LabelSelector: q.Get("labelSelector"), FieldSelector: q.Get("fieldSelector")}
	if watch {
		req.Operation = res.watch
	}
	req.ID = h.record(req)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(h.ctx, cancel)()

	if h.OnRequest != nil {
		h.OnRequest(ctx, req)
		if ctx.Err() != nil {
			h.drop(req)
		}
	}
	if watch && res.watch == "" {
		h.fail(w, req, &status{http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "kubetest does not watch " + res.kind})
		return
	}
	_, err := h.world.Enter(ctx, fleettest.Call{Operation: req.Operation, Region: h.region, Cluster: h.cluster, Namespace: namespace})
	var fault *fleettest.FaultError
	switch {
	case errors.As(err, &fault) && fault.Kind != fleettest.ConnectionReset:
		h.fail(w, req, faultStatus(fault, res.kind))
		return
	case err != nil:
		h.drop(req)
	}

	sel, err := newSelection(namespace, req.LabelSelector, req.FieldSelector)
	if err != nil {
		h.fail(w, req, &status{http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error()})
		return
	}
	if watch {
		h.watch(ctx, w, req, res, sel, q)
		return
	}
	h.list(w, req, res, sel)
}

// list answers the items of a collection that the selection keeps, and
// remembers the list for the watches that start from it.
func (h *Handler) list(w http.ResponseWriter, req Request, res collection, sel selection) {
	items, generation, err := h.snapshot(res, sel)
	if errors.Is(err, errNoMetricsServer) {
		h.fail(w, req, &status{http.StatusNotFound, metav1.StatusReasonNotFound, "the server could not find the requested resource"})
		return
	}
	if err != nil {
		h.fail(w, req, &status{http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error()})
		return
	}
	objects := make([]any, 0, len(items))
	states := make([]Item, 0, len(items))
	for _, it := range items {
		objects = append(objects, it.object)
		states = append(states, it.state)
	}
	h.remember(listed{collection: res.kind + " " + sel.String(), generation: generation, objects: encodeAll(items)})
	h.answered(req, Answer{Items: states})
	writeJSON(w, http.StatusOK, map[string]any{
		"kind": res.kind + "List", "apiVersion": res.apiVersion,
		"metadata": map[string]any{"resourceVersion": strconv.FormatInt(generation, 10)},
		"items":    objects,
	})
}

// faultStatus words a fault as the Kubernetes API does.
func faultStatus(f *fleettest.FaultError, kind string) *status {
	switch f.Kind {
	case fleettest.Denied:
		return &status{http.StatusForbidden, metav1.StatusReasonForbidden, kind + " is forbidden: User \"fake\" cannot list the resource at the cluster scope"}
	case fleettest.Unauthenticated:
		return &status{http.StatusUnauthorized, metav1.StatusReasonUnauthorized, "Unauthorized"}
	case fleettest.Throttled:
		// client-go tries again by itself after the seconds of Retry-After.
		// One second is the least it accepts: a test of throttling waits
		// that long on the real clock.
		return &status{http.StatusTooManyRequests, metav1.StatusReasonTooManyRequests, "kubetest: too many requests"}
	default:
		code := f.Status
		if code == 0 {
			code = http.StatusInternalServerError
		}
		return &status{code, metav1.StatusReason(f.Code), "kubetest: injected " + f.Code}
	}
}

// selection is what a request asks for.
type selection struct {
	namespace string
	labels    labels.Selector
	fields    fields.Selector
}

func (s selection) String() string {
	return fmt.Sprintf("namespace=%q labels=%q fields=%q", s.namespace, s.labels, s.fields)
}

// encodeAll returns the items as JSON, by namespace/name.
func encodeAll(items []item) map[string]string {
	out := make(map[string]string, len(items))
	for _, it := range items {
		encoded, _ := json.Marshal(it.object) // an API object built here encodes
		out[it.namespace+"/"+it.name] = string(encoded)
	}
	return out
}

// remember keeps a list for the watches that start from it.
func (h *Handler) remember(l listed) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lists = append(h.lists, l)
	if len(h.lists) > listHistory {
		h.lists = h.lists[len(h.lists)-listHistory:]
	}
}

// recall returns the objects of the list of a collection that was answered
// with the generation, or nil when the handler does not remember one.
func (h *Handler) recall(collection string, generation string) map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.lists) - 1; i >= 0; i-- {
		if l := h.lists[i]; l.collection == collection && strconv.FormatInt(l.generation, 10) == generation {
			return maps.Clone(l.objects)
		}
	}
	return nil
}

func newSelection(namespace, labelSelector, fieldSelector string) (selection, error) {
	sel := selection{namespace: namespace, labels: labels.Everything(), fields: fields.Everything()}
	var err error
	if labelSelector != "" {
		if sel.labels, err = labels.Parse(labelSelector); err != nil {
			return sel, fmt.Errorf("unable to parse the label selector %q: %w", labelSelector, err)
		}
	}
	if fieldSelector != "" {
		if sel.fields, err = fields.ParseSelector(fieldSelector); err != nil {
			return sel, fmt.Errorf("unable to parse the field selector %q: %w", fieldSelector, err)
		}
	}
	return sel, nil
}

// snapshot returns the items of the cluster that the selection keeps, with
// their resource version set, and the world's generation.
func (h *Handler) snapshot(res collection, sel selection) ([]item, int64, error) {
	// The items and the generation are read with the world locked once, so
	// the number is that of the items. The objects are encoded there too:
	// they share label and selector maps with the world, which an Edit may
	// change as soon as the lock is gone.
	var (
		all       []item
		noMetrics bool
	)
	generation := h.world.ViewAt(func(s *fleettest.State) {
		if c := s.Cluster(h.region, h.cluster); c != nil {
			all = res.items(c)
			noMetrics = c.NoMetricsServer
		}
		for i := range all {
			encoded, _ := json.Marshal(all[i].object) // an API object built here encodes
			all[i].object, all[i].labels = json.RawMessage(encoded), maps.Clone(all[i].labels)
		}
	})
	if noMetrics && res.list == fleettest.KubeListNodeMetrics {
		return nil, 0, errNoMetricsServer
	}
	// A field the collection does not know is refused whatever the
	// selection keeps, as the API server refuses it.
	for _, req := range sel.fields.Requirements() {
		if !slices.Contains(res.fields, req.Field) {
			return nil, 0, fmt.Errorf("field label not supported: %s (kubetest knows %v)", req.Field, slices.Sorted(slices.Values(res.fields)))
		}
	}
	var out []item
	for _, it := range all {
		if sel.namespace != "" && it.namespace != sel.namespace {
			continue
		}
		if !sel.labels.Matches(labels.Set(it.labels)) {
			continue
		}
		if !sel.fields.Matches(fields.Set(it.fields)) {
			continue
		}
		out = append(out, it)
	}
	return out, generation, nil
}

// watch streams the changes of a collection until the client leaves.
func (h *Handler) watch(ctx context.Context, w http.ResponseWriter, req Request, res collection, sel selection, q map[string][]string) {
	get := func(key string) string {
		if v := q[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	// Take the channel before the snapshot, so a change after the snapshot
	// wakes the loop.
	changes := h.world.Changes()
	items, generation, err := h.snapshot(res, sel)
	if err != nil {
		h.fail(w, req, &status{http.StatusBadRequest, metav1.StatusReasonBadRequest, err.Error()})
		return
	}
	initial := get("sendInitialEvents") == "true"
	stream := &watchStream{enc: json.NewEncoder(w)}
	switch from := get("resourceVersion"); {
	case initial:
		stream.sent = map[string]string{} // the client has nothing: everything is sent
	case from == "" || from == "0" || from == strconv.FormatInt(generation, 10):
		stream.sent = encodeAll(items) // the client is current
	default:
		if stream.sent = h.recall(res.kind+" "+sel.String(), from); stream.sent == nil {
			h.fail(w, req, &status{http.StatusGone, metav1.StatusReasonExpired, "too old resource version: " + from + " (" + strconv.FormatInt(generation, 10) + ")"})
			return
		}
	}
	h.answered(req, Answer{})

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	stream.flusher, _ = w.(http.Flusher)
	if !stream.emit(items, generation) {
		return
	}
	if initial {
		bookmark := map[string]any{"kind": res.kind, "apiVersion": res.apiVersion, "metadata": map[string]any{
			"resourceVersion": strconv.FormatInt(generation, 10),
			"annotations":     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
		}}
		if !stream.send("BOOKMARK", bookmark) {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
		}
		changes = h.world.Changes()
		items, generation, err = h.snapshot(res, sel)
		if err != nil || !stream.emit(items, generation) {
			return
		}
	}
}

// watchStream is the stream of one watch.
type watchStream struct {
	enc     *json.Encoder
	flusher http.Flusher // nil when the connection cannot flush
	// sent is what the client has: namespace/name -> the object as JSON.
	// The stream sends what differs from it.
	sent map[string]string
}

// send writes one event. It reports whether the client is still there.
func (s *watchStream) send(kind string, object any) bool {
	if err := s.enc.Encode(map[string]any{"type": kind, "object": object}); err != nil {
		return false
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return true
}

// emit sends the events that take the client from what it has to items: an
// item that it does not have is ADDED, one that differs is MODIFIED, and
// one that it has and that is not in items is DELETED. It reports whether
// the client is still there.
func (s *watchStream) emit(items []item, generation int64) bool {
	seen := map[string]bool{}
	for _, it := range items {
		key := it.namespace + "/" + it.name
		seen[key] = true
		encoded, _ := json.Marshal(it.object) // an API object built here encodes
		kind := "MODIFIED"
		switch old, had := s.sent[key]; {
		case !had:
			kind = "ADDED"
		case old == string(encoded):
			continue
		}
		s.sent[key] = string(encoded)
		if !s.send(kind, withVersion(it.object, generation)) {
			return false
		}
	}
	for key := range s.sent {
		if !seen[key] {
			var gone any
			_ = json.Unmarshal([]byte(s.sent[key]), &gone)
			delete(s.sent, key)
			if !s.send("DELETED", gone) {
				return false
			}
		}
	}
	return true
}

// withVersion returns the object as JSON with its resource version set.
func withVersion(object any, generation int64) any {
	encoded, _ := json.Marshal(object)
	var m map[string]any
	if json.Unmarshal(encoded, &m) != nil {
		return object
	}
	if meta, ok := m["metadata"].(map[string]any); ok {
		meta["resourceVersion"] = strconv.FormatInt(generation, 10)
	}
	return m
}

func writeStatus(w http.ResponseWriter, e *status) {
	if e.code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1") // seconds
	}
	writeJSON(w, e.code, metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure, Message: e.message, Reason: e.reason, Code: int32(e.code), //nolint:gosec // an HTTP status
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // a write error means the client left
}
