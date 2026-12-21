package health

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const WorkerHeartbeatKey = "tomato:worker:dispatch:heartbeat"

type Checker struct {
	DB    *pgxpool.Pool
	Redis *redis.Client
}

func (c *Checker) CheckDependencies(
	ctx context.Context,
) error {
	if err := c.DB.Ping(ctx); err != nil {
		return fmt.Errorf("postgres unavailable: %w", err)
	}

	if err := c.Redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis unavailable: %w", err)
	}

	return nil
}

func (c *Checker) CheckWorker(
	ctx context.Context,
) error {
	value, err := c.Redis.Get(
		ctx,
		WorkerHeartbeatKey,
	).Result()

	if err != nil {
		if err == redis.Nil {
			return fmt.Errorf("worker heartbeat missing")
		}
		return fmt.Errorf("read worker heartbeat: %w", err)
	}

	timestamp, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid worker heartbeat")
	}

	lastHeartbeat := time.Unix(0, timestamp)

	if time.Since(lastHeartbeat) > 30*time.Second {
		return fmt.Errorf("worker heartbeat stale")
	}

	return nil
}
