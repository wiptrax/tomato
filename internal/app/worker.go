package app

import (
	"context"

	"go.uber.org/zap"
)

func (a *App) RunWorker(ctx context.Context) error {
	a.Logger.Info("background worker started")

	// Queue consumers, outbox publisher and offer expiry
	// processor will be registered here in the dispatch phase.

	<-ctx.Done()

	a.Logger.Info(
		"background worker shutting down",
		zap.String("reason", ctx.Err().Error()),
	)

	return nil
}
