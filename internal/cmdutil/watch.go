package cmdutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/dantech2000/refresh/internal/exitcode"
)

// ErrStopped is the error of a watch that the user stopped with Ctrl+C. It
// is not a failure: to stop a watch is the normal way to end it, so the
// process exits 0 and prints nothing. It is the one exception to "an
// interrupt exits 1".
var ErrStopped = errors.New("stopped")

// minWatchInterval keeps a watch from calling AWS in a tight loop.
const minWatchInterval = time.Second

// AddWatchFlags adds -w/--watch and --watch-interval to cmd.
func AddWatchFlags(cmd *cobra.Command, watch *bool, interval *time.Duration) {
	cmd.Flags().BoolVarP(watch, "watch", "w", false, "Read again and redraw every --watch-interval, until Ctrl+C")
	cmd.Flags().DurationVar(interval, "watch-interval", 10*time.Second, "Time between two reads of --watch")
}

// ValidateWatch rejects a watch that cannot work: a watch redraws a table
// on a terminal. A machine format prints one document for a run, and plain
// output one table, so neither can be watched; a script runs the command
// in a loop.
func ValidateWatch(ios *IOStreams, format Format, watch bool, interval time.Duration) error {
	switch {
	case !watch:
		return nil
	case format != FormatTable:
		return fmt.Errorf("--watch cannot be used with -o %s: it redraws a table; run the command in a loop for a script", format)
	case !ios.OutTTY:
		return errors.New("--watch needs a terminal on stdout: it redraws a table; run the command in a loop for a script")
	case ios.Dumb:
		return errors.New("--watch needs a terminal that can clear its screen, and TERM is dumb; run the command in a loop for a script")
	case interval < minWatchInterval:
		return fmt.Errorf("invalid --watch-interval %s: must be at least %s", interval, minWatchInterval)
	}
	return nil
}

// clearScreen moves the cursor to the top left and clears the terminal.
const clearScreen = "\x1b[H\x1b[2J"

// Watch calls draw, and again after each interval, until ctx ends. draw
// runs one read of the command and prints it to the streams it is given;
// the --timeout budget applies to each read, because draw sets it. Watch
// keeps what draw prints and, when the read is done, clears the screen and
// writes it: the table, then the notes that the read wrote to stderr, so
// the clear does not erase them. The read before it stays on the screen
// until then. The streams of ios are not changed.
//
// A read with a partial result (exit 4) printed what it has and named what
// it could not read, and the watch goes on: the next read may be whole.
// Any other error ends the watch. When ctx ends, the watch returns
// ErrStopped and the last whole read stays on the screen.
//
// after returns a channel that delivers after a duration; nil means
// time.After. A test passes its own.
func Watch(ctx context.Context, ios *IOStreams, interval time.Duration, after func(time.Duration) <-chan time.Time, draw func(context.Context, *IOStreams) error) error {
	if after == nil {
		after = time.After
	}
	for {
		if ctx.Err() != nil {
			return ErrStopped
		}
		var frame, notes bytes.Buffer
		read := *ios
		read.Out, read.ErrOut = &frame, &notes
		err := draw(ctx, &read)
		if ctx.Err() != nil {
			return ErrStopped
		}
		if frame.Len() > 0 {
			if _, werr := io.WriteString(ios.Out, clearScreen+frame.String()); werr != nil {
				return werr
			}
		}
		if notes.Len() > 0 {
			// Nothing can report a failed write to stderr.
			_, _ = notes.WriteTo(ios.ErrOut)
		}
		if err != nil && ExitCode(err) != exitcode.Incomplete {
			return err
		}
		select {
		case <-ctx.Done():
			return ErrStopped
		case <-after(interval):
		}
	}
}
