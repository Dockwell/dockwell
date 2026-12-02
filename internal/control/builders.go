// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/dockwell/dockwell/internal/revision"
)

// keepBuildersByID keeps each build server a project or an app names by a name by
// its ID (ADR 0128), trying again each minute until it has, as a change can wait
// for a moment the engine is free.
func keepBuildersByID(ctx context.Context, engine *revision.Engine, logger *slog.Logger) {
	for {
		err := engine.KeepBuildServersByID(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		if errors.Is(err, revision.ErrInvalid) || errors.Is(err, revision.ErrRenameTakesSteps) {
			// Nothing a minute changes: said once, and the settings keep their names.
			logger.WarnContext(ctx, "can't keep build servers by their IDs, so they keep their names. Choose each one again in its project's or app's build settings", slog.String("error", err.Error()))
			return
		}
		logger.WarnContext(ctx, "can't keep build servers by their IDs; it's tried again in a minute", slog.String("error", err.Error()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}
