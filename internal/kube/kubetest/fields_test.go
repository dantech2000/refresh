package kubetest

import (
	"maps"
	"slices"
	"testing"

	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// The field names of a collection are the keys of the fields of each of
// its items, so a field selector is refused the same way whatever the
// selection keeps.
func TestCollectionFields(t *testing.T) {
	c := &fleettest.Cluster{
		Name: "prod", Version: "1.32", Region: "us-east-1",
		Nodegroups:  []*fleettest.Nodegroup{{Name: "ng-a", Version: "1.32"}},
		Nodes:       []*fleettest.Node{{Name: "a-1", Nodegroup: "ng-a"}},
		Pods:        []*fleettest.Pod{{Namespace: "default", Name: "web-1", Node: "a-1"}},
		PDBs:        []fleettest.PDB{{Namespace: "default", Name: "web", Selector: map[string]string{"app": "web"}}},
		Deployments: []fleettest.Deployment{{Namespace: "default", Name: "web", Replicas: 1, Selector: map[string]string{"app": "web"}}},
		Events:      []fleettest.Event{{Namespace: "default", Name: "e-1", Type: "Warning", Reason: "FailedScheduling", Kind: "Pod", Object: "web-1"}},
	}
	for path, res := range routes {
		items := res.items(c)
		if len(items) == 0 {
			t.Errorf("%s: the cluster of the test has no item", path)
		}
		want := slices.Sorted(slices.Values(res.fields))
		for _, it := range items {
			if got := slices.Sorted(maps.Keys(it.fields)); !slices.Equal(got, want) {
				t.Errorf("%s: item %s has the fields %v, the collection %v", path, it.name, got, want)
			}
		}
	}
}
