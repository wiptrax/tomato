package http

import (
	"net/http"

	"github.com/wiptrax/tomato/internal/health"
	httpmw "github.com/wiptrax/tomato/internal/http/middleware"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type Dependencies struct {
	DB     *pgxpool.Pool
	Redis  *redis.Client
	Logger *zap.Logger
}

func NewRouter(deps Dependencies) http.Handler {
	router := chi.NewRouter()

	router.Use(httpmw.RequestID)
	router.Use(httpmw.Recovery(deps.Logger))
	router.Use(httpmw.Logging(deps.Logger))

	healthHandler := health.NewHandler(
		deps.DB,
		deps.Redis,
		deps.Logger,
	)

	healthMux := http.NewServeMux()
	healthHandler.Register(healthMux)

	router.Mount("/", healthMux)

	return router
}
