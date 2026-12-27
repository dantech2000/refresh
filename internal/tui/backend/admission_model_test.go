package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/tui/state"
)

// Exhaust all combinations of admission guards. The empty reviewed plan
// makes an admitted run fail request validation before any network call.
func TestProposalAdmissionModel(t *testing.T) {
	const (
		readOnly = 1 << iota
		blocked
		busy
		stale
		closed
		cancelled
		callerDone
		masks
	)
	key := state.Key{Name: "prod", Region: "us-east-1"}
	for guards := range masks {
		ctx, cancel := context.WithCancel(t.Context())
		b := New(ctx, nil, Options{AllowChanges: guards&readOnly == 0})
		p := &proposal{
			Proposal: state.Proposal{ID: 2, Action: state.UpdateAddons{Cluster: key}, Plan: &change.Plan{}, Blocked: guards&blocked != 0},
			request:  change.AddonUpdateRequest{},
		}
		b.proposal = p
		b.nextProposal = p.ID
		b.closed = guards&closed != 0
		if guards&busy != 0 {
			b.byCluster[key] = []state.ChangeID{7}
		}
		if guards&cancelled != 0 {
			cancel()
		}
		id := p.ID
		if guards&stale != 0 {
			id--
		}
		caller, endCall := context.WithCancel(t.Context())
		if guards&callerDone != 0 {
			endCall()
		}
		got, err := b.Start(caller, id)
		endCall()
		b.wg.Wait()
		if guards != 0 {
			cancel()
			if got != 0 || err == nil || b.proposal != p || b.version != 0 || len(b.entries) != 0 {
				t.Fatalf("guards %07b: refused start changed state or returned %d, %v", guards, got, err)
			}
			continue
		}
		_, again := b.Start(t.Context(), id)
		cancel()
		if got == 0 || err != nil || b.proposal != nil || len(b.entries) != 1 {
			t.Fatalf("unconditional start: %d, %v", got, err)
		}
		if !errors.Is(again, ErrStaleProposal) {
			t.Fatalf("consumed proposal returned %v", again)
		}
	}
}

// The user cancelled one command, then issued a second. The cancelled
// command can reach the backend on either side of the second completion.
func TestCancelledPlanOrdering(t *testing.T) {
	key := state.Key{Name: "prod", Region: "us-east-1"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, order := range []string{"cp", "pc"} {
		b := New(t.Context(), nil, Options{})
		b.clusters = []state.Cluster{{Key: key}}
		b.nextProposal = 2
		p := &proposal{Proposal: state.Proposal{ID: 2, Action: state.UpdateAddons{Cluster: key}}}
		for _, op := range order {
			if op == 'c' {
				if _, err := b.Plan(ctx, p.Action); !errors.Is(err, context.Canceled) {
					t.Fatalf("%s: late command returned %v", order, err)
				}
			} else if err := b.publishProposal(t.Context(), p); err != nil {
				t.Fatalf("%s: publish: %v", order, err)
			}
		}
		if b.proposal != p || b.nextProposal != p.ID {
			t.Fatalf("%s: cancelled command superseded review", order)
		}
	}
}

// Force a run to finish before the backend can register it. At each
// publication the claim must agree with the visible lifecycle, including
// the interval before the follower obtains the backend lock.
func TestFinishedBeforeRegistration(t *testing.T) {
	b := New(t.Context(), nil, Options{})
	key := state.Key{Name: "prod", Region: "us-east-1"}
	b.clusters = []state.Cluster{{Key: key}}
	h := change.Start(t.Context(), b.deps, change.AddonUpdateRequest{Common: change.Common{Expect: &change.Plan{}}})
	<-h.Done()
	b.mu.Lock()
	b.add(h, key, false, change.Resource{})
	first := b.build()
	b.mu.Unlock()
	b.wg.Wait()
	b.mu.Lock()
	last := b.build()
	b.mu.Unlock()
	for _, st := range []state.State{first, last} {
		if st.Changes[0].Running() != (st.Clusters[0].Change != 0) {
			t.Errorf("state %s with claim %d", st.Changes[0].State, st.Clusters[0].Change)
		}
	}
	if last.Changes[0].Running() || len(last.Feed) == 0 {
		t.Fatalf("missing completion: %+v", last)
	}
}

func TestShutdownBeforeFollowerPublishesCompletion(t *testing.T) {
	b := New(t.Context(), nil, Options{})
	h := change.Start(t.Context(), b.deps, change.AddonUpdateRequest{Common: change.Common{Expect: &change.Plan{}}})
	<-h.Done()
	e := &entry{handle: h, view: change.View{State: change.Preparing}}
	b.entries = []*entry{e}
	for range 2 {
		if got := b.BeginShutdown(); !b.closed || len(got) != 0 {
			t.Fatalf("shutdown reported completed work: %+v", got)
		}
		e.view = h.View()
	}
}
