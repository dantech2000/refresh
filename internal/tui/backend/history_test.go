package backend

import (
	"testing"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/tui/state"
)

func TestMissingRegionIsNotADeletion(t *testing.T) {
	b := New(t.Context(), nil, Options{})
	k := state.Key{Region: "region", Name: "name"}
	b.sweep.Count = 1
	b.previous = map[state.Key]summary{k: {}}
	b.readiness[k] = &state.Readiness{}
	b.finish(&fleet.SweepResult{Failures: []apidoc.Failure{{Name: "region"}}}, nil)
	if _, ok := b.previous[k]; !ok || len(b.feed) != 1 || b.readiness[k] != nil {
		t.Fatalf("failed region: %v %v", b.previous, b.feed)
	}
	b.finish(&fleet.SweepResult{Answered: []string{"region"}}, nil)
	if len(b.previous) != 0 || len(b.feed) != 2 || b.feed[1].Text != "no longer listed" {
		t.Fatalf("confirmed removal: %v", b.feed)
	}
}
