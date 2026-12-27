package contextcmd

import (
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/contexts"
)

type editDuringPrompt struct {
	edit  func() error
	input io.Reader
}

func (r *editDuringPrompt) Read(p []byte) (int, error) {
	if r.edit != nil {
		err := r.edit()
		r.edit = nil
		if err != nil {
			return 0, err
		}
	}
	return r.input.Read(p)
}

func TestPickerChecksSelectionBeforeSaving(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		store := &contexts.Store{Path: filepath.Join(t.TempDir(), "context.yaml")}
		file := &contexts.File{Current: "old", Contexts: map[string]contexts.Context{"old": {Cluster: "old"}, "prod": {Cluster: "prod"}}}
		if err := store.Save(file); err != nil {
			t.Fatal(err)
		}
		reader := &editDuringPrompt{input: strings.NewReader("2\n"), edit: func() error {
			file.Contexts["another"] = contexts.Context{Cluster: "extra"}
			if replaced {
				file.Contexts["prod"] = contexts.Context{Cluster: "other"}
			}
			return store.Save(file)
		}}
		o := useOptions{store: func() (*contexts.Store, error) { return store, nil }, ios: &cmdutil.IOStreams{In: reader, Out: io.Discard, ErrOut: io.Discard}}
		err := o.run(t.Context())
		if (err != nil) != replaced {
			t.Fatalf("replaced %v: %v", replaced, err)
		}
		got, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if got.Contexts["another"].Cluster != "extra" || (got.Current == "prod") == replaced {
			t.Fatalf("lost edit or wrong selection: %+v", got)
		}
	}
}

func TestAmbiguousNumericContext(t *testing.T) {
	o := useOptions{ios: &cmdutil.IOStreams{In: strings.NewReader("2\n"), ErrOut: io.Discard}}
	_, err := o.pick(t.Context(), &contexts.File{Contexts: map[string]contexts.Context{"2": {Cluster: "prod"}, "a": {Cluster: "stage"}}})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal(err)
	}
}
