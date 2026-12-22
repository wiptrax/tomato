package support

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wiptrax/tomato/internal/tracking"
)

var ErrOrderNotFound = errors.New("order not found")

type Service struct {
	db *pgxpool.Pool
}

func NewService(db *pgxpool.Pool) *Service {
	return &Service{db: db}
}

type OrderContext struct {
	OrderID           uuid.UUID  `json:"order_id"`
	Status            string     `json:"status"`
	PaymentStatus     string     `json:"payment_status"`
	RiderID           *uuid.UUID `json:"rider_id,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	AssignedAt        *time.Time `json:"assigned_at,omitempty"`
	AcceptedAt        *time.Time `json:"accepted_at,omitempty"`
	ReadyAt           *time.Time `json:"ready_at,omitempty"`
	PickedUpAt        *time.Time `json:"picked_up_at,omitempty"`
	DeliveredAt       *time.Time `json:"delivered_at,omitempty"`
	Latitude          *float64   `json:"latitude,omitempty"`
	Longitude         *float64   `json:"longitude,omitempty"`
	LocationAt        *time.Time `json:"location_at,omitempty"`
	ActiveOffers      int        `json:"active_offers"`
	ExpiredOffers     int        `json:"expired_offers"`
	LatestOfferAt     *time.Time `json:"latest_offer_at,omitempty"`
	DeliveryLatitude  *float64   `json:"delivery_latitude,omitempty"`
	DeliveryLongitude *float64   `json:"delivery_longitude,omitempty"`
}

type DelayClassification struct {
	Delayed          bool          `json:"delayed"`
	Reason           string        `json:"reason"`
	Explanation      string        `json:"explanation"`
	CurrentStatus    string        `json:"current_status"`
	Elapsed          time.Duration `json:"-"`
	ElapsedSeconds   int64         `json:"elapsed_seconds"`
	ThresholdSeconds int64         `json:"threshold_seconds"`
}

func (s *Service) GetOrderStatus(
	ctx context.Context,
	customerID uuid.UUID,
	orderID uuid.UUID,
) (*OrderContext, error) {
	var result OrderContext

	err := s.db.QueryRow(ctx, `
    SELECT
    o.id,
    o.status,
    o.payment_status,
    o.rider_id,
    o.created_at,
    o.updated_at,
    o.assigned_at,
    o.accepted_at,
    o.ready_at,
    o.picked_up_at,
    o.delivered_at,
    r.last_latitude,
    r.last_longitude,
    r.last_location_at,
	o.delivery_latitude::double precision,
	o.delivery_longitude::double precision,
    (
    SELECT COUNT(*)
    FROM dispatch_offers d
    WHERE d.order_id = o.id
      AND d.status = 'OFFERED'
      AND d.expires_at > NOW()
    ) AS active_offers,
    (
    SELECT COUNT(*)
    FROM dispatch_offers d
    WHERE d.order_id = o.id
      AND d.status = 'EXPIRED'
    ) AS expired_offers,
    (
    SELECT MAX(d.offered_at)
    FROM dispatch_offers d
    WHERE d.order_id = o.id
    ) AS latest_offer_at
    FROM orders o
    LEFT JOIN riders r ON r.user_id = o.rider_id
    WHERE o.id = $1
      AND o.customer_id = $2
  `, orderID, customerID).Scan(
		&result.OrderID,
		&result.Status,
		&result.PaymentStatus,
		&result.RiderID,
		&result.CreatedAt,
		&result.UpdatedAt,
		&result.AssignedAt,
		&result.AcceptedAt,
		&result.ReadyAt,
		&result.PickedUpAt,
		&result.DeliveredAt,
		&result.Latitude,
		&result.Longitude,
		&result.LocationAt,
		&result.DeliveryLatitude,
		&result.DeliveryLongitude,
		&result.ActiveOffers,
		&result.ExpiredOffers,
		&result.LatestOfferAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("retrieve order support context: %w", err)
	}

	return &result, nil
}

// GetRiderLocation returns the latest persisted location for an order's rider.
// The location is considered stale after 60 seconds.
func (s *Service) GetRiderLocation(
	ctx context.Context,
	customerID uuid.UUID,
	orderID uuid.UUID,
) (map[string]any, error) {
	order, err := s.GetOrderStatus(ctx, customerID, orderID)
	if err != nil {
		return nil, err
	}

	if order.RiderID == nil {
		return map[string]any{
			"assigned": false,
			"message":  "No rider has been assigned yet.",
		}, nil
	}

	if order.Latitude == nil || order.Longitude == nil || order.LocationAt == nil {
		return map[string]any{
			"assigned":           true,
			"rider_id":           order.RiderID,
			"location_available": false,
		}, nil
	}

	age := time.Since(*order.LocationAt)
	if age < 0 {
		age = 0
	}

	return map[string]any{
		"assigned":             true,
		"rider_id":             order.RiderID,
		"latitude":             order.Latitude,
		"longitude":            order.Longitude,
		"recorded_at":          order.LocationAt,
		"location_age_seconds": int64(age.Seconds()),
		"location_stale":       age > 60*time.Second,
	}, nil
}

// ClassifyDelay uses explicit operational thresholds.
// These are demo heuristics, not guaranteed delivery SLAs.
func (s *Service) ClassifyDelay(
	ctx context.Context,
	customerID uuid.UUID,
	orderID uuid.UUID,
) (*DelayClassification, error) {
	order, err := s.GetOrderStatus(ctx, customerID, orderID)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()

	result := &DelayClassification{
		CurrentStatus: order.Status,
		Reason:        "no_delay_detected",
		Explanation:   "No delay condition has been identified from the available order data.",
	}

	var referenceTime time.Time
	var threshold time.Duration

	switch order.Status {
	case "PLACED":
		if order.PaymentStatus != "SUCCEEDED" {
			result.Reason = "payment_pending"
			result.Explanation = "Payment has not been confirmed. Restaurant acceptance is blocked until payment succeeds."
			return result, nil
		}
		referenceTime = order.CreatedAt
		threshold = 5 * time.Minute
		result.Reason = "restaurant_acceptance"
		result.Explanation = "Payment succeeded, but the order is still awaiting restaurant acceptance."

	case "ACCEPTED":
		if order.AcceptedAt == nil {
			return result, nil
		}
		referenceTime = *order.AcceptedAt
		threshold = 15 * time.Minute
		result.Reason = "restaurant_preparation"
		result.Explanation = "The restaurant accepted the order, but it has not yet been marked READY."

	case "READY":
		if order.RiderID == nil {
			referenceTime = order.ReadyAtOrCreated()
			threshold = 2 * time.Minute
			result.Reason = "rider_assignment"
			if order.ExpiredOffers > 0 {
				result.Explanation = "The order has expired rider offers and currently has no assigned rider."
			} else if order.ActiveOffers > 0 {
				result.Explanation = "The order is awaiting a rider's response to an active offer."
			} else {
				result.Explanation = "The order is READY but no rider is currently assigned."
			}
		} else {
			referenceTime = order.ReadyAtOrCreated()
			threshold = 10 * time.Minute
			result.Reason = "pickup_wait"
			result.Explanation = "A rider is assigned, but the order has not yet been marked PICKED_UP."
		}

	case "PICKED_UP":
		if order.PickedUpAt == nil {
			return result, nil
		}
		referenceTime = *order.PickedUpAt
		threshold = 30 * time.Minute
		result.Reason = "in_transit"
		result.Explanation = "The order has been picked up and is still in transit. Check the latest rider location for tracking information."

	case "DELIVERED":
		result.Reason = "delivered"
		result.Explanation = "The order has been marked DELIVERED."
		return result, nil

	case "CANCELLED":
		result.Reason = "cancelled"
		result.Explanation = "The order has been cancelled."
		return result, nil

	default:
		return result, nil
	}

	elapsed := now.Sub(referenceTime)
	if elapsed < 0 {
		elapsed = 0
	}

	result.Elapsed = elapsed
	result.ElapsedSeconds = int64(elapsed.Seconds())
	result.ThresholdSeconds = int64(threshold.Seconds())
	result.Delayed = elapsed >= threshold

	if !result.Delayed {
		result.Reason = "within_expected_window"
		result.Explanation = "The order is still within the configured operational threshold for its current stage."
	}

	return result, nil
}

func (o *OrderContext) ReadyAtOrCreated() time.Time {
	if o.ReadyAt != nil {
		return *o.ReadyAt
	}
	return o.CreatedAt
}

// GetDeliveryETA calculates a heuristic ETA from verified order and rider data.
func (s *Service) GetDeliveryETA(
	ctx context.Context,
	customerID uuid.UUID,
	orderID uuid.UUID,
) (tracking.ETA, error) {
	order, err := s.GetOrderStatus(ctx, customerID, orderID)
	if err != nil {
		return tracking.ETA{}, err
	}

	return tracking.CalculateETA(
		order.Status,
		order.Latitude,
		order.Longitude,
		order.DeliveryLatitude,
		order.DeliveryLongitude,
		order.LocationAt,
		time.Now().UTC(),
	), nil
}
