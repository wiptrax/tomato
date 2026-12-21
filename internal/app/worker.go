package app

import (
	"context"
	"fmt"
	"time"

	"github.com/wiptrax/tomato/internal/dispatch"
	"github.com/wiptrax/tomato/internal/health"

	"go.uber.org/zap"
)

const (
	workerHeartbeatInterval = 10 * time.Second
	workerHeartbeatTTL      = 30 * time.Second
	dispatchPollInterval    = 250 * time.Millisecond
)

func (a *App) RunWorker(ctx context.Context) error {
	a.Logger.Info("background worker started")

	if err := a.publishWorkerHeartbeat(ctx); err != nil {
		return fmt.Errorf("initial worker heartbeat: %w", err)
	}

	dispatcher := dispatch.NewService(
		a.DB,
		a.Redis,
		a.Config.Dispatch.OfferTimeout,
		a.Config.Dispatch.SearchRadiusKM,
	)

	a.Logger.Info("dispatch engine started")

	heartbeatTicker := time.NewTicker(workerHeartbeatInterval)
	dispatchTicker := time.NewTicker(dispatchPollInterval)

	defer heartbeatTicker.Stop()
	defer dispatchTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			cleanupCtx, cancel := context.WithTimeout(
				context.Background(),
				2*time.Second,
			)

			if err := a.Redis.Del(
				cleanupCtx,
				health.WorkerHeartbeatKey,
			).Err(); err != nil {
				a.Logger.Warn(
					"failed to remove worker heartbeat",
					zap.Error(err),
				)
			}

			cancel()

			a.Logger.Info("background worker shutting down")
			return nil

		case <-heartbeatTicker.C:
			if err := a.publishWorkerHeartbeat(ctx); err != nil {
				a.Logger.Error(
					"worker heartbeat failed",
					zap.Error(err),
				)
				return fmt.Errorf("worker heartbeat failed: %w", err)
			}

		case <-dispatchTicker.C:

			// Process pending READY order events.
			for {
				processed, err := dispatcher.ProcessOne(ctx)
				if err != nil {
					a.Logger.Error(
						"dispatch processing failed",
						zap.Error(err),
					)
					break
				}

				if !processed {
					break
				}
			}

			// Expire timed-out offers and schedule retries.
			for {
				expired, err := dispatcher.ExpireOne(ctx)
				if err != nil {
					a.Logger.Error(
						"offer expiry processing failed",
						zap.Error(err),
					)
					break
				}

				if !expired {
					break
				}
			}
		}
	}
}

func (a *App) publishWorkerHeartbeat(ctx context.Context) error {
	return a.Redis.Set(
		ctx,
		health.WorkerHeartbeatKey,
		time.Now().UnixNano(),
		workerHeartbeatTTL,
	).Err()
}
