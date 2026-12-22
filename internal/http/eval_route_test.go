package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wiptrax/tomato/internal/auth"
	"go.uber.org/zap"
)

func TestEvalEndpointFeatureFlag(t *testing.T) {
	tokens, err := auth.NewTokenManager(
		"test-secret-with-at-least-32-characters",
		15*time.Minute,
	)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		enabled    bool
		wantStatus int
	}{
		{
			name:       "enabled without authentication",
			enabled:    true,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "disabled returns not found",
			enabled:    false,
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(Dependencies{
				Logger:             zap.NewNop(),
				Tokens:             tokens,
				EnableEvalEndpoint: tt.enabled,
			})

			req := httptest.NewRequest(
				http.MethodPost,
				"/api/eval/actors",
				nil,
			)
			recorder := httptest.NewRecorder()

			router.ServeHTTP(recorder, req)

			if recorder.Code != tt.wantStatus {
				t.Fatalf(
					"expected HTTP %d, got %d: %s",
					tt.wantStatus,
					recorder.Code,
					recorder.Body.String(),
				)
			}
		})
	}
}
