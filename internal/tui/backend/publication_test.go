package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/dantech2000/refresh/internal/tui/state"
)

func TestLateProposalCannotReplaceNewerReview(t *testing.T) {
	b := New(t.Context(), nil, Options{})
	b.nextProposal = 2
	current := &proposal{Proposal: state.Proposal{ID: 2}}
	if err := b.publishProposal(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	old := &proposal{Proposal: state.Proposal{ID: 1}}
	if err := b.publishProposal(t.Context(), old); !errors.Is(err, ErrStaleProposal) || b.proposal != current {
		t.Fatalf("late publication: %v", err)
	}
}
func TestSessionCancellationClosesAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	b := New(ctx, nil, Options{})
	cancel()
	if _, err := b.Next(t.Context(), 0); !errors.Is(err, ErrClosing) {
		t.Errorf("Next: %v", err)
	}
	if err := b.Readiness(t.Context(), state.Key{}); !errors.Is(err, ErrClosing) {
		t.Errorf("Readiness: %v", err)
	}
	if _, err := b.Plan(t.Context(), state.UpdateAddons{}); !errors.Is(err, ErrClosing) {
		t.Errorf("Plan: %v", err)
	}
}

func TestRetiredClusterCannotPublishOrStart(t *testing.T) {
	key := state.Key{Name: "prod", Region: "east"}
	for _, published := range []bool{false, true} {
		b := New(t.Context(), nil, Options{AllowChanges: true})
		b.reviewTarget = key
		b.nextProposal = 1
		b.rowsByRegion["east"] = []state.Cluster{{Key: key}}
		p := &proposal{Proposal: state.Proposal{ID: 1, Action: state.UpdateAddons{Cluster: key}}}
		if published {
			b.proposal = p
		}
		b.regionDone("east", nil)
		if err := b.publishProposal(t.Context(), p); !errors.Is(err, ErrStaleProposal) {
			t.Fatal(err)
		}
		if _, err := b.Start(t.Context(), p.ID); !errors.Is(err, ErrStaleProposal) {
			t.Fatal(err)
		}
	}
}
func TestShutdownRejectsLateControls(t *testing.T) {
	b := New(t.Context(), nil, Options{AllowChanges: true})
	b.proposal = &proposal{Proposal: state.Proposal{ID: 1, Action: state.UpdateAddons{}}}
	if left := b.BeginShutdown(); len(left) != 0 {
		t.Fatal(left)
	}
	if _, err := b.Start(t.Context(), 1); !errors.Is(err, ErrClosing) {
		t.Fatal(err)
	}
	if err := b.Answer(t.Context(), 1, 1, true); !errors.Is(err, ErrClosing) {
		t.Fatal(err)
	}
}
