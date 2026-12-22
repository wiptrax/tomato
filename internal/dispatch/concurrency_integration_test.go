package dispatch

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestConcurrentDispatchRespectsRiderCapacity(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	redisAddr := os.Getenv("TEST_REDIS_ADDR")

	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	poolConfig.MaxConns = 5

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	rdb := redis.NewClient(&redis.Options{
		Addr: redisAddr,
	})
	t.Cleanup(func() {
		_ = rdb.Close()
	})

	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping test Redis: %v", err)
	}

	customerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()

	orderIDs := []uuid.UUID{uuid.New(), uuid.New()}

	userIDs := []uuid.UUID{
		customerID,
		restaurantID,
		riderID,
	}

	const (
		restaurantLat = 26.1445
		restaurantLon = 91.7362
	)

	// Register cleanup after pool/Redis cleanup registration.
	// LIFO cleanup ensures records are removed before clients close.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = rdb.ZRem(
			cleanupCtx,
			riderLocationsKey,
			riderID.String(),
		).Result()

		_, _ = rdb.Del(
			cleanupCtx,
			"tomato:rider:online:"+riderID.String(),
		).Result()

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM outbox_events
			WHERE aggregate_id = ANY($1::uuid[])
		`, orderIDs)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM dispatch_offers
			WHERE order_id = ANY($1::uuid[])
		`, orderIDs)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM orders
			WHERE id = ANY($1::uuid[])
		`, orderIDs)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM users
			WHERE id = ANY($1::uuid[])
		`, userIDs)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Dispatch Test Customer', $4),
			($2, 'restaurant', 'Dispatch Test Restaurant', $5),
			($3, 'rider', 'Dispatch Test Rider', $6)
	`,
		customerID,
		restaurantID,
		riderID,
		fmt.Sprintf("%s@test.invalid", customerID),
		fmt.Sprintf("%s@test.invalid", restaurantID),
		fmt.Sprintf("%s@test.invalid", riderID),
	)
	if err != nil {
		t.Fatalf("create test users: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO customers (user_id) VALUES ($1)`,
		customerID,
	)
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO restaurants (
			user_id, name, latitude, longitude
		)
		VALUES ($1, $2, $3, $4)
	`,
		restaurantID,
		"Dispatch Test Restaurant",
		restaurantLat,
		restaurantLon,
	)
	if err != nil {
		t.Fatalf("create restaurant: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO riders (user_id, capacity, is_active)
		VALUES ($1, 1, TRUE)
	`, riderID)
	if err != nil {
		t.Fatalf("create rider: %v", err)
	}

	for i, orderID := range orderIDs {
		_, err = pool.Exec(ctx, `
			INSERT INTO orders (
				id, customer_id, restaurant_id, status,
				payment_status, subtotal_amount, delivery_fee,
				total_amount
			)
			VALUES ($1, $2, $3, 'READY', 'SUCCEEDED', 100, 0, 100)
		`, orderID, customerID, restaurantID)
		if err != nil {
			t.Fatalf("create order %d: %v", i, err)
		}

		_, err = pool.Exec(ctx, `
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
					'order_id', $1::text,
					'status', 'READY'
				)
			)
		`, orderID)
		if err != nil {
			t.Fatalf("create outbox event %d: %v", i, err)
		}
	}

	// Make exactly one rider visible and online in Redis.
	_, err = rdb.GeoAdd(ctx, riderLocationsKey, &redis.GeoLocation{
		Name:      riderID.String(),
		Longitude: restaurantLon,
		Latitude:  restaurantLat,
	}).Result()
	if err != nil {
		t.Fatalf("add rider GEO location: %v", err)
	}

	err = rdb.Set(
		ctx,
		"tomato:rider:online:"+riderID.String(),
		"1",
		time.Minute,
	).Err()
	if err != nil {
		t.Fatalf("set rider online: %v", err)
	}

	service := NewService(pool, rdb, 30*time.Second, 5)

	start := make(chan struct{})
	results := make(chan error, 2)

	var wg sync.WaitGroup

	for i := 0; i < 2; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			processed, err := service.ProcessOne(ctx)
			if err != nil {
				results <- err
				return
			}
			if !processed {
				// Another worker may have claimed the event, or the remaining
				// event may have been rescheduled because rider capacity is full.
				results <- nil
				return
			}

			results <- nil
		}()
	}

	close(start)
	wg.Wait()
	close(results)

	for err := range results {
		if err != nil {
			t.Errorf("concurrent dispatch: %v", err)
		}
	}

	var activeOffers int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM dispatch_offers
		WHERE rider_id = $1
		  AND order_id = ANY($2::uuid[])
		  AND status = 'OFFERED'
		  AND expires_at > NOW()
	`, riderID, orderIDs).Scan(&activeOffers)
	if err != nil {
		t.Fatalf("count active offers: %v", err)
	}

	if activeOffers != 1 {
		t.Fatalf("expected exactly one active offer, got %d", activeOffers)
	}

	var pendingEvents int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM outbox_events
		WHERE aggregate_id = ANY($1::uuid[])
		  AND event_type = 'order.status_changed'
		  AND processed_at IS NULL
	`, orderIDs).Scan(&pendingEvents)
	if err != nil {
		t.Fatalf("count pending events: %v", err)
	}

	if pendingEvents != 1 {
		t.Fatalf("expected one pending retry event, got %d", pendingEvents)
	}

	var assignedOrders int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM orders
		WHERE rider_id = $1
		  AND id = ANY($2::uuid[])
	`, riderID, orderIDs).Scan(&assignedOrders)
	if err != nil {
		t.Fatalf("count assigned orders: %v", err)
	}

	if assignedOrders != 0 {
		t.Fatalf("expected zero assigned orders before acceptance, got %d", assignedOrders)
	}
}

func TestExpireOfferSchedulesRetry(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	poolConfig.MaxConns = 3

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping database: %v", err)
	}

	customerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()
	orderID := uuid.New()
	offerID := uuid.New()

	userIDs := []uuid.UUID{customerID, restaurantID, riderID}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM outbox_events WHERE aggregate_id = $1`,
			orderID,
		)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM dispatch_offers WHERE id = $1`,
			offerID,
		)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM orders WHERE id = $1`,
			orderID,
		)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`,
			userIDs,
		)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Expiry Test Customer', $4),
			($2, 'restaurant', 'Expiry Test Restaurant', $5),
			($3, 'rider', 'Expiry Test Rider', $6)
	`,
		customerID,
		restaurantID,
		riderID,
		fmt.Sprintf("%s@test.invalid", customerID),
		fmt.Sprintf("%s@test.invalid", restaurantID),
		fmt.Sprintf("%s@test.invalid", riderID),
	)
	if err != nil {
		t.Fatalf("create users: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO customers (user_id) VALUES ($1)`,
		customerID,
	)
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO restaurants (user_id, name) VALUES ($1, $2)`,
		restaurantID, "Expiry Test Restaurant",
	)
	if err != nil {
		t.Fatalf("create restaurant: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO riders (user_id) VALUES ($1)`,
		riderID,
	)
	if err != nil {
		t.Fatalf("create rider: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, restaurant_id, status,
			payment_status, subtotal_amount, delivery_fee, total_amount
		)
		VALUES ($1, $2, $3, 'READY', 'SUCCEEDED', 100, 0, 100)
	`, orderID, customerID, restaurantID)
	if err != nil {
		t.Fatalf("create order: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO dispatch_offers (
			id, order_id, rider_id, status, offered_at, expires_at
		)
		VALUES (
			$1, $2, $3, 'OFFERED',
			NOW() - INTERVAL '2 minutes',
			NOW() - INTERVAL '1 minute'
		)
	`, offerID, orderID, riderID)
	if err != nil {
		t.Fatalf("create expired offer: %v", err)
	}

	service := NewService(pool, nil, 30*time.Second, 5)

	// ExpireOne processes the oldest expired offer globally.
	// Keep processing until our specific test offer is expired.
	var offerStatus string

	for i := 0; i < 100; i++ {
		processed, err := service.ExpireOne(ctx)
		if err != nil {
			t.Fatalf("expire offer: %v", err)
		}

		err = pool.QueryRow(ctx, `
			SELECT status
			FROM dispatch_offers
			WHERE id = $1
		`, offerID).Scan(&offerStatus)
		if err != nil {
			t.Fatalf("check test offer status: %v", err)
		}

		if offerStatus == "EXPIRED" {
			break
		}

		if !processed {
			t.Fatalf("no expired offer processed; test offer status=%s", offerStatus)
		}
	}

	if offerStatus != "EXPIRED" {
		t.Fatalf("test offer was not expired after 100 attempts; status=%s", offerStatus)
	}

	var respondedAt *time.Time

	err = pool.QueryRow(ctx, `
		SELECT status, responded_at
		FROM dispatch_offers
		WHERE id = $1
	`, offerID).Scan(&offerStatus, &respondedAt)
	if err != nil {
		t.Fatalf("read expired offer: %v", err)
	}

	if offerStatus != "EXPIRED" {
		t.Fatalf("expected EXPIRED offer, got %s", offerStatus)
	}
	if respondedAt == nil {
		t.Fatal("expected responded_at to be set")
	}

	var retryEvents int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM outbox_events
		WHERE aggregate_id = $1
		  AND event_type = 'order.status_changed'
		  AND processed_at IS NULL
		  AND payload->>'status' = 'READY'
	`, orderID).Scan(&retryEvents)
	if err != nil {
		t.Fatalf("count retry events: %v", err)
	}

	if retryEvents != 1 {
		t.Fatalf("expected one pending READY retry event, got %d", retryEvents)
	}
}
