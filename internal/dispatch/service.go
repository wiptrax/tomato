package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const (
	riderLocationsKey = "tomato:riders:locations"
	retryDelay        = 10 * time.Second
)

type Service struct {
	db           *pgxpool.Pool
	redis        *redis.Client
	offerTimeout time.Duration
	radiusKM     float64
}

func NewService(
	db *pgxpool.Pool,
	rdb *redis.Client,
	offerTimeout time.Duration,
	radiusKM float64,
) *Service {
	return &Service{
		db:           db,
		redis:        rdb,
		offerTimeout: offerTimeout,
		radiusKM:     radiusKM,
	}
}

type statusChangedPayload struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status"`
}

// ProcessOne claims and processes at most one pending order event.
func (s *Service) ProcessOne(ctx context.Context) (bool, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin outbox transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var eventID uuid.UUID
	var payload []byte

	err = tx.QueryRow(ctx, `
		SELECT id, payload
		FROM outbox_events
		WHERE processed_at IS NULL
		  AND available_at <= NOW()
		  AND event_type = 'order.status_changed'
		ORDER BY created_at
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	`).Scan(&eventID, &payload)

	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim outbox event: %w", err)
	}

	var event statusChangedPayload
	if err := json.Unmarshal(payload, &event); err != nil {
		return false, fmt.Errorf("decode outbox payload: %w", err)
	}

	orderID, err := uuid.Parse(event.OrderID)
	if err != nil {
		return false, fmt.Errorf("invalid order ID in outbox: %w", err)
	}

	// Only READY orders require rider dispatch.
	if event.Status != "READY" {
		_, err = tx.Exec(ctx, `
			UPDATE outbox_events
			SET processed_at = NOW()
			WHERE id = $1
		`, eventID)
		if err != nil {
			return false, fmt.Errorf("complete irrelevant event: %w", err)
		}
		return true, tx.Commit(ctx)
	}

	var latitude, longitude *float64

	err = tx.QueryRow(ctx, `
		SELECT latitude, longitude
		FROM restaurants
		WHERE user_id = (
			SELECT restaurant_id FROM orders WHERE id = $1
		)
	`, orderID).Scan(&latitude, &longitude)
	if err != nil {
		return false, fmt.Errorf("load restaurant location: %w", err)
	}

	if latitude == nil || longitude == nil {
		return false, fmt.Errorf("restaurant %s has no dispatch coordinates", orderID)
	}

	locations, err := s.redis.GeoSearchLocation(
		ctx,
		riderLocationsKey,
		&redis.GeoSearchLocationQuery{
			GeoSearchQuery: redis.GeoSearchQuery{
				Longitude:  *longitude,
				Latitude:   *latitude,
				Radius:     s.radiusKM,
				RadiusUnit: "km",
				Sort:       "ASC",
			},
			WithDist: true,
		},
	).Result()
	if err != nil {
		return false, fmt.Errorf("search nearby riders: %w", err)
	}

	log.Printf(
		"DISPATCH DEBUG: order=%s restaurant=(%.6f,%.6f) radius=%.2f candidates=%d",
		orderID,
		*latitude,
		*longitude,
		s.radiusKM,
		len(locations),
	)

	for _, location := range locations {
		riderID, err := uuid.Parse(location.Name)
		if err != nil {
			continue
		}

		online, err := s.redis.Exists(
			ctx, "tomato:rider:online:"+riderID.String(),
		).Result()
		if err != nil {
			return false, fmt.Errorf("check rider online status: %w", err)
		}

		log.Printf(
			"DISPATCH DEBUG: rider=%s online_key_exists=%d",
			riderID,
			online,
		)

		if online == 0 {
			continue
		}

		// Lock the rider first. Separate statements ensure the
		// subsequent capacity query sees commits made while waiting.
		var lockedID uuid.UUID

		err = tx.QueryRow(ctx, `
			SELECT user_id
			FROM riders
			WHERE user_id = $1
			AND is_active = TRUE
			FOR UPDATE
		`, riderID).Scan(&lockedID)

		if errors.Is(err, pgx.ErrNoRows) {
			log.Printf(
				"DISPATCH DEBUG: skipping rider=%s reason=inactive_or_missing",
				riderID,
			)
			continue
		}
		if err != nil {
			return false, fmt.Errorf("lock rider: %w", err)
		}

		var capacity int
		err = tx.QueryRow(ctx, `
			SELECT capacity
			FROM riders
			WHERE user_id = $1
			AND is_active = TRUE
		`, riderID).Scan(&capacity)

		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("load rider capacity: %w", err)
		}

		var occupied int
		err = tx.QueryRow(ctx, `
			SELECT
				(
					SELECT COUNT(*)
					FROM orders o
					WHERE o.rider_id = $1
					AND o.status IN ('READY', 'PICKED_UP')
				)
				+
				(
					SELECT COUNT(*)
					FROM dispatch_offers d
					WHERE d.rider_id = $1
					AND d.status = 'OFFERED'
					AND d.expires_at > NOW()
				)
		`, riderID).Scan(&occupied)

		if err != nil {
			return false, fmt.Errorf("count rider workload: %w", err)
		}

		log.Printf(
			"DISPATCH DEBUG: order=%s rider=%s capacity=%d occupied=%d",
			orderID,
			riderID,
			capacity,
			occupied,
		)

		if occupied >= capacity {
			log.Printf(
				"DISPATCH DEBUG: skipping rider=%s reason=capacity_full",
				riderID,
			)
			continue
		}

		// Reuse an expired or rejected offer for this rider.
		// The unique (order_id, rider_id) constraint remains intact.
		var existingStatus string
		err = tx.QueryRow(ctx, `
                    SELECT status
                    FROM dispatch_offers
                    WHERE order_id = $1
                      AND rider_id = $2
            `, orderID, riderID).Scan(&existingStatus)

		if err == nil {
			if existingStatus != "EXPIRED" && existingStatus != "REJECTED" {
				log.Printf(
					"DISPATCH DEBUG: skipping order=%s rider=%s reason=existing_offer status=%s",
					orderID,
					riderID,
					existingStatus,
				)
				continue
			}

			_, err = tx.Exec(ctx, `
                            UPDATE dispatch_offers
                            SET status = 'OFFERED',
                                offered_at = NOW(),
                                expires_at = NOW() + $3::interval,
                                responded_at = NULL
                            WHERE order_id = $1
                              AND rider_id = $2
                              AND status IN ('EXPIRED', 'REJECTED')
                    `, orderID, riderID, s.offerTimeout.String())

			if err != nil {
				return false, fmt.Errorf("reactivate rider offer: %w", err)
			}
		} else if errors.Is(err, pgx.ErrNoRows) {
			_, err = tx.Exec(ctx, `
                            INSERT INTO dispatch_offers (
                                    order_id, rider_id, status, expires_at
                            )
                            VALUES ($1, $2, 'OFFERED', NOW() + $3::interval)
                    `, orderID, riderID, s.offerTimeout.String())

			if err != nil {
				return false, fmt.Errorf("create rider offer: %w", err)
			}
		} else {
			return false, fmt.Errorf("check previous rider offer: %w", err)
		}

		_, err = tx.Exec(ctx, `
			UPDATE outbox_events
			SET processed_at = NOW()
			WHERE id = $1
		`, eventID)
		if err != nil {
			return false, fmt.Errorf("complete dispatch event: %w", err)
		}

		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit dispatch offer: %w", err)
		}

		log.Printf(
			"DISPATCH DEBUG: SUCCESS offer created/reactivated order=%s rider=%s",
			orderID,
			riderID,
		)

		return true, nil
	}

	// No eligible rider yet. Keep the event pending for another attempt.
	log.Printf(
		"DISPATCH DEBUG: no eligible rider order=%s candidates=%d",
		orderID,
		len(locations),
	)

	_, err = tx.Exec(ctx, `
		UPDATE outbox_events
		SET available_at = NOW() + INTERVAL '10 seconds',
		    attempts = attempts + 1,
		    last_error = 'No eligible online rider found'
		WHERE id = $1
	`, eventID)
	if err != nil {
		return false, fmt.Errorf("reschedule dispatch event: %w", err)
	}

	return true, tx.Commit(ctx)
}

