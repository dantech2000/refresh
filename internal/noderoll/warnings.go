package noderoll

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	// warningWindow is how old a Warning event may be to count: the
	// snapshot shows what happens in the roll, and no history.
	warningWindow = 10 * time.Minute
	// warningEventRefresh is the least time between two reads of the
	// Warning events while the draining nodes stay the same. The events
	// say why a node is stuck, which does not need the pace of the
	// snapshots, and a read pages through every Warning event of the
	// cluster.
	warningEventRefresh = 15 * time.Second
	// warningFieldSelector makes the API server return Warning events
	// only. Nothing narrower can be asked for: an event of a kubelet is
	// matched by its source host, which is not a field of a selector.
	warningFieldSelector = "type=" + corev1.EventTypeWarning
	// warningEventPageSize and warningEventMaxPages bound one read to
	// their product in events.
	warningEventPageSize = 500
	warningEventMaxPages = 4
	// startupGrace is how young a node is when its kubelet reports the
	// events of its start. Of those, reasonStartupDisk is noise: the
	// kubelet reports it once, before it has the stats of the image
	// filesystem, on every node.
	startupGrace      = 5 * time.Minute
	reasonStartupDisk = "InvalidDiskCapacity"
)

type warningState uint8

const (
	warningsCold warningState = iota
	warningsCurrent
	warningsStale
)

// warningCache is the last read of the Warning events of the cluster.
type warningCache struct {
	// events are shared with the cache of the watch: they are read and
	// never changed.
	events []*corev1.Event
	// at is when the events were read, and draining the draining nodes at
	// that time, joined by commas. Stale events remain a fallback.
	at       time.Time
	draining string
	state    warningState
	// capped says that the read stopped at its page cap.
	capped bool
}

// fillWarnings sets the Warning events of snap: the ones about the nodes
// in names. It reads the events of the cluster again when the last read
// is warningEventRefresh old, and at once when the draining nodes changed:
// a node that was just cordoned is when the warnings of a drain matter. A
// read that fails uses the last one again, and leaves the warnings empty
// when there is none.
func (o *Observer) fillWarnings(ctx context.Context, snap *Snapshot, names map[string]time.Time) {
	w := &o.warnings
	now := o.now()
	nodes := strings.Join(drainingNames(snap.Nodes), ",")
	if w.state != warningsCurrent || !freshAt(now, w.at, warningEventRefresh) || nodes != w.draining {
		events, capped, err := o.listWarningEvents(ctx)
		switch {
		case err == nil:
			*w = warningCache{events: events, at: now, draining: nodes, state: warningsCurrent, capped: capped}
		case w.state == warningsCold:
			return
		default:
			w.state = warningsStale
		}
	}
	snap.Warnings = scopeWarnings(w.events, names, now)
	if w.capped {
		snap.WarningsCapped = len(w.events)
	}
}

// listWarningEvents returns the Warning events of the cluster: from the
// cache of the watch, which holds only them, or with a paged list of at
// most warningEventMaxPages pages. capped reports that the list stopped at
// that cap. The pages are needed because one list with a limit returns
// the events in key order, and so drops an arbitrary part of them. The
// events of the cache are returned as the cache holds them, not copied.
func (o *Observer) listWarningEvents(ctx context.Context) (events []*corev1.Event, capped bool, err error) {
	if o.inf != nil && o.inf.eventsWatch.ok() {
		cached, err := o.inf.events.List(labels.Everything())
		if err != nil {
			return nil, false, err
		}
		return cached, false, nil
	}
	opts := metav1.ListOptions{FieldSelector: warningFieldSelector, Limit: warningEventPageSize}
	seen := map[string]bool{}
	for pages := 1; ; pages++ {
		page, err := o.client.CoreV1().Events(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, false, err
		}
		for i := range page.Items {
			events = append(events, &page.Items[i])
		}
		switch {
		case seen[page.Continue]:
			return nil, false, errors.New("warning list repeated a continuation token")
		case page.Continue == "":
			return events, false, nil
		}
		if pages >= warningEventMaxPages {
			return events, true, nil
		}
		seen[page.Continue] = true
		opts.Continue = page.Continue
	}
}

// scopeWarnings returns the Warning events about the nodes in names that
// are at most warningWindow old at now. names maps each node to the time it was
// created, or the zero time when that is not known. An event is about a
// node when the node is its involved object, or when the kubelet of the
// node sent it. Of several events with the same node, object, and reason
// it keeps the newest. The result is sorted by node and then by reason.
//
// An InvalidDiskCapacity event from the first minutes of a node is left
// out: every kubelet reports it as it starts.
func scopeWarnings(events []*corev1.Event, names map[string]time.Time, now time.Time) []WarnEvent {
	type key struct{ node, object, reason, namespace string }
	latest := map[key]*corev1.Event{}
	var order []key
	for _, e := range events {
		if e.Type != "" && e.Type != corev1.EventTypeWarning {
			continue
		}
		node := warningNode(e, names)
		if node == "" {
			continue
		}
		at := warningTime(e)
		if !at.IsZero() && now.Sub(at) > warningWindow {
			continue
		}
		created := names[node]
		if !created.IsZero() && !at.IsZero() && (at.Before(created) || (e.Reason == reasonStartupDisk && at.Sub(created) < startupGrace)) {
			continue
		}
		k := key{namespace: e.InvolvedObject.Namespace, node: node, object: e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name, reason: e.Reason}
		prev, seen := latest[k]
		switch {
		case !seen:
			order = append(order, k)
			latest[k] = e
		case at.After(warningTime(prev)):
			latest[k] = e
		}
	}
	out := make([]WarnEvent, 0, len(order))
	for _, k := range order {
		out = append(out, WarnEvent{Node: k.node, Object: k.object, Reason: k.reason, Message: latest[k].Message})
	}
	slices.SortStableFunc(out, func(a, b WarnEvent) int {
		if c := strings.Compare(a.Node, b.Node); c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return out
}

// warningNode returns the node in names that an event is about, or "".
func warningNode(e *corev1.Event, names map[string]time.Time) string {
	if _, ok := names[e.InvolvedObject.Name]; ok && e.InvolvedObject.Kind == "Node" {
		return e.InvolvedObject.Name
	}
	if _, ok := names[e.Source.Host]; ok {
		return e.Source.Host
	}
	return ""
}

// warningTime returns when an event last happened.
func warningTime(e *corev1.Event) time.Time {
	if e.Series != nil && !e.Series.LastObservedTime.IsZero() {
		return e.Series.LastObservedTime.Time
	}
	if !e.LastTimestamp.IsZero() {
		return e.LastTimestamp.Time
	}
	return e.EventTime.Time
}
