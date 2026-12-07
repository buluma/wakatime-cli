package heartbeat

import (
	"fmt"

	"github.com/wakatime/wakatime-cli/pkg/exitcode"
	"github.com/wakatime/wakatime-cli/pkg/wakaerror"
)

// ErrSkipped reports heartbeats that were left out of a batch on purpose,
// for example because their project-level configuration could not be loaded,
// while the other heartbeats of the batch were still processed. It
// deliberately does not unwrap to the cause: callers react to api.ErrAuth by
// queueing the whole batch, which would duplicate heartbeats already delivered.
type ErrSkipped struct {
	Count int
	Err   error
}

var _ wakaerror.Error = ErrSkipped{}

// IsSkipped reports whether err is exactly an ErrSkipped, meaning every
// heartbeat that was not skipped was handled. A wrapped or joined ErrSkipped
// does not count, because the other error may concern the remaining heartbeats.
func IsSkipped(err error) bool {
	_, ok := err.(ErrSkipped) //nolint:errorlint // only an unwrapped skip on its own counts

	return ok
}

// Error method to implement error interface.
func (e ErrSkipped) Error() string {
	return fmt.Sprintf("skipped %d heartbeat(s): %s", e.Count, e.Err)
}

// ExitCode method to implement wakaerror.Error interface.
func (ErrSkipped) ExitCode() int {
	return exitcode.ErrConfigFileParse
}

// Message method to implement wakaerror.Error interface.
func (e ErrSkipped) Message() string {
	return e.Error()
}

// SendDiagsOnErrors method to implement wakaerror.Error interface.
func (ErrSkipped) SendDiagsOnErrors() bool {
	return false
}

// ShouldLogError method to implement wakaerror.Error interface.
func (ErrSkipped) ShouldLogError() bool {
	return true
}
