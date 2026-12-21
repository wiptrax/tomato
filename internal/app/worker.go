package app

import (
	"context"
	"fmt"
	"time"

	"github.com/wiptrax/tomato/internal/health"

	"go.uber.org/zap"
)

const (
	workerHeartbeatInterval = 10 * time.Second
	workerHeartbeatTTL      = 30 * time.Second
)

func (a *App) RunWorker(ctx context.Context) error {
	a.Logger.Info("background worker started")

	// Publish an initial heartbeat before starting work.
	if err := a.publishWorkerHeartbeat(ctx); err != nil {
		return fmt.Errorf("initial worker heartbeat: %w", err)
	}

	ticker := time.NewTicker(workerHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			cleanupCtx, cancel := context.WithTimeout(
				context.Background(),
				2*time.Second,
			)
			defer cancel()

			if err := a.Redis.Del(
				cleanupCtx,
				health.WorkerHeartbeatKey,
			).Err(); err != nil {
				a.Logger.Warn(
					"failed to remove worker heartbeat",
					zap.Error(err),
				)
			}

			a.Logger.Info("background worker shutting down")
			return nil

		case <-ticker.C:
			if err := a.publishWorkerHeartbeat(ctx); err != nil {
				a.Logger.Error(
					"worker heartbeat failed",
					zap.Error(err),
				)
				return fmt.Errorf("worker heartbeat failed: %w", err)
			}
		}
	}
}

func (a *App) publishWorkerHeartbeat(
	ctx context.Context,
) error {
	return a.Redis.Set(
		ctx,
		health.WorkerHeartbeatKey,
		time.Now().UnixNano(),
		workerHeartbeatTTL,
	).Err()
}
