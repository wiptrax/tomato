package tracking

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
)

func TestTrackStreamsSnapshotAndLiveEvents(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	redisURL := os.Getenv("TEST_REDIS_URL")

	if databaseURL == "" || redisURL == "" {
		t.Skip("TEST_DATABASE_URL and TEST_REDIS_URL are required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(pool.Close)

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	redisOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse Redis URL: %v", err)
	}

	rdb := redis.NewClient(redisOptions)
	t.Cleanup(func() {
		_ = rdb.Close()
	})

	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping Redis: %v", err)
	}

	customerID := uuid.New()
	restaurantID := uuid.New()
	riderID := uuid.New()
	orderID := uuid.New()

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM orders WHERE id = $1`, orderID)

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`,
			[]uuid.UUID{customerID, restaurantID, riderID})
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Tracking Test Customer', $4),
			($2, 'restaurant', 'Tracking Test Restaurant', $5),
			($3, 'rider', 'Tracking Test Rider', $6)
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
		customerID)
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO restaurants (user_id, name)
		VALUES ($1, $2)
	`, restaurantID, "Tracking Test Restaurant")
	if err != nil {
		t.Fatalf("create restaurant: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO riders (
			user_id, capacity, is_active,
			last_latitude, last_longitude, last_location_at
		)
		VALUES ($1, 1, TRUE, 26.1445, 91.7362, NOW())
	`, riderID)
	if err != nil {
		t.Fatalf("create rider: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, restaurant_id, rider_id,
			status, payment_status,
			subtotal_amount, delivery_fee, total_amount,
			delivery_latitude, delivery_longitude
		)
		VALUES (
			$1, $2, $3, $4,
			'PICKED_UP', 'SUCCEEDED',
			100, 0, 100,
			26.1500, 91.7400
		)
	`, orderID, customerID, restaurantID, riderID)
	if err != nil {
		t.Fatalf("create order: %v", err)
	}

	handler := NewHandler(pool, rdb)

	router := chi.NewRouter()
	router.Get("/api/orders/{id}/track", func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		identityCtx := auth.WithIdentity(
			r.Context(),
			auth.Identity{
				UserID: customerID,
				Role:   auth.RoleCustomer,
			},
		)

		handler.Track(w, r.WithContext(identityCtx))
	})

	server := httptest.NewServer(router)
	defer server.Close()

	requestCtx, requestCancel := context.WithTimeout(
		context.Background(), 20*time.Second,
	)
	defer requestCancel()

	req, err := http.NewRequestWithContext(
		requestCtx,
		http.MethodGet,
		server.URL+"/api/orders/"+orderID.String()+"/track",
		nil,
	)
	if err != nil {
		t.Fatalf("create tracking request: %v", err)
	}

	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request tracking stream: %v", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		t.Fatalf("tracking status = %d, want 200", response.StatusCode)
	}

	if contentType := response.Header.Get("Content-Type"); !strings.HasPrefix(
		contentType, "text/event-stream",
	) {
		t.Fatalf("Content-Type = %q, want text/event-stream", contentType)
	}

	reader := bufio.NewReader(response.Body)

	eventName, data, err := readTrackingTestEvent(reader)
	if err != nil {
		t.Fatalf("read initial SSE event: %v", err)
	}

	if eventName != "tracking.snapshot" {
		t.Fatalf("first event = %q, want tracking.snapshot", eventName)
	}

	if !strings.Contains(data, orderID.String()) {
		t.Fatalf("snapshot does not contain order ID: %s", data)
	}

	if !strings.Contains(data, `"status":"PICKED_UP"`) {
		t.Fatalf("snapshot has unexpected status: %s", data)
	}

	// Publish only after receiving the snapshot. This ensures the
	// HTTP subscriber is already listening for subsequent events.
	err = Publish(
		requestCtx,
		rdb,
		orderID,
		"rider.location",
		map[string]any{
			"rider_id":  riderID,
			"latitude":  26.1450,
			"longitude": 91.7370,
		},
	)
	if err != nil {
		t.Fatalf("publish rider location: %v", err)
	}

	eventName, data, err = readTrackingTestEvent(reader)
	if err != nil {
		t.Fatalf("read live SSE event: %v", err)
	}

	if eventName != "rider.location" {
		t.Fatalf("live event = %q, want rider.location", eventName)
	}

	if !strings.Contains(data, riderID.String()) {
		t.Fatalf("live event does not contain rider ID: %s", data)
	}
}

func readTrackingTestEvent(
	reader *bufio.Reader,
) (string, string, error) {
	var eventName string
	var data string

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", "", err
		}

		line = strings.TrimSpace(line)

		if line == "" {
			if eventName != "" {
				return eventName, data, nil
			}
			continue
		}

		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimPrefix(line, "event: ")
		}

		if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
}
