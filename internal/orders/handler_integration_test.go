package orders

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wiptrax/tomato/internal/auth"
)

func TestCreateOrderIdempotencyIntegration(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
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

	customerID := uuid.New()
	restaurantID := uuid.New()
	menuItemID := uuid.New()

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM orders WHERE customer_id = $1`,
			customerID,
		)

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM menu_items WHERE id = $1`,
			menuItemID,
		)

		_, _ = pool.Exec(cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`,
			[]uuid.UUID{customerID, restaurantID},
		)
	})

	_, err = pool.Exec(ctx, `
		INSERT INTO users (id, role, name, email)
		VALUES
			($1, 'customer', 'Idempotency Test Customer', $3),
			($2, 'restaurant', 'Idempotency Test Restaurant', $4)
	`,
		customerID,
		restaurantID,
		fmt.Sprintf("%s@test.invalid", customerID),
		fmt.Sprintf("%s@test.invalid", restaurantID),
	)
	if err != nil {
		t.Fatalf("create users: %v", err)
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO customers (user_id) VALUES ($1)`,
		customerID,
	)
	if err != nil {
		t.Fatalf("create customer profile: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO restaurants (user_id, name)
		VALUES ($1, $2)
	`, restaurantID, "Idempotency Test Restaurant")
	if err != nil {
		t.Fatalf("create restaurant profile: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO menu_items (
			id, restaurant_id, name, price, is_available
		)
		VALUES ($1, $2, $3, $4, TRUE)
	`, menuItemID, restaurantID, "Test Meal", int64(500))
	if err != nil {
		t.Fatalf("create menu item: %v", err)
	}

	handler := NewHandler(pool, nil)

	baseRequest := CreateOrderRequest{
		RestaurantID: restaurantID,
		Items: []OrderItemInput{
			{
				MenuItemID: menuItemID,
				Quantity:   1,
			},
		},
		DeliveryAddress: json.RawMessage(
			`{"line1":"123 Test Street","city":"Test City"}`,
		),
	}

	body, err := json.Marshal(baseRequest)
	if err != nil {
		t.Fatalf("marshal order request: %v", err)
	}

	// Scenario 1: First request creates the order.
	key := "idempotency-" + uuid.NewString()

	firstStatus, firstBody := performCreateOrderTestRequest(
		handler, customerID, key, body,
	)

	if firstStatus != http.StatusCreated {
		t.Fatalf("first request status = %d, want 201: %s",
			firstStatus, firstBody)
	}

	var firstOrder OrderResponse
	if err := json.Unmarshal(firstBody, &firstOrder); err != nil {
		t.Fatalf("decode first response: %v", err)
	}

	if firstOrder.ID == uuid.Nil {
		t.Fatal("first response contains empty order ID")
	}

	if firstOrder.Total != 500 {
		t.Fatalf("order total = %d, want 500", firstOrder.Total)
	}

	// Scenario 2: Identical retry returns the original response.
	retryStatus, retryBody := performCreateOrderTestRequest(
		handler, customerID, key, body,
	)

	if retryStatus != http.StatusCreated {
		t.Fatalf("retry status = %d, want 201: %s",
			retryStatus, retryBody)
	}

	var retryOrder OrderResponse

	if err := json.Unmarshal(retryBody, &retryOrder); err != nil {
		t.Fatalf("decode retry response: %v", err)
	}

	if retryOrder != firstOrder {
		t.Fatalf(
			"retry response differs from original:\nfirst: %+v\nretry: %+v",
			firstOrder,
			retryOrder,
		)
	}

	// Scenario 3: Same key with a different request returns 409.
	changedRequest := baseRequest
	changedRequest.Items = []OrderItemInput{
		{
			MenuItemID: menuItemID,
			Quantity:   2,
		},
	}

	changedBody, err := json.Marshal(changedRequest)
	if err != nil {
		t.Fatalf("marshal changed request: %v", err)
	}

	conflictStatus, conflictBody := performCreateOrderTestRequest(
		handler, customerID, key, changedBody,
	)

	if conflictStatus != http.StatusConflict {
		t.Fatalf("changed request status = %d, want 409: %s",
			conflictStatus, conflictBody)
	}

	// Scenario 4: Two simultaneous identical requests create one order.
	concurrentKey := "concurrent-" + uuid.NewString()

	type result struct {
		status int
		body   []byte
	}

	results := make(chan result, 2)

	for i := 0; i < 2; i++ {
		go func() {
			status, responseBody := performCreateOrderTestRequest(
				handler, customerID, concurrentKey, body,
			)
			results <- result{status: status, body: responseBody}
		}()
	}

	firstConcurrent := <-results
	secondConcurrent := <-results

	if firstConcurrent.status != http.StatusCreated {
		t.Fatalf("concurrent request 1 status = %d: %s",
			firstConcurrent.status, firstConcurrent.body)
	}

	if secondConcurrent.status != http.StatusCreated {
		t.Fatalf("concurrent request 2 status = %d: %s",
			secondConcurrent.status, secondConcurrent.body)
	}

	var concurrentOrder1, concurrentOrder2 OrderResponse

	if err := json.Unmarshal(firstConcurrent.body, &concurrentOrder1); err != nil {
		t.Fatalf("decode concurrent response 1: %v", err)
	}

	if err := json.Unmarshal(secondConcurrent.body, &concurrentOrder2); err != nil {
		t.Fatalf("decode concurrent response 2: %v", err)
	}

	if concurrentOrder1.ID != concurrentOrder2.ID {
		t.Fatalf("concurrent requests created different orders: %s and %s",
			concurrentOrder1.ID, concurrentOrder2.ID)
	}

	// Confirm that only two orders and two idempotency records exist:
	// one for each distinct key.
	var orderCount int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM orders
		WHERE customer_id = $1
	`, customerID).Scan(&orderCount)
	if err != nil {
		t.Fatalf("count created orders: %v", err)
	}

	if orderCount != 2 {
		t.Fatalf("created orders = %d, want 2", orderCount)
	}

	var keyCount int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM idempotency_keys
		WHERE customer_id = $1
	`, customerID).Scan(&keyCount)
	if err != nil {
		t.Fatalf("count idempotency keys: %v", err)
	}

	if keyCount != 2 {
		t.Fatalf("idempotency records = %d, want 2", keyCount)
	}
}

func performCreateOrderTestRequest(
	handler *Handler,
	customerID uuid.UUID,
	key string,
	body []byte,
) (int, []byte) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/orders",
		bytes.NewReader(body),
	)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)

	req = req.WithContext(auth.WithIdentity(
		req.Context(),
		auth.Identity{
			UserID: customerID,
			Role:   auth.RoleCustomer,
		},
	))

	recorder := httptest.NewRecorder()
	handler.Create(recorder, req)

	return recorder.Code, recorder.Body.Bytes()
}
