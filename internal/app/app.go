package app

import (
	"context"
	"fmt"
	"time"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/config"
	"github.com/wiptrax/tomato/internal/platform/database"
	"github.com/wiptrax/tomato/internal/platform/logger"
	redisplatform "github.com/wiptrax/tomato/internal/platform/redis"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type App struct {
	Config *config.Config
	Logger *zap.Logger
	DB     *pgxpool.Pool
	Redis  *redis.Client
	tokens *auth.TokenManager
}

func New(ctx context.Context, cfg *config.Config) (*App, error) {
	log, err := logger.New(cfg.App.Env)
	if err != nil {
		return nil, fmt.Errorf("initialize logger: %w", err)
	}

	db, err := database.NewPostgres(ctx, cfg.DB.URL)
	if err != nil {
		_ = log.Sync()
		return nil, err
	}

	rdb, err := redisplatform.NewRedis(ctx, cfg.Redis.URL)
	if err != nil {
		db.Close()
		_ = log.Sync()
		return nil, err
	}

	tkn, err := auth.NewTokenManager(cfg.Security.JWTSecret, 15*time.Minute)
	if err != nil {
		return nil, err
	}

	return &App{
		Config: cfg,
		Logger: log,
		DB:     db,
		Redis:  rdb,
		tokens: tkn,
	}, nil
}

func (a *App) Close() {
	if a.Redis != nil {
		if err := a.Redis.Close(); err != nil {
			a.Logger.Error("redis close failed", zap.Error(err))
		}
	}

	if a.DB != nil {
		a.DB.Close()
	}

	if a.Logger != nil {
		_ = a.Logger.Sync()
	}
}
