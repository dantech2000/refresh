package backend

import (
	"context"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/awsx/awsxtest"
	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
	"github.com/dantech2000/refresh/internal/tui/state"
)

// A watch can attach before the backend records it. The state that first
// shows its steps has its line in the feed, and the line is there once.
func TestAddNamesAWatchThatHasAttached(t *testing.T) {
	const region = "us-east-1"
	world := fleettest.NewAt(cmdutiltest.Now())
	world.Edit(func(s *fleettest.State) {
		s.DefaultNodegroupUpdate = &fleettest.UpdateScript{After: 4 * time.Minute}
		s.Clusters = append(s.Clusters, &fleettest.Cluster{
			Name: "prod", Region: region, Version: "1.33",
			Nodegroups: []*fleettest.Nodegroup{{Name: "web", Version: "1.33"}},
		})
	})
	version := "1.33"
	if _, err := world.UpdateNodegroupVersion(region, "prod", "web", fleettest.NodegroupVersionRequest{Version: &version}); err != nil {
		t.Fatal(err)
	}
	srv := awsxtest.NewServer(world)
	t.Cleanup(srv.Close)
	f, _, _, _ := cmdutiltest.NewFactory()
	cmdutiltest.UseAWS(f, srv.Config(region))
	provider, err := f.AWS(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	b := New(ctx, provider, Options{Now: world.Now})
	t.Cleanup(func() {
		cancel()
		b.wg.Wait()
	})

	r := change.Resource{Target: change.Target{Region: region, Cluster: "prod"}, Kind: change.StepNodegroup, Name: "web"}
	h := change.Watch(ctx, b.depsFor(region), r, change.WatchOptions{Limits: b.limits(change.NodegroupUpdate)})
	for {
		ch := h.Changed()
		v := h.View()
		if len(v.Steps) > 0 {
			break
		}
		if v.State == change.Finished {
			t.Fatalf("the watch ended before it attached: %+v", v.Result)
		}
		select {
		case <-ch:
		case <-h.Done():
		}
	}

	b.mu.Lock()
	b.add(h, state.Key{Region: region, Name: "prod"}, true, r)
	st := b.build()
	b.mu.Unlock()
	const want = "watching a change started elsewhere: nodegroup web"
	if len(st.Changes) != 1 || len(st.Changes[0].Steps) == 0 {
		t.Fatalf("changes = %+v, want the watch with its step", st.Changes)
	}
	if len(st.Feed) != 1 || st.Feed[0].Text != want {
		t.Fatalf("feed = %+v, want one line %q", st.Feed, want)
	}
	// The first read of the handle fills the log, and adds no second line.
	for len(st.Changes[0].Log) == 0 {
		if st, err = b.Next(t.Context(), st.Version); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.Feed) != 1 {
		t.Errorf("feed after the next read = %+v, want one line", st.Feed)
	}
}