// ExpireOne expires one timed-out offer and schedules another dispatch attempt.
func (s *Service) ExpireOne(ctx context.Context) (bool, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin offer expiry transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var (
		offerID uuid.UUID
		orderID uuid.UUID
	)

	err = tx.QueryRow(ctx, `
		SELECT id, order_id
		FROM dispatch_offers
		WHERE status = 'OFFERED'
		  AND expires_at <= NOW()
		ORDER BY expires_at
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	`).Scan(&offerID, &orderID)

	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim expired offer: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE dispatch_offers
		SET status = 'EXPIRED',
		    responded_at = NOW()
		WHERE id = $1
		  AND status = 'OFFERED'
	`, offerID)
	if err != nil {
		return false, fmt.Errorf("expire dispatch offer: %w", err)
	}

	var shouldRetry bool
	err = tx.QueryRow(ctx, `
		SELECT status = 'READY' AND rider_id IS NULL
		FROM orders
		WHERE id = $1
		FOR UPDATE
	`, orderID).Scan(&shouldRetry)

	if errors.Is(err, pgx.ErrNoRows) {
		return true, tx.Commit(ctx)
	}
	if err != nil {
		return false, fmt.Errorf("check order before retry: %w", err)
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
			return false, fmt.Errorf("schedule next rider offer: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit offer expiry: %w", err)
	}

	return true, nil
}
