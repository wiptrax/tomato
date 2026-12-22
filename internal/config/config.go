package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	App      AppConfig
	DB       DatabaseConfig
	Redis    RedisConfig
	Security SecurityConfig
	Dispatch DispatchConfig
	AI       AIConfig
}

type AppConfig struct {
	Name string
	Env  string
	Port string
	Mode string
}

type DatabaseConfig struct {
	URL             string
	MaxConns        int32
	MinConns        int32
	MaxConnLifetime time.Duration
}

type RedisConfig struct {
	URL string
}

type SecurityConfig struct {
	JWTSecret            string
	PaymentWebhookSecret string
	EnableEvalEndpoint   bool
}

type DispatchConfig struct {
	OfferTimeout   time.Duration
	OfflineAfter   time.Duration
	SearchRadiusKM float64
}

type AIConfig struct {
	APIKey  string
	Model   string
	BaseURL string
	Timeout time.Duration
}

func Load() (*Config, error) {
	// Local .env is optional. Deployment environments
	// should provide variables directly.
	_ = godotenv.Load()

	cfg := &Config{
		App: AppConfig{
			Name: getEnv("APP_NAME", "tomato"),
			Env:  getEnv("APP_ENV", "development"),
			Port: getEnv("PORT", "8080"),
			Mode: getEnv("APP_MODE", "all"),
		},
		DB: DatabaseConfig{
			URL:             os.Getenv("DATABASE_URL"),
			MaxConns:        20,
			MinConns:        2,
			MaxConnLifetime: 30 * time.Minute,
		},
		Redis: RedisConfig{
			URL: os.Getenv("REDIS_URL"),
		},
		Security: SecurityConfig{
			JWTSecret:            os.Getenv("JWT_SECRET"),
			PaymentWebhookSecret: os.Getenv("PAYMENT_WEBHOOK_SECRET"),
			EnableEvalEndpoint:   getEnv("ENABLE_EVAL_ENDPOINT", "false") == "true",
		},
		Dispatch: DispatchConfig{
			OfferTimeout:   30 * time.Second,
			OfflineAfter:   60 * time.Second,
			SearchRadiusKM: 5,
		},
		AI: AIConfig{
			APIKey:  os.Getenv("GROQ_API_KEY"),
			Model:   getEnv("GROQ_MODEL", "openai/gpt-oss-20b"),
			BaseURL: getEnv("GROQ_BASE_URL", "https://api.groq.com/openai/v1"),
			Timeout: 12 * time.Second,
		},
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) Validate() error {
	if c.App.Port == "" {
		return errors.New("PORT is required")
	}

	port, err := strconv.Atoi(c.App.Port)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("PORT must be between 1 and 65535")
	}

	if c.App.Mode != "api" &&
		c.App.Mode != "worker" &&
		c.App.Mode != "all" {
		return fmt.Errorf("invalid APP_MODE: %s", c.App.Mode)
	}

	if c.DB.URL == "" {
		return errors.New("DATABASE_URL is required")
	}

	if c.Redis.URL == "" {
		return errors.New("REDIS_URL is required")
	}

	if len(c.Security.JWTSecret) < 32 {
		return errors.New("JWT_SECRET must be at least 32 characters")
	}

	if c.Security.PaymentWebhookSecret == "" {
		return errors.New("PAYMENT_WEBHOOK_SECRET is required")
	}

	return nil
}

func getEnv(key, fallback string) string {
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	return value
}
