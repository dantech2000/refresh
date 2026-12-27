package cmdutil

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type stalledInput struct{}

func (stalledInput) Read([]byte) (int, error) { return 0, nil }
func TestInputNeverConfirmsInvisibleQuestion(t *testing.T) {
	in := strings.NewReader("yes\n")
	r, w := io.Pipe()
	_ = r.Close()
	defer func() { _ = w.Close() }()
	if yes, err := Confirm(t.Context(), &IOStreams{In: in, ErrOut: w}, "change?"); yes || err == nil || in.Len() != 4 {
		t.Fatalf("yes=%v err=%v remaining=%d", yes, err, in.Len())
	}
	if _, err := ReadLine(t.Context(), &IOStreams{In: stalledInput{}}); !errors.Is(err, io.ErrNoProgress) {
		t.Fatal(err)
	}
}
func TestStoppedWatchNeverDraws(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Watch(ctx, &IOStreams{}, 0, nil, func(context.Context, *IOStreams) error { t.Fatal("drew after stop"); return nil }); !errors.Is(err, ErrStopped) {
		t.Fatal(err)
	}
}
