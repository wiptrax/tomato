package riders

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/response"
)

const riderLocationsKey = "tomato:riders:locations"

type Handler struct {
	db           *pgxpool.Pool
	redis        *redis.Client
	offlineAfter time.Duration
}

func NewHandler(
	db *pgxpool.Pool,
	redisClient *redis.Client,
	offlineAfter time.Duration,
) *Handler {
	if offlineAfter <= 0 {
		offlineAfter = 60 * time.Second
	}

	return &Handler{
		db:           db,
		redis:        redisClient,
		offlineAfter: offlineAfter,
	}
}

type UpdateLocationRequest struct {
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
}

func (h *Handler) UpdateLocation(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")

	identity, ok := auth.IdentityFromContext(r.Context())
	if !ok || identity.Role != auth.RoleRider {
		response.Error(
			w,
			http.StatusUnauthorized,
			response.ErrUnauthorized,
			"Rider authentication required",
			requestID,
		)
		return
	}

	riderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		response.Error(
			w,
			http.StatusBadRequest,
			response.ErrValidation,
			"Invalid rider ID",
			requestID,
		)
		return
	}

	// A rider may only update their own location.
	if riderID != identity.UserID {
		response.Error(
			w,
			http.StatusForbidden,
			response.ErrForbidden,
			"You cannot update another rider's location",
			requestID,
		)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	defer r.Body.Close()

	var input UpdateLocationRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&input); err != nil {
		response.Error(
			w,
			http.StatusBadRequest,
			response.ErrValidation,
			"Invalid location request body",
			requestID,
		)
		return
	}

	// Reject trailing JSON values.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		response.Error(
			w,
			http.StatusBadRequest,
			response.ErrValidation,
			"Request body must contain exactly one JSON object",
			requestID,
		)
		return
	}

	if input.Latitude == nil || input.Longitude == nil {
		response.Error(
			w,
			http.StatusBadRequest,
			response.ErrValidation,
			"latitude and longitude are required",
			requestID,
		)
		return
	}

	latitude := *input.Latitude
	longitude := *input.Longitude

	if latitude < -90 || latitude > 90 ||
		longitude < -180 || longitude > 180 {
		response.Error(
			w,
			http.StatusBadRequest,
			response.ErrValidation,
			"Latitude or longitude is outside the valid range",
			requestID,
		)
		return
	}

	// Persist the latest location first.
	result, err := h.db.Exec(
		r.Context(),
		`UPDATE riders
		 SET last_latitude = $2,
		     last_longitude = $3,
		     last_location_at = NOW()
		 WHERE user_id = $1
		   AND is_active = TRUE`,
		riderID,
		latitude,
		longitude,
	)
	if err != nil {
		response.Error(
			w,
			http.StatusInternalServerError,
			response.ErrInternalServer,
			"Could not update rider location",
			requestID,
		)
		return
	}

	if result.RowsAffected() == 0 {
		response.Error(
			w,
			http.StatusNotFound,
			response.ErrNotFound,
			"Active rider not found",
			requestID,
		)
		return
	}

	// Update Redis GEO and refresh the rider's online heartbeat.
	err = h.redis.GeoAdd(
		r.Context(),
		riderLocationsKey,
		&redis.GeoLocation{
			Name:      riderID.String(),
			Longitude: longitude,
			Latitude:  latitude,
		},
	).Err()
	if err == nil {
		err = h.redis.Set(
			r.Context(),
			"tomato:rider:online:"+riderID.String(),
			time.Now().Unix(),
			h.offlineAfter,
		).Err()
	}

	if err != nil {
		response.Error(
			w,
			http.StatusServiceUnavailable,
			response.ErrUnavailable,
			"Location service temporarily unavailable",
			requestID,
		)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"rider_id":  riderID,
		"latitude":  latitude,
		"longitude": longitude,
		"online":    true,
	})
}
