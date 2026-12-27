package cmdutil

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dantech2000/refresh/internal/contexts"
)

func TestOneContextRevisionPerProvider(t *testing.T) {
	t.Setenv(contexts.EnvContext, "")
	t.Setenv(EnvCluster, "")
	store := &contexts.Store{Path: filepath.Join(t.TempDir(), "context.yaml")}
	save := func(name string) {
		file := &contexts.File{Current: name, Contexts: map[string]contexts.Context{name: {Cluster: name, Profile: name}}}
		if err := store.Save(file); err != nil {
			t.Fatal(err)
		}
	}
	f := &Factory{Contexts: func() (*contexts.Store, error) { return store, nil }}
	f.AWS = NewAWS(f)
	save("first")
	target, err := ResolveCluster(f, "", false)
	if err != nil || target.Cluster != "first" {
		t.Fatalf("target %v %v", target, err)
	}
	save("second")
	if got := ExplicitProfile(f); got != "first" {
		t.Fatalf("mixed target and profile %s", got)
	}
}

func TestEmptyActiveClusterCannotFallThrough(t *testing.T) {
	t.Setenv(contexts.EnvContext, "")
	t.Setenv(EnvCluster, "")
	store := &contexts.Store{Path: filepath.Join(t.TempDir(), "context.yaml")}
	file := &contexts.File{Current: "broken", Contexts: map[string]contexts.Context{
		"broken": {Profile: "production"},
	}}
	if err := store.Save(file); err != nil {
		t.Fatal(err)
	}
	f := &Factory{Contexts: func() (*contexts.Store, error) { return store, nil }}
	for _, readOnly := range []bool{true, false} {
		if _, err := ResolveCluster(f, "", readOnly); err == nil || !strings.Contains(err.Error(), "broken") {
			t.Fatalf("readOnly=%t: missing active context error: %v", readOnly, err)
		}
	}
}
