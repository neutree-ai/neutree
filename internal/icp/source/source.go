package source

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type StaticConfigSource struct {
	File     string
	Config   state.ConfigSnapshot
	Reload   <-chan os.Signal
	OnReject func()
}

func (StaticConfigSource) Name() string { return "static" }
func (s StaticConfigSource) load() (state.ConfigSnapshot, error) {
	cfg := s.Config

	if s.File != "" {
		b, err := os.ReadFile(s.File)
		if err != nil {
			return cfg, err
		}

		if err = json.Unmarshal(b, &cfg); err != nil {
			return cfg, err
		}
	}

	return cfg, nil
}

func (s StaticConfigSource) Run(ctx context.Context, emit event.Emit) error {
	cfg, err := s.load()
	if err != nil {
		return err
	}

	if err := emit(ctx, state.ConfigReplaceEvent(cfg)); err != nil {
		return err
	}

	if s.Reload == nil {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-s.Reload:
			if !ok {
				return nil
			}

			next, err := s.load()
			if err != nil {
				if s.OnReject != nil {
					s.OnReject()
				}

				slog.Error("rejecting gateway file reload", "error", err)

				continue
			}

			if err := emit(ctx, state.ConfigReplaceEvent(next)); err != nil {
				return err
			}
		}
	}
}
