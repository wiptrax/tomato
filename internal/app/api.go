package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	apihttp "github.com/wiptrax/tomato/internal/http"

	"go.uber.org/zap"
)

func (a *App) RunAPI(ctx context.Context) error {
	router := apihttp.NewRouter(apihttp.Dependencies{
		DB:                   a.DB,
		Redis:                a.Redis,
		Logger:               a.Logger,
		Tokens:               a.tokens,
		PaymentWebhookSecret: a.Config.Security.PaymentWebhookSecret,
		RiderOfflineAfter:    a.Config.Dispatch.OfflineAfter,
		GroqAPIKey:           a.Config.AI.APIKey,
		GroqModel:            a.Config.AI.Model,
		GroqBaseURL:          a.Config.AI.BaseURL,
		GroqTimeout:          a.Config.AI.Timeout,
		EnableEvalEndpoint:   a.Config.Security.EnableEvalEndpoint,
	})

	server := &http.Server{
		Addr:              ":" + a.Config.App.Port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)

	go func() {
		a.Logger.Info(
			"HTTP server starting",
			zap.String("port", a.Config.App.Port),
		)

		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return fmt.Errorf("HTTP server failed: %w", err)

	case <-ctx.Done():
		a.Logger.Info("HTTP server shutting down")

		shutdownCtx, cancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("HTTP server shutdown: %w", err)
		}

		return nil
	}
}
