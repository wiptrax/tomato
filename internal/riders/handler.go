package riders

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/response"
	"github.com/wiptrax/tomato/internal/tracking"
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
	if err := h.redis.GeoAdd(
		r.Context(),
		riderLocationsKey,
		&redis.GeoLocation{
			Name:      riderID.String(),
			Longitude: longitude,
			Latitude:  latitude,
		},
	).Err(); err != nil {
		response.Error(
			w,
			http.StatusServiceUnavailable,
			response.ErrUnavailable,
			"Location service temporarily unavailable",
			requestID,
		)
		return
	}

	if err := h.redis.Set(
		r.Context(),
		"tomato:rider:online:"+riderID.String(),
		time.Now().Unix(),
		h.offlineAfter,
	).Err(); err != nil {
		response.Error(
			w,
			http.StatusServiceUnavailable,
			response.ErrUnavailable,
			"Location service temporarily unavailable",
			requestID,
		)
		return
	}

	// Notify every active order assigned to this rider.
	rows, err := h.db.Query(r.Context(), `
			SELECT id
			FROM orders
			WHERE rider_id = $1
			AND status IN ('READY', 'PICKED_UP')
		`, riderID)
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

	var publishFailed bool

	func() {
		defer rows.Close()

		for rows.Next() {
			var orderID uuid.UUID
			if err := rows.Scan(&orderID); err != nil {
				publishFailed = true
				return
			}

			if err := tracking.Publish(
				r.Context(),
				h.redis,
				orderID,
				"rider.location",
				map[string]any{
					"rider_id":    riderID,
					"latitude":    latitude,
					"longitude":   longitude,
					"recorded_at": time.Now().UTC(),
				},
			); err != nil {
				publishFailed = true
				return
			}
		}

		if rows.Err() != nil {
			publishFailed = true
		}
	}()

	if publishFailed {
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

type OfferResponse struct {
	ID        uuid.UUID `json:"offer_id"`
	OrderID   uuid.UUID `json:"order_id"`
	OfferedAt time.Time `json:"offered_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (h *Handler) ListOffers(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")

	identity, ok := auth.IdentityFromContext(r.Context())
	if !ok || identity.Role != auth.RoleRider {
		response.Error(w, http.StatusUnauthorized, response.ErrUnauthorized,
			"Rider authentication required", requestID)
		return
	}

	riderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid rider ID", requestID)
		return
	}

	if riderID != identity.UserID {
		response.Error(w, http.StatusForbidden, response.ErrForbidden,
			"You cannot view another rider's offers", requestID)
		return
	}

	rows, err := h.db.Query(r.Context(), `
		SELECT id, order_id, offered_at, expires_at
		FROM dispatch_offers
		WHERE rider_id = $1
		  AND status = 'OFFERED'
		  AND expires_at > NOW()
		ORDER BY offered_at ASC
	`, riderID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not retrieve rider offers", requestID)
		return
	}
	defer rows.Close()

	offers := make([]OfferResponse, 0)

	for rows.Next() {
		var offer OfferResponse
		if err := rows.Scan(
			&offer.ID,
			&offer.OrderID,
			&offer.OfferedAt,
			&offer.ExpiresAt,
		); err != nil {
			response.Error(w, http.StatusInternalServerError,
				response.ErrInternalServer, "Could not read rider offers", requestID)
			return
		}
		offers = append(offers, offer)
	}

	if err := rows.Err(); err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not read rider offers", requestID)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"offers": offers,
	})
}

func (h *Handler) AcceptOffer(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")
	ctx := r.Context()

	identity, ok := auth.IdentityFromContext(ctx)
	if !ok || identity.Role != auth.RoleRider {
		response.Error(w, http.StatusUnauthorized, response.ErrUnauthorized,
			"Rider authentication required", requestID)
		return
	}

	riderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid rider ID", requestID)
		return
	}

	offerID, err := uuid.Parse(chi.URLParam(r, "offerId"))
	if err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid offer ID", requestID)
		return
	}

	if riderID != identity.UserID {
		response.Error(w, http.StatusForbidden, response.ErrForbidden,
			"You cannot accept another rider's offer", requestID)
		return
	}

	tx, err := h.db.Begin(ctx)
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not start offer acceptance", requestID)
		return
	}
	defer tx.Rollback(ctx)

	// Lock the offer so it cannot be accepted twice.
	var orderID uuid.UUID
	var expiresAt time.Time

	err = tx.QueryRow(ctx, `
		SELECT order_id, expires_at
		FROM dispatch_offers
		WHERE id = $1
		  AND rider_id = $2
		  AND status = 'OFFERED'
		FOR UPDATE
	`, offerID, riderID).Scan(&orderID, &expiresAt)

	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusConflict, "OFFER_UNAVAILABLE",
			"Offer is no longer available", requestID)
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not retrieve offer", requestID)
		return
	}

	if !expiresAt.After(time.Now()) {
		_, err = tx.Exec(ctx, `
		UPDATE dispatch_offers
		SET status = 'EXPIRED', responded_at = NOW()
		WHERE id = $1 AND status = 'OFFERED'
	`, offerID)
		if err != nil {
			response.Error(w, http.StatusInternalServerError,
				response.ErrInternalServer, "Could not expire offer", requestID)
			return
		}

		// Lock the order and determine whether another dispatch attempt is needed.
		var shouldRetry bool
		err = tx.QueryRow(ctx, `
		SELECT status = 'READY' AND rider_id IS NULL
		FROM orders
		WHERE id = $1
		FOR UPDATE
	`, orderID).Scan(&shouldRetry)

		if err != nil {
			response.Error(w, http.StatusInternalServerError,
				response.ErrInternalServer, "Could not check order for dispatch retry", requestID)
			return
		}

		if shouldRetry {
			_, err = tx.Exec(ctx, `
			INSERT INTO outbox_events (
				aggregate_type,
				aggregate_id,
				event_type,
				payload
			)
			VALUES (
				'order',
				$1::uuid,
				'order.status_changed',
				jsonb_build_object(
					'order_id', $1::uuid,
					'previous_status', 'READY',
					'status', 'READY'
				)
			)
		`, orderID)

			if err != nil {
				response.Error(w, http.StatusInternalServerError,
					response.ErrInternalServer, "Could not schedule dispatch retry", requestID)
				return
			}
		}

		if err := tx.Commit(ctx); err != nil {
			response.Error(w, http.StatusInternalServerError,
				response.ErrInternalServer, "Could not expire offer", requestID)
			return
		}

		response.Error(w, http.StatusConflict, "OFFER_EXPIRED",
			"This offer has expired", requestID)
		return
	}

	// Lock the order and ensure it is still awaiting a rider.
	var orderStatus string
	var assignedRider *uuid.UUID

	err = tx.QueryRow(ctx, `
		SELECT status, rider_id
		FROM orders
		WHERE id = $1
		FOR UPDATE
	`, orderID).Scan(&orderStatus, &assignedRider)

	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, response.ErrNotFound,
			"Order not found", requestID)
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not retrieve order", requestID)
		return
	}

	if orderStatus != "READY" || assignedRider != nil {
		response.Error(w, http.StatusConflict, "ORDER_UNAVAILABLE",
			"Order is no longer available for assignment", requestID)
		return
	}

	// Lock the rider row to serialize capacity checks across acceptances.
	var capacity int
	err = tx.QueryRow(ctx, `
		SELECT capacity
		FROM riders
		WHERE user_id = $1 AND is_active = TRUE
		FOR UPDATE
	`, riderID).Scan(&capacity)

	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusForbidden, response.ErrForbidden,
			"Active rider account not found", requestID)
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not verify rider capacity", requestID)
		return
	}

	var occupied int
	err = tx.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*)
			 FROM orders
			 WHERE rider_id = $1
			   AND status IN ('READY', 'PICKED_UP'))
			+
			(SELECT COUNT(*)
			 FROM dispatch_offers
			 WHERE rider_id = $1
			   AND status = 'OFFERED'
			   AND expires_at > NOW()
			   AND id <> $2)
	`, riderID, offerID).Scan(&occupied)

	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not check rider capacity", requestID)
		return
	}

	if occupied >= capacity {
		response.Error(w, http.StatusConflict, "RIDER_CAPACITY_FULL",
			"Rider has no available delivery capacity", requestID)
		return
	}

	// Assign the order and accept the offer atomically.
	result, err := tx.Exec(ctx, `
			UPDATE orders
			SET rider_id = $2,
				assigned_at = NOW(),
				updated_at = NOW()
			WHERE id = $1
			AND status = 'READY'
			AND rider_id IS NULL
		`, orderID, riderID)

	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not assign order", requestID)
		return
	}

	if result.RowsAffected() != 1 {
		response.Error(w, http.StatusConflict, "ORDER_UNAVAILABLE",
			"Order is no longer available for assignment", requestID)
		return
	}

	_, err = tx.Exec(ctx, `
		UPDATE dispatch_offers
		SET status = 'ACCEPTED',
		    responded_at = NOW()
		WHERE id = $1
	`, offerID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not accept offer", requestID)
		return
	}

	// Close any other outstanding offers for this order.
	_, err = tx.Exec(ctx, `
		UPDATE dispatch_offers
		SET status = 'CANCELLED',
		    responded_at = NOW()
		WHERE order_id = $1
		  AND id <> $2
		  AND status = 'OFFERED'
	`, orderID, offerID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not close other offers", requestID)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not complete offer acceptance", requestID)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"offer_id": offerID,
		"order_id": orderID,
		"rider_id": riderID,
		"status":   "ACCEPTED",
	})
}
