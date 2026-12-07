package handler

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wakatime/wakatime-cli/pkg/file"
	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/ini"
	"github.com/wakatime/wakatime-cli/pkg/log"
	"github.com/wakatime/wakatime-cli/pkg/params"
	"github.com/wakatime/wakatime-cli/pkg/vipertools"

	"github.com/spf13/viper"
)

const projectConfigFileName = ".wakatime"

// Config contains the configuration for the heartbeat handler.
type Config struct {
	Params       params.Params
	ParamsLoader func(context.Context, *viper.Viper, params.FlagReadOrder) (params.Params, error)
	Opts         []Preprocessor
}

// New creates a new heartbeat.HandleOption that processes heartbeats
// with project-level configuration files and applies the provided options.
func New(
	v *viper.Viper,
	cfg Config,
) heartbeat.HandleOption {
	return func(next heartbeat.Handle) heartbeat.Handle {
		return func(ctx context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
			var (
				heartbeats []heartbeat.Heartbeat
				configErrs []error
			)

			logger := *log.Extract(ctx) // make it a shallow copy to avoid modifying the original logger

			for _, h := range hh {
				// shallow copy the params to avoid modifying the original
				effectiveParams := cfg.Params

				p, ok, err := findProjectConfigFile(ctx, v, h.Entity, h.EntityType, h.IsUnsavedEntity, cfg.ParamsLoader)
				if err != nil {
					// Skip only this heartbeat: falling back to the command-level
					// config could ignore the project's routing or privacy settings.
					logger.Errorf("skipping heartbeat for %q: %s", h.Entity, err)

					configErrs = append(configErrs, err)

					continue
				}

				if ok {
					// if project-level configuration file is found, use it
					logger.Debugf("found project-level configuration file %s for entity %q", projectConfigFileName, h.Entity)
					logger.Debugf("project-level params: %s", p)

					effectiveParams = p
				}

				chain := heartbeat.NewHandle(noop{})

				for i := len(cfg.Opts) - 1; i >= 0; i-- {
					chain = cfg.Opts[i](effectiveParams)(chain)
				}

				res, err := chain(ctx, []heartbeat.Heartbeat{h})
				if err != nil {
					return nil, fmt.Errorf("failed to process heartbeat: %w", err)
				}

				pinned := ok && apiDestinationDiffers(cfg.Params.API, effectiveParams.API)

				for _, r := range res {
					if pinned && r.Heartbeat.APIKey != "" {
						r.Heartbeat.APIDestinationPinned = true
					}

					heartbeats = append(heartbeats, r.Heartbeat)
				}
			}

			var configErr error
			if len(configErrs) > 0 {
				configErr = heartbeat.ErrSkipped{Count: len(configErrs), Err: errors.Join(configErrs...)}
			}

			if len(heartbeats) == 0 {
				return []heartbeat.Result{}, configErr
			}

			results, err := next(ctx, heartbeats)
			if configErr == nil {
				return results, err
			}

			if err != nil {
				return results, errors.Join(err, configErr)
			}

			return results, configErr
		}
	}
}

func findProjectConfigFile(
	ctx context.Context,
	v *viper.Viper,
	entity string,
	entityType heartbeat.EntityType,
	isUnsavedEntity bool,
	paramsLoader func(context.Context, *viper.Viper, params.FlagReadOrder) (params.Params, error),
) (params.Params, bool, error) {
	if entityType != heartbeat.FileType || isUnsavedEntity {
		return params.Params{}, false, nil
	}

	fp, ok := file.Find(ctx, filepath.Dir(entity), projectConfigFileName)
	if !ok {
		return params.Params{}, false, nil
	}

	// Isolate project settings so they do not leak into the next heartbeat.
	v, err := projectViper(v, fp)
	if err != nil {
		return params.Params{}, false, err
	}

	// load parameters from viper instance
	p, err := paramsLoader(ctx, v, params.FlagReadOrderProjectConfigPrecedence)
	if err != nil {
		return params.Params{}, false, fmt.Errorf("failed to load project-level parameters from %s: %w", fp, err)
	}

	return p, true, nil
}

// noop is a noop api client, used to format heartbeats without sending them.
type noop struct{}

// SendHeartbeats always returns results containing formatted heartbeats and no error.
func (noop) SendHeartbeats(_ context.Context, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
	results := make([]heartbeat.Result, len(hh))

	for i := range hh {
		results[i] = heartbeat.Result{Heartbeat: hh[i]}
	}

	return results, nil
}

// projectViper layers a project-level configuration file over the command's
// flags and global configuration. Params read the project file's keys before
// flags, so for a setting the project file leaves alone only the value that
// wins without it is kept: an explicit flag still beats ~/.wakatime.cfg.
// Flags the user did not pass are left out, as they are when no project file
// exists, so their defaults cannot hide config keys read after them.
func projectViper(v *viper.Viper, fp string) (*viper.Viper, error) {
	fileV := vipertools.MustNew()
	if err := ini.ReadInConfig(fileV, fp); err != nil {
		return nil, fmt.Errorf("failed to load project-level configuration file: %s", err)
	}

	shadowed := make(map[string]bool)

	for _, group := range params.FlagReadOrderGroups() {
		if slices.ContainsFunc(group, fileV.IsSet) {
			continue
		}

		winner := slices.IndexFunc(group, v.IsSet)
		for i, key := range group {
			if winner != -1 && i != winner {
				shadowed[key] = true
			}
		}
	}

	projectV := vipertools.MustNew()
	settings := make(map[string]any)

	for _, key := range v.AllKeys() {
		if v.IsSet(key) && !shadowed[key] {
			setNestedSetting(settings, key, v.Get(key))
		}
	}

	if err := projectV.MergeConfigMap(settings); err != nil {
		return nil, fmt.Errorf("failed to copy configuration: %w", err)
	}

	// load project-level configuration file into viper instance
	if err := ini.ReadInConfig(projectV, fp); err != nil {
		return nil, fmt.Errorf("failed to load project-level configuration file: %s", err)
	}

	return projectV, nil
}

// setNestedSetting stores a dotted viper key such as settings.api_key in the
// nested map form that MergeConfigMap expects.
func setNestedSetting(settings map[string]any, key string, value any) {
	path := strings.Split(key, ".")

	for _, part := range path[:len(path)-1] {
		next, ok := settings[part].(map[string]any)
		if !ok {
			next = make(map[string]any)
			settings[part] = next
		}

		settings = next
	}

	settings[path[len(path)-1]] = value
}

// apiDestinationDiffers reports whether a project-level configuration routes
// heartbeats differently from the command-level configuration. Only then does
// a heartbeat's destination need to survive the offline queue.
func apiDestinationDiffers(global params.API, project params.API) bool {
	if global.Key != project.Key || global.URL != project.URL {
		return true
	}

	if len(global.KeyPatterns) != len(project.KeyPatterns) || len(global.URLPatterns) != len(project.URLPatterns) {
		return true
	}

	for i, pattern := range global.KeyPatterns {
		other := project.KeyPatterns[i]
		if pattern.APIKey != other.APIKey || pattern.Regex.String() != other.Regex.String() {
			return true
		}
	}

	for i, pattern := range global.URLPatterns {
		other := project.URLPatterns[i]
		if pattern.APIURL != other.APIURL || pattern.APIKey != other.APIKey ||
			pattern.Regex.String() != other.Regex.String() {
			return true
		}
	}

	return false
}
