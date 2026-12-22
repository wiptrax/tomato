package http

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/eval"
	"github.com/wiptrax/tomato/internal/health"
	httpmw "github.com/wiptrax/tomato/internal/http/middleware"
	"github.com/wiptrax/tomato/internal/orders"
	"github.com/wiptrax/tomato/internal/payments"
	"github.com/wiptrax/tomato/internal/response"
	"github.com/wiptrax/tomato/internal/riders"
	"github.com/wiptrax/tomato/internal/support"
	"github.com/wiptrax/tomato/internal/tracking"
)

type Dependencies struct {
	DB                   *pgxpool.Pool
	Redis                *redis.Client
	Logger               *zap.Logger
	Tokens               *auth.TokenManager
	PaymentWebhookSecret string
	RiderOfflineAfter    time.Duration
	GroqAPIKey           string
	GroqModel            string
	GroqBaseURL          string
	GroqTimeout          time.Duration
	EnableEvalEndpoint   bool
}

func NewRouter(deps Dependencies) http.Handler {
	router := chi.NewRouter()

	// Global middleware
	router.Use(httpmw.RequestID)
	router.Use(httpmw.Recovery(deps.Logger))
	router.Use(httpmw.Logging(deps.Logger))

	registerDocsRoutes(router)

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

	evalHandler := eval.NewHandler(
		deps.DB,
		deps.Redis,
		deps.Tokens,
		deps.RiderOfflineAfter,
	)

	orderHandler := orders.NewHandler(deps.DB, deps.Redis)

	trackingHandler := tracking.NewHandler(deps.DB, deps.Redis)

	paymentHandler := payments.NewHandler(
		deps.DB,
		deps.PaymentWebhookSecret,
	)

	riderHandler := riders.NewHandler(
		deps.DB,
		deps.Redis,
		deps.RiderOfflineAfter,
	)

	supportHandler := support.NewHandler(deps.DB, support.GroqConfig{
		APIKey:  deps.GroqAPIKey,
		Model:   deps.GroqModel,
		BaseURL: deps.GroqBaseURL,
		Timeout: deps.GroqTimeout,
	})

	router.Route("/api", func(r chi.Router) {
		r.Route("/auth", func(r chi.Router) {
			r.Post("/register", authHandler.Register)
			r.Post("/login", authHandler.Login)
		})

		// Worker health endpoint
		r.Get("/worker/health", healthHandler.WorkerHealth)

		r.Post("/payments/webhook", paymentHandler.Webhook)

		if deps.EnableEvalEndpoint {
			r.Post("/eval/actors", evalHandler.CreateActors)
		}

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

			r.With(httpmw.RequireRoles(auth.RoleCustomer)).
				Post("/orders", orderHandler.Create)

			r.Get("/orders/{id}", orderHandler.Get)
			r.Post("/orders/{id}/status", orderHandler.UpdateStatus)

			r.With(httpmw.RequireRoles(auth.RoleRider)).
				Post("/riders/{id}/location", riderHandler.UpdateLocation)

			r.With(httpmw.RequireRoles(auth.RoleRider)).
				Get("/riders/{id}/offers", riderHandler.ListOffers)

			r.With(httpmw.RequireRoles(auth.RoleRider)).
				Post("/riders/{id}/offers/{offerId}/accept", riderHandler.AcceptOffer)

			r.Get("/orders/{id}/track", trackingHandler.Track)

			r.With(httpmw.RequireRoles(auth.RoleCustomer)).
				Post("/support/ask", supportHandler.Ask)
		})
	})

	return router
}
