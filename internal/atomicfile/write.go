// Package atomicfile publishes private configuration and cache files.
package atomicfile

import (
	"io"
	"os"
	"path/filepath"
)

// Replace publishes data only after a successful write and close.
// The caller owns directory creation and error reporting.
func Replace(path string, data []byte) error {
	return publish(path, func(w io.Writer) error { _, err := w.Write(data); return err })
}

func publish(path string, write func(io.Writer) error) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()
	err = write(tmp)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
