package heartbeat

import (
	"context"
	"errors"
	"fmt"

	"github.com/wakatime/wakatime-cli/pkg/exitcode"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/log"
	"github.com/wakatime/wakatime-cli/pkg/offline"
	"github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/wakaerror"

	"github.com/spf13/viper"
)

// RunAISyncActivity parses AI transcripts and sends resulting AI heartbeats
// without requiring a CLI heartbeat entity.
func RunAISyncActivity(ctx context.Context, v *viper.Viper) (int, error) {
	logger := log.Extract(ctx)

	queueFilepath, err := offline.QueueFilepath(ctx, v)
	if err != nil {
		logger.Warnf("failed to load offline queue filepath: %s", err)
	}

	loadedParams, err := loadAISyncParams(ctx, v, params.FlagReadOrderFlagPrecedence)
	if err != nil {
		return exitcode.ErrAuth, fmt.Errorf("failed to load command params: %w", err)
	}

	err = applyAIParsing(ctx, v, loadedParams, []heartbeat.Heartbeat{},
		func(ctx context.Context, heartbeats []heartbeat.Heartbeat) error {
			if len(heartbeats) == 0 {
				logger.Debugln("no ai activity found to sync")

				return nil
			}

			return sendPreparedHeartbeats(
				ctx,
				v,
				loadedParams,
				queueFilepath,
				heartbeats,
				shouldUseProjectConfig(heartbeats),
				loadAISyncParams,
			)
		})
	if err != nil {
		var errwaka wakaerror.Error
		if errors.As(err, &errwaka) {
			return errwaka.ExitCode(), fmt.Errorf("sending ai activity failed: %w", errwaka)
		}

		return exitcode.ErrGeneric, fmt.Errorf("sending ai activity failed: %w", err)
	}

	logger.Debugln("successfully synced ai activity")

	return exitcode.Success, nil
}

func loadAISyncParams(
	ctx context.Context,
	v *viper.Viper,
	order params.FlagReadOrder,
) (params.Params, error) {
	aiParams, err := params.LoadAIParams(ctx, v, order)
	if err != nil {
		return params.Params{}, fmt.Errorf("failed to load ai params: %w", err)
	}

	apiParams, err := params.LoadAPIParams(ctx, v, order)
	if err != nil {
		return params.Params{}, fmt.Errorf("failed to load API params: %w", err)
	}

	heartbeatParams, err := params.LoadHeartbeatProcessingParams(ctx, v, order)
	if err != nil {
		return params.Params{}, fmt.Errorf("failed to load heartbeat processing params: %w", err)
	}

	return params.Params{
		AI:        aiParams,
		API:       apiParams,
		Heartbeat: heartbeatParams,
		Offline:   params.LoadOfflineParams(ctx, v, order),
	}, nil
}
