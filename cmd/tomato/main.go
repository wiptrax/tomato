package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/wiptrax/tomato/internal/app"
	"github.com/wiptrax/tomato/internal/config"
	"go.uber.org/zap"
)

func main() {
	if err := execute(); err != nil {
		fmt.Fprintln(os.Stderr, "tomato:", err)
		os.Exit(1)
	}
}

func execute() error {
	mode := "all"

	if len(os.Args) > 1 {
		mode = os.Args[1]
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	// Explicit CLI mode takes precedence over APP_MODE.
	cfg.App.Mode = mode

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("validate configuration: %w", err)
	}

	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	application, err := app.New(ctx, cfg)
	if err != nil {
		return fmt.Errorf("initialize application: %w", err)
	}
	defer application.Close()

	application.Logger.Info(
		"tomato application initialized",
		zap.String("mode", cfg.App.Mode),
		zap.String("environment", cfg.App.Env),
	)

	if err := application.Run(ctx); err != nil {
		return fmt.Errorf("run application: %w", err)
	}

	return nil
}
