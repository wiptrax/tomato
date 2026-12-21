package middleware

import (
	"net/http"
	"runtime/debug"

	"github.com/wiptrax/tomato/internal/response"
	"go.uber.org/zap"
)

func Recovery(log *zap.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(
			w http.ResponseWriter,
			r *http.Request,
		) {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Error(
						"HTTP panic recovered",
						zap.Any("panic", recovered),
						zap.String(
							"request_id",
							GetRequestID(r.Context()),
						),
						zap.ByteString("stack", debug.Stack()),
					)

					response.Error(
						w,
						http.StatusInternalServerError,
						response.ErrInternalServer,
						"An unexpected error occurred",
						GetRequestID(r.Context()),
					)
				}
			}()

			next.ServeHTTP(w, r)
		})
	}
}
