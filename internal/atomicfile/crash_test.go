package atomicfile

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Exit without running deferred cleanup after writing a prefix. A later
// writer must succeed even when the abandoned temporary file remains.
func TestProcessExitDuringPublication(t *testing.T) {
	const key = "REFRESH_TEST_CRASH_DIR"
	if dir := os.Getenv(key); dir != "" {
		err := publish(filepath.Join(dir, "store"), func(w io.Writer) error {
			if _, err := io.WriteString(w, "partial"); err != nil {
				return err
			}
			os.Exit(42)
			return nil
		})
		t.Fatalf("expected process exit, got %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "store")
	if err := Replace(path, []byte("before")); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProcessExitDuringPublication$")
	cmd.Env = append(os.Environ(), key+"="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("child returned %v: %s", err, out)
	}
	for _, want := range []string{"before", "after"} {
		if want == "after" {
			if err := Replace(path, []byte(want)); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("want %q, read %q, %v", want, got, err)
		}
	}
}
