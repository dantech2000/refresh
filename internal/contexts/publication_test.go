package contexts

import (
	"path/filepath"
	"sync"
	"testing"
)

// Concurrent Save calls may replace each other. Every reader must see
// the name, target and profile from a single complete revision.
func TestConcurrentPublication(t *testing.T) {
	store := Store{Path: filepath.Join(t.TempDir(), "context.yaml")}
	save := func(name string) error {
		return store.Save(&File{Current: name, Contexts: map[string]Context{
			name: {Cluster: name, Profile: name},
		}})
	}
	if err := save("initial"); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for _, name := range []string{"one", "two"} {
		group.Go(func() {
			for range 20 {
				if err := save(name); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	defer group.Wait()
	for range 80 {
		file, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		name, c, ok, err := file.Active("")
		if err != nil || !ok || len(file.Contexts) != 1 || c.Cluster != name || c.Profile != name {
			t.Fatalf("inconsistent revision %+v, %v", file, err)
		}
	}
}
