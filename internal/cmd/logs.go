package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/logging"
	"github.com/kevin-env/kevin/internal/run/runstate"
	"github.com/kevin-env/kevin/internal/run/steplog"
	"github.com/kevin-env/kevin/internal/statedir"
)

var log = logging.New("cmd")

// logsPollInterval is how often --follow re-reads the log file for new
// entries.
var logsPollInterval = 500 * time.Millisecond

func logsCommand(opts *options) *cobra.Command {
	var follow bool

	cmd := &cobra.Command{
		Use:   "logs [step]",
		Short: `Show durable log output for a "kevin run" for this project/environment`,
		Long: "logs prints a step's full recorded output (or, with no step name, " +
			"every step's output interleaved) from this project and environment's " +
			"durable log file. It reads the file directly, so it works whether or " +
			`not "kevin run" is still active, including after a crash.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.ran = true
			logsPath := statedir.For(opts.dir, config.SlugName(opts.name)).Logs()
			var step config.StepID
			if len(args) == 1 {
				var err error
				if step, err = logStep(loadDeclared(cmd.Context(), opts), logsPath, args[0]); err != nil {
					return fmt.Errorf("cmd: logs: %w", err)
				}
			}
			return printLogs(cmd.Context(), cmd.OutOrStdout(), logsPath, runStateFor(opts.dir, opts.name), step, follow)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, `keep tailing new output until the run stops ("kevin status" reports it not running)`)
	return cmd
}

// loadDeclared loads the environment file for the steps it declares, or nil
// when it does not load: logs must still read after the file breaks.
func loadDeclared(ctx context.Context, opts *options) *config.Config {
	file, err := config.Load(opts.dir, opts.name, opts.tags)
	if err == nil {
		var cfg *config.Config
		if cfg, err = file.Config(); err == nil {
			return cfg
		}
	}
	log.Ctx(ctx).Debug("logs: resolving the step from the log alone", "error", err)
	return nil
}

// logStep resolves selector against the steps declared holds, and, for one it
// does not hold, against the steps the log names. declared can be nil. A
// selector that neither knows matches whatever the log records under it
// later. A bare name that both scopes use is [config.ErrAmbiguousSelector].
func logStep(declared *config.Config, logsPath, selector string) (config.StepID, error) {
	if declared != nil {
		id, err := declared.ResolveSelector(selector)
		if !errors.Is(err, config.ErrUnknownSelector) {
			return id, err
		}
	}
	entries, _, err := steplog.ReadSince(logsPath, config.StepID{}, "")
	if err != nil && !errors.Is(err, steplog.ErrNotFound) {
		return config.StepID{}, err
	}
	logged := &config.Config{Setup: map[string]config.Step{}, Env: map[string]config.Step{}}
	for _, e := range entries {
		if e.Scope.Valid() {
			logged.Steps(e.Scope)[e.Step] = config.Step{}
		}
	}
	id, err := logged.ResolveSelector(selector)
	if !errors.Is(err, config.ErrUnknownSelector) {
		return id, err
	}
	for _, scope := range []config.Scope{config.ScopeSetup, config.ScopeEnv} {
		if name, ok := strings.CutPrefix(selector, scope.String()+"."); ok {
			return config.StepID{Scope: scope, Name: name}, nil
		}
	}
	return config.StepID{Name: selector}, nil
}

// printLogs prints step's recorded output (every step's, interleaved, if
// step has no Name). With follow, it keeps polling logsPath for new entries
// until ctx is done or the run state says the run has stopped - one
// final read once that happens, not an indefinite tail.
func printLogs(ctx context.Context, w io.Writer, logsPath string, state runstate.State, step config.StepID, follow bool) error {
	entries, cursor, err := steplog.ReadSince(logsPath, step, "")
	if err != nil {
		return fmt.Errorf("cmd: logs: %w", err)
	}
	writeLogEntries(w, entries)
	if !follow {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(logsPollInterval):
		}

		entries, cursor, err = steplog.ReadSince(logsPath, step, cursor)
		if err != nil {
			return fmt.Errorf("cmd: logs: %w", err)
		}
		writeLogEntries(w, entries)

		if len(entries) == 0 && !state.Alive() {
			return nil
		}
	}
}

func writeLogEntries(w io.Writer, entries []steplog.Entry) {
	for _, e := range entries {
		_, _ = fmt.Fprintf(w, "%s [%s] %s\n", e.Time.Format("15:04:05"), e.Stream, e.Text)
	}
}
