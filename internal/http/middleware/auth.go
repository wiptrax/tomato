package middleware

import (
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/response"
)

func Authenticate(tokens *auth.TokenManager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := r.Header.Get("X-Request-ID")

			header := r.Header.Get("Authorization")
			if !strings.HasPrefix(header, "Bearer ") {
				response.Error(
					w,
					http.StatusUnauthorized,
					response.ErrUnauthorized,
					"Authentication required",
					requestID,
				)
				return
			}

			raw := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
			claims, err := tokens.Parse(raw)
			if err != nil {
				response.Error(
					w,
					http.StatusUnauthorized,
					response.ErrUnauthorized,
					"Invalid or expired access token",
					requestID,
				)
				return
			}

			userID, err := uuid.Parse(claims.Subject)
			if err != nil {
				response.Error(
					w,
					http.StatusUnauthorized,
					response.ErrUnauthorized,
					"Invalid access token",
					requestID,
				)
				return
			}

			ctx := auth.WithIdentity(r.Context(), auth.Identity{
				UserID: userID,
				Role:   claims.Role,
			})

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func RequireRoles(allowed ...auth.Role) func(http.Handler) http.Handler {
	roles := make(map[auth.Role]bool, len(allowed))
	for _, role := range allowed {
		roles[role] = true
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := r.Header.Get("X-Request-ID")

			identity, ok := auth.IdentityFromContext(r.Context())
			if !ok {
				response.Error(
					w,
					http.StatusUnauthorized,
					response.ErrUnauthorized,
					"Authentication required",
					requestID,
				)
				return
			}

			if !roles[identity.Role] {
				response.Error(
					w,
					http.StatusForbidden,
					response.ErrForbidden,
					"Insufficient permissions",
					requestID,
				)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
