package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/response"
)

type Handler struct {
	db    *pgxpool.Pool
	redis *redis.Client
}

func NewHandler(db *pgxpool.Pool, rdb *redis.Client) *Handler {
	return &Handler{db: db, redis: rdb}
}

type snapshot struct {
	OrderID       uuid.UUID  `json:"order_id"`
	Status        string     `json:"status"`
	PaymentStatus string     `json:"payment_status"`
	RiderID       *uuid.UUID `json:"rider_id,omitempty"`
	Latitude      *float64   `json:"latitude,omitempty"`
	Longitude     *float64   `json:"longitude,omitempty"`
	LocationAt    *time.Time `json:"location_at,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
	ETA           ETA        `json:"eta"`
}

func (h *Handler) Track(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")

	identity, ok := auth.IdentityFromContext(r.Context())
	if !ok {
		response.Error(w, http.StatusUnauthorized, response.ErrUnauthorized,
			"Authentication required", requestID)
		return
	}

	orderID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid order ID", requestID)
		return
	}

	var deliveryLatitude, deliveryLongitude *float64
	var current snapshot

	err = h.db.QueryRow(r.Context(), `
		SELECT
		o.id,
		o.status,
		o.payment_status,
		o.rider_id,
		r.last_latitude,
		r.last_longitude,
		r.last_location_at,
		o.delivery_latitude,
		o.delivery_longitude,
		o.updated_at
		FROM orders o
		LEFT JOIN riders r ON r.user_id = o.rider_id
		WHERE o.id = $1
		AND (
		o.customer_id = $2
		OR o.restaurant_id = $2
		OR o.rider_id = $2
		OR $3 = 'admin'
		)
	`, orderID, identity.UserID, string(identity.Role)).Scan(
		&current.OrderID,
		&current.Status,
		&current.PaymentStatus,
		&current.RiderID,
		&current.Latitude,
		&current.Longitude,
		&current.LocationAt,
		&deliveryLatitude,
		&deliveryLongitude,
		&current.UpdatedAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, response.ErrNotFound,
			"Order not found", requestID)
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Could not retrieve tracking information", requestID)
		return
	}

	current.ETA = CalculateETA(
		current.Status,
		current.Latitude,
		current.Longitude,
		deliveryLatitude,
		deliveryLongitude,
		current.LocationAt,
		time.Now().UTC(),
	)

	flusher, ok := w.(http.Flusher)
	if !ok {
		response.Error(w, http.StatusInternalServerError,
			response.ErrInternalServer, "Streaming is not supported", requestID)
		return
	}

	// Subscribe before sending the snapshot to reduce the chance of missing
	// an event between reading the database and subscribing.
	pubsub := h.redis.Subscribe(r.Context(), Channel(orderID))
	defer pubsub.Close()

	if _, err := pubsub.Receive(r.Context()); err != nil {
		response.Error(w, http.StatusServiceUnavailable,
			response.ErrUnavailable, "Tracking service unavailable", requestID)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	if err := writeSSE(w, flusher, "tracking.snapshot", current); err != nil {
		return
	}

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return

		case <-keepAlive.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()

		case message, ok := <-pubsub.Channel():
			if !ok {
				return
			}

			var event Message
			if err := json.Unmarshal([]byte(message.Payload), &event); err != nil {
				continue
			}

			if event.Event == "" {
				continue
			}

			if err := writeSSE(w, flusher, event.Event, event.Data); err != nil {
				return
			}
		}
	}
}

func writeSSE(w http.ResponseWriter, flusher http.Flusher, event string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}

	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return err
	}

	flusher.Flush()
	return nil
}

// Keep context imported for compile-time documentation of request cancellation.
var _ context.Context
