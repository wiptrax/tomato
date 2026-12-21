package health

import (
	"context"
	"net/http"
	"time"

	"github.com/wiptrax/tomato/internal/http/middleware"
	"github.com/wiptrax/tomato/internal/response"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

type Handler struct {
	checker *Checker
	logger  *zap.Logger
}

func NewHandler(
	db *pgxpool.Pool,
	rdb *redis.Client,
	log *zap.Logger,
) *Handler {
	return &Handler{
		checker: &Checker{
			DB:    db,
			Redis: rdb,
		},
		logger: log,
	}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", h.Liveness)
	mux.HandleFunc("GET /readyz", h.Readiness)
	mux.HandleFunc("GET /api/worker/health", h.WorkerHealth)
}

func (h *Handler) Liveness(
	w http.ResponseWriter,
	r *http.Request,
) {
	response.JSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "tomato",
	})
}

func (h *Handler) Readiness(
	w http.ResponseWriter,
	r *http.Request,
) {
	ctx, cancel := context.WithTimeout(
		r.Context(),
		3*time.Second,
	)
	defer cancel()

	if err := h.checker.CheckDependencies(ctx); err != nil {
		h.logger.Error(
			"readiness check failed",
			zap.Error(err),
			zap.String("request_id", middleware.GetRequestID(r.Context())),
		)

		response.Error(
			w,
			http.StatusServiceUnavailable,
			response.ErrUnavailable,
			"Application dependencies are unavailable",
			middleware.GetRequestID(r.Context()),
		)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"status": "ready",
		"checks": map[string]string{
			"postgres": "ok",
			"redis":    "ok",
		},
	})
}

func (h *Handler) WorkerHealth(
	w http.ResponseWriter,
	r *http.Request,
) {
	ctx, cancel := context.WithTimeout(
		r.Context(),
		2*time.Second,
	)
	defer cancel()

	if err := h.checker.CheckWorker(ctx); err != nil {
		response.Error(
			w,
			http.StatusServiceUnavailable,
			response.ErrUnavailable,
			"Dispatch worker is not healthy",
			middleware.GetRequestID(r.Context()),
		)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"status": "healthy",
		"worker": "dispatch",
	})
}
