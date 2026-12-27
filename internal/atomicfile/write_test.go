package atomicfile

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestFailedRenameCleansUp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "existing")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Replace(target, []byte("new")); err == nil {
		t.Fatal("overwrote directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("after rename %v %v", entries, err)
	}
}

func TestInterruptedWritePreservesPublishedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store")
	if err := Replace(path, []byte("before")); err != nil {
		t.Fatal(err)
	}
	err := publish(path, func(w io.Writer) error {
		if _, err := w.Write([]byte("partial")); err != nil {
			return err
		}
		return context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "before" {
		t.Fatalf("published %q err %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("leftovers %v err %v", entries, err)
	}
}
