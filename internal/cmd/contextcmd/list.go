package contextcmd

import (
	"fmt"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/contexts"
	"github.com/dantech2000/refresh/internal/view"
)

type listOptions struct {
	ios   *cmdutil.IOStreams
	store func() (*contexts.Store, error)
}

func newCmdList(f *cmdutil.Factory) *cobra.Command {
	o := &listOptions{ios: f.IOStreams, store: f.Contexts}
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the saved contexts",
		Long: `List every saved context with its cluster, region, and profile. A "*" marks
the active context.

Exit codes:
  0  Done.
  1  An error.`,
		Example: `  refresh context list`,
		Args:    cobra.NoArgs,
		RunE:    func(*cobra.Command, []string) error { return o.run() },
	}
}

func (o *listOptions) run() error {
	_, file, err := loadFile(o.store)
	if err != nil {
		return err
	}
	if len(file.Contexts) == 0 {
		// A hint, not data: it goes to stderr and stdout stays empty.
		_, err := fmt.Fprintln(o.ios.ErrOut, "No saved contexts. Add one with: refresh context add <name> --cluster <cluster>")
		return err
	}
	// The list is how a user finds the right name, so an unknown
	// REFRESH_CONTEXT is a warning here and not an error.
	active, _, _, err := file.Active(os.Getenv(contexts.EnvContext))
	if err != nil {
		if _, err := fmt.Fprintf(o.ios.ErrOut, "warning: %v\n", err); err != nil {
			return err
		}
	}
	list := view.List[string]{
		Title: "CONTEXTS", Subtitle: strconv.Itoa(len(file.Contexts)), Rows: file.Names(),
		Columns: []view.Column[string]{
			{Title: "ACTIVE", Value: func(name string) string { return marker(name, active) }},
			{Title: "NAME", Truncate: view.TruncateNever, Value: func(name string) string { return name }},
			{Title: "CLUSTER", MinWidth: 8, Value: func(name string) string { return file.Contexts[name].Cluster }},
			{Title: "REGION", Truncate: view.TruncateNever, Value: func(name string) string { return file.Contexts[name].Region }},
			{Title: "PROFILE", MinWidth: 7, Value: func(name string) string { return file.Contexts[name].Profile }},
		},
	}
	width, _ := o.ios.Size()
	return cmdutil.WriteLines(o.ios.Out, list.Render(o.ios.Theme(), width))
}
