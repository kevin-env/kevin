package launcher

import "fmt"

// MutationError is the failure of Up, Ensure, Down, or CallTool, with what
// the original cause and the operation that failed.
type MutationError struct {
	// Plugin and Op name the plugin and the call ("Up", "Ensure", "Down",
	// "CallTool").
	Plugin, Op string

	// Target names the step, or the tool and step, that the call addressed.
	Target string

	// Err is the cause.
	Err error
}

// Error returns the error text for a MutationError.
func (e *MutationError) Error() string {
	return fmt.Sprintf("launcher: %q %s %s: %v", e.Plugin, e.Op, e.Target, e.Err)
}

// Unwrap returns the cause.
func (e *MutationError) Unwrap() error { return e.Err }
