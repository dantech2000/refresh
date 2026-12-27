package changecmd

import (
	"bytes"
	"testing"

	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/cmdutil"
)

func TestPollSuppressionEndsAtNewUpdate(t *testing.T) {
	var b bytes.Buffer
	r := NewRenderer(&cmdutil.IOStreams{ErrOut: &b}, false)
	for _, id := range []string{"first", "first", "next"} {
		r.Render(change.Event{Kind: change.UpdatePolled, Update: &change.UpdateProgress{Status: "running", UpdateID: id}})
	}
	if bytes.Count(b.Bytes(), []byte("running")) != 2 {
		t.Fatal(b.String())
	}
}
