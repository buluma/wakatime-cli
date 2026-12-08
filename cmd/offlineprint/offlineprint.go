package offlineprint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wakatime/wakatime-cli/pkg/exitcode"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/offline"
	"github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/wakaerror"

	"github.com/spf13/viper"
)

// Run executes the print-offline-heartbeats command.
func Run(ctx context.Context, v *viper.Viper) (int, error) {
	queueFilepath, err := offline.QueueFilepath(ctx, v)
	if err != nil {
		return exitcode.ErrGeneric, fmt.Errorf(
			"failed to load offline queue filepath: %s",
			err,
		)
	}

	p := params.LoadOfflineParams(ctx, v, params.FlagReadOrderFlagPrecedence)

	// Stdout carries only the JSON list, so callers can parse it; errors go
	// through the CLI error path (log and exit code) instead.
	hh, err := offline.ReadHeartbeats(ctx, queueFilepath, p.PrintMax)
	if err != nil {
		err = fmt.Errorf("failed to read offline heartbeats: %w", err)

		var errwaka wakaerror.Error
		if errors.As(err, &errwaka) {
			// A corrupt queue is moved aside and exits successfully, so the
			// queue is now empty.
			if errwaka.ExitCode() == exitcode.Success {
				fmt.Print("[]\n")
			}

			return errwaka.ExitCode(), err
		}

		return exitcode.ErrGeneric, err
	}

	data, err := jsonWithoutEscaping(hh)
	if err != nil {
		return exitcode.ErrGeneric, fmt.Errorf("failed to json marshal offline heartbeats: %w", err)
	}

	fmt.Print(string(data))

	return exitcode.Success, nil
}

// jsonWithoutEscaping returns a string representation of the given array of heartbeats.
// It does not escape the angle brackets "<", ">" and "&".
func jsonWithoutEscaping(hh []heartbeat.Heartbeat) ([]byte, error) {
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(hh)

	return buffer.Bytes(), err
}
