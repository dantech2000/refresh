package cmdutil

import (
	"context"
	"errors"
	"fmt"

	"github.com/dantech2000/refresh/internal/exitcode"
)

// ErrInterrupted is the error of a run that the user interrupted, after it
// printed what it had: a result that Ctrl+C cut short is not a partial
// result, and the run fails. It wraps context.Canceled; main says
// "interrupted" for it.
var ErrInterrupted = fmt.Errorf("interrupted: %w", context.Canceled)

// ExitError is an error that sets the exit code of the process. main prints
// Err, when there is one, and exits with Code. A command that already
// printed its result returns an ExitError with no Err.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// ExitCode returns the exit code for err: exitcode.OK for nil, the code of an
// ExitError anywhere in the chain, and exitcode.Failure for any other error.
//
// ExitCode does not look for an interrupt. A cancelled context inside err
// can come from the run itself, such as a fan-out that stops its other
// calls, and then the code of the ExitError stands. main knows whether the
// signal context ended, and makes an interrupt exit 1.
func ExitCode(err error) int {
	if err == nil {
		return exitcode.OK
	}
	if exitErr, ok := errors.AsType[*ExitError](err); ok {
		return exitErr.Code
	}
	return exitcode.Failure
}
