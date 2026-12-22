package riders

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wiptrax/tomato/internal/auth"
)

func TestAcceptOfferConcurrentCapacityTwo(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	customerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()
	orderIDs := []uuid.UUID{uuid.New(), uuid.New()}
	offerIDs := []uuid.UUID{uuid.New(), uuid.New()}

	userIDs := []uuid.UUID{customerID, restaurantID, riderID}

	// Clean up only records created by this test.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM dispatch_offers WHERE order_id = ANY($1::uuid[])`,
			orderIDs,
		)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM orders WHERE id = ANY($1::uuid[])`,
			orderIDs,
		)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`,
			userIDs,
		)
	})

	// Create isolated users and role profiles.
	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Concurrency Test Customer', $4),
			($2, 'restaurant', 'Concurrency Test Restaurant', $5),
			($3, 'rider', 'Concurrency Test Rider', $6)
	`, customerID, restaurantID, riderID,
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
		t.Fatalf("create customer profile: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO restaurants (user_id, name) VALUES ($1, $2)`,
		restaurantID, "Concurrency Test Restaurant",
	)
	if err != nil {
		t.Fatalf("create restaurant profile: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO riders (user_id, capacity, is_active) VALUES ($1, 2, TRUE)`,
		riderID,
	)
	if err != nil {
		t.Fatalf("create rider profile: %v", err)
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
			INSERT INTO dispatch_offers (
				id, order_id, rider_id, status, expires_at
			)
			VALUES ($1, $2, $3, 'OFFERED', NOW() + INTERVAL '5 minutes')
		`, offerIDs[i], orderID, riderID)
		if err != nil {
			t.Fatalf("create offer %d: %v", i, err)
		}
	}

	handler := NewHandler(pool, nil, time.Minute)

	start := make(chan struct{})
	statuses := make(chan int, 2)

	var wg sync.WaitGroup

	for _, offerID := range offerIDs {
		wg.Add(1)

		go func(offerID uuid.UUID) {
			defer wg.Done()

			<-start

			req := httptest.NewRequest(
				http.MethodPost,
				fmt.Sprintf("/riders/%s/offers/%s/accept", riderID, offerID),
				nil,
			)

			routeCtx := chi.NewRouteContext()
			routeCtx.URLParams.Add("id", riderID.String())
			routeCtx.URLParams.Add("offerId", offerID.String())

			req = req.WithContext(
				context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx),
			)
			req = req.WithContext(
				auth.WithIdentity(req.Context(), auth.Identity{
					UserID: riderID,
					Role:   auth.RoleRider,
				}),
			)

			recorder := httptest.NewRecorder()
			handler.AcceptOffer(recorder, req)

			statuses <- recorder.Code
		}(offerID)
	}

	close(start)
	wg.Wait()
	close(statuses)

	successes := 0
	conflicts := 0

	for status := range statuses {
		switch status {
		case http.StatusOK:
			successes++
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("unexpected HTTP status: %d", status)
		}
	}

	if successes != 2 || conflicts != 0 {
		t.Fatalf(
			"expected two acceptances and zero conflicts; got success=%d conflict=%d",
			successes, conflicts,
		)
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

	if assignedOrders != 2 {
		t.Fatalf("expected exactly two assigned orders, got %d", assignedOrders)
	}

	var acceptedOffers int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM dispatch_offers
		WHERE rider_id = $1
		  AND order_id = ANY($2::uuid[])
		  AND status = 'ACCEPTED'
	`, riderID, orderIDs).Scan(&acceptedOffers)
	if err != nil {
		t.Fatalf("count accepted offers: %v", err)
	}

	if acceptedOffers != 2 {
		t.Fatalf("expected exactly two accepted offers, got %d", acceptedOffers)
	}
}

func TestAcceptExpiredOfferSchedulesRetry(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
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
			`DELETE FROM outbox_events WHERE aggregate_id = $1`, orderID)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM dispatch_offers WHERE id = $1`, offerID)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM orders WHERE id = $1`, orderID)
		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`, userIDs)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Expired Offer Customer', $4),
			($2, 'restaurant', 'Expired Offer Restaurant', $5),
			($3, 'rider', 'Expired Offer Rider', $6)
	`,
		customerID, restaurantID, riderID,
		fmt.Sprintf("%s@test.invalid", customerID),
		fmt.Sprintf("%s@test.invalid", restaurantID),
		fmt.Sprintf("%s@test.invalid", riderID),
	)
	if err != nil {
		t.Fatalf("create users: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO customers (user_id) VALUES ($1)`, customerID)
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO restaurants (user_id, name) VALUES ($1, $2)`,
		restaurantID, "Expired Offer Restaurant")
	if err != nil {
		t.Fatalf("create restaurant: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO riders (user_id) VALUES ($1)`, riderID)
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

	handler := NewHandler(pool, nil, time.Minute)

	req := httptest.NewRequest(
		http.MethodPost,
		fmt.Sprintf("/riders/%s/offers/%s/accept", riderID, offerID),
		nil,
	)

	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", riderID.String())
	routeCtx.URLParams.Add("offerId", offerID.String())

	req = req.WithContext(
		context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx),
	)
	req = req.WithContext(
		auth.WithIdentity(req.Context(), auth.Identity{
			UserID: riderID,
			Role:   auth.RoleRider,
		}),
	)

	recorder := httptest.NewRecorder()
	handler.AcceptOffer(recorder, req)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("expected HTTP 409, got %d: %s",
			recorder.Code, recorder.Body.String())
	}

	if !strings.Contains(recorder.Body.String(), "OFFER_EXPIRED") {
		t.Fatalf("expected OFFER_EXPIRED response, got: %s",
			recorder.Body.String())
	}

	var offerStatus string
	err = pool.QueryRow(ctx,
		`SELECT status FROM dispatch_offers WHERE id = $1`,
		offerID,
	).Scan(&offerStatus)
	if err != nil {
		t.Fatalf("read offer status: %v", err)
	}
	if offerStatus != "EXPIRED" {
		t.Fatalf("expected offer EXPIRED, got %s", offerStatus)
	}

	var assignedRider *uuid.UUID
	var orderStatus string
	err = pool.QueryRow(ctx, `
		SELECT status, rider_id FROM orders WHERE id = $1
	`, orderID).Scan(&orderStatus, &assignedRider)
	if err != nil {
		t.Fatalf("read order: %v", err)
	}
	if orderStatus != "READY" || assignedRider != nil {
		t.Fatalf("expected READY and unassigned order; status=%s rider=%v",
			orderStatus, assignedRider)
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
		t.Fatalf("expected exactly one pending retry event, got %d",
			retryEvents)
	}
}
