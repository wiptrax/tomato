package http

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/health"
	httpmw "github.com/wiptrax/tomato/internal/http/middleware"
	"github.com/wiptrax/tomato/internal/response"
)

type Dependencies struct {
	DB     *pgxpool.Pool
	Redis  *redis.Client
	Logger *zap.Logger
	Tokens *auth.TokenManager
}

func NewRouter(deps Dependencies) http.Handler {
	router := chi.NewRouter()

	// Global middleware
	router.Use(httpmw.RequestID)
	router.Use(httpmw.Recovery(deps.Logger))
	router.Use(httpmw.Logging(deps.Logger))

	// Health endpoints
	healthHandler := health.NewHandler(
		deps.DB,
		deps.Redis,
		deps.Logger,
	)

	healthMux := http.NewServeMux()
	healthHandler.Register(healthMux)
	router.Mount("/", healthMux)

	// Authentication endpoints
	authHandler := auth.NewHandler(deps.DB, deps.Tokens)

	router.Route("/api", func(r chi.Router) {
		r.Route("/auth", func(r chi.Router) {
			r.Post("/register", authHandler.Register)
			r.Post("/login", authHandler.Login)
		})

		// Worker health endpoint
		r.Get("/worker/health", healthHandler.WorkerHealth)

		// Protected endpoints
		r.Group(func(r chi.Router) {
			r.Use(httpmw.Authenticate(deps.Tokens))

			r.With(httpmw.RequireRoles(auth.RoleCustomer)).
				Get("/auth/me", func(w http.ResponseWriter, req *http.Request) {
					identity, ok := auth.IdentityFromContext(req.Context())
					if !ok {
						response.Error(
							w,
							http.StatusUnauthorized,
							response.ErrUnauthorized,
							"Authentication required",
							req.Header.Get("X-Request-ID"),
						)
						return
					}

					response.JSON(w, http.StatusOK, map[string]any{
						"user_id": identity.UserID,
						"role":    identity.Role,
					})
				})
		})
	})

	return router
}
