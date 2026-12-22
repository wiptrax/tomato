package payments

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestProcessSucceededIntegration(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("ping test database: %v", err)
	}

	suffix := uuid.NewString()
	customerID := uuid.New()
	restaurantID := uuid.New()
	orderID := uuid.New()

	_, err = pool.Exec(ctx, `
			INSERT INTO users (id, role, name, email)
			VALUES
				($1, 'customer', 'Payment Test Customer', $2),
				($3, 'restaurant', 'Payment Test Restaurant', $4)
		`, customerID, "payment-customer-"+suffix+"@tomato.invalid",
		restaurantID, "payment-restaurant-"+suffix+"@tomato.invalid")
	if err != nil {
		t.Fatalf("create test users: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin test fixture transaction: %v", err)
	}

	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	_, err = tx.Exec(ctx, `
		INSERT INTO customers (user_id) VALUES ($1)
	`, customerID)
	if err != nil {
		t.Fatalf("create test customer profile: %v", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO restaurants (user_id, name)
		VALUES ($1, 'Payment Test Restaurant')
	`, restaurantID)
	if err != nil {
		t.Fatalf("create test restaurant profile: %v", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, restaurant_id,
			subtotal_amount, delivery_fee, total_amount
		)
		VALUES ($1, $2, $3, 1000, 500, 1500)
	`, orderID, customerID, restaurantID)
	if err != nil {
		t.Fatalf("create test order: %v", err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit test fixture transaction: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM outbox_events
			WHERE aggregate_id = $1
		`, orderID)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM payment_events WHERE order_id = $1
		`, orderID)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM payments WHERE order_id = $1
		`, orderID)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM orders WHERE id = $1
		`, orderID)

		_, _ = pool.Exec(cleanupCtx, `
			DELETE FROM users WHERE id = ANY($1::uuid[])
		`, []uuid.UUID{customerID, restaurantID})
	})

	handler := NewHandler(pool, "whsec_aiopen_r2_test")

	event := webhookRequest{
		ID:   "evt_" + suffix,
		Type: "payment.succeeded",
	}
	event.Data.OrderID = orderID
	event.Data.Amount = 1500

	rawBody := []byte(fmt.Sprintf(
		`{"id":%q,"type":"payment.succeeded","data":{"order_id":%q,"amount":1500}}`,
		event.ID, orderID.String(),
	))

	// First delivery: payment should succeed.
	if err := handler.processSucceeded(ctx, event, rawBody); err != nil {
		t.Fatalf("process successful payment: %v", err)
	}

	assertPaymentState(t, ctx, pool, orderID, "SUCCEEDED", 1, 1, 1)

	// Identical retry: should be harmless.
	if err := handler.processSucceeded(ctx, event, rawBody); err != nil {
		t.Fatalf("process duplicate payment event: %v", err)
	}

	assertPaymentState(t, ctx, pool, orderID, "SUCCEEDED", 1, 1, 1)

	// Same provider event ID with a different amount must conflict.
	conflictingEvent := event
	conflictingEvent.Data.Amount = 1400

	err = handler.processSucceeded(ctx, conflictingEvent, []byte("different payload"))
	if !errors.Is(err, ErrEventConflict) {
		t.Fatalf("expected ErrEventConflict, got %v", err)
	}

	assertPaymentState(t, ctx, pool, orderID, "SUCCEEDED", 1, 1, 1)

	// A different event ID for an already-paid order should link to
	// the existing successful payment without creating another payment
	// or another payment.succeeded outbox event.
	secondEvent := event
	secondEvent.ID = "evt_second_" + suffix

	if err := handler.processSucceeded(ctx, secondEvent, rawBody); err != nil {
		t.Fatalf("process second success event: %v", err)
	}

	assertPaymentState(t, ctx, pool, orderID, "SUCCEEDED", 1, 2, 1)

	// An incorrect amount for another order must not change payment state.
	otherOrderID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, restaurant_id,
			subtotal_amount, delivery_fee, total_amount
		)
		VALUES ($1, $2, $3, 1000, 500, 1500)
	`, otherOrderID, customerID, restaurantID)
	if err != nil {
		t.Fatalf("create second test order: %v", err)
	}

	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM orders WHERE id = $1`, otherOrderID)
	})

	wrongAmountEvent := webhookRequest{
		ID:   "evt_wrong_amount_" + suffix,
		Type: "payment.succeeded",
	}
	wrongAmountEvent.Data.OrderID = otherOrderID
	wrongAmountEvent.Data.Amount = 1499

	err = handler.processSucceeded(ctx, wrongAmountEvent, []byte("wrong amount"))
	if !errors.Is(err, ErrAmountMismatch) {
		t.Fatalf("expected ErrAmountMismatch, got %v", err)
	}

	var paymentStatus string
	if err := pool.QueryRow(ctx, `
		SELECT payment_status FROM orders WHERE id = $1
	`, otherOrderID).Scan(&paymentStatus); err != nil {
		t.Fatalf("read second order payment status: %v", err)
	}

	if paymentStatus != "PENDING" {
		t.Fatalf("expected second order payment status PENDING, got %s", paymentStatus)
	}
}

func assertPaymentState(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	orderID uuid.UUID,
	wantStatus string,
	wantPayments int,
	wantEvents int,
	wantOutbox int,
) {
	t.Helper()

	var paymentStatus string
	if err := pool.QueryRow(ctx, `
		SELECT payment_status FROM orders WHERE id = $1
	`, orderID).Scan(&paymentStatus); err != nil {
		t.Fatalf("read payment status: %v", err)
	}

	if paymentStatus != wantStatus {
		t.Fatalf("expected payment status %s, got %s", wantStatus, paymentStatus)
	}

	var payments, events, outbox int

	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM payments WHERE order_id = $1
	`, orderID).Scan(&payments); err != nil {
		t.Fatalf("count payments: %v", err)
	}

	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM payment_events WHERE order_id = $1
	`, orderID).Scan(&events); err != nil {
		t.Fatalf("count payment events: %v", err)
	}

	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM outbox_events
		WHERE aggregate_id = $1 AND event_type = 'payment.succeeded'
	`, orderID).Scan(&outbox); err != nil {
		t.Fatalf("count payment outbox events: %v", err)
	}

	if payments != wantPayments || events != wantEvents || outbox != wantOutbox {
		t.Fatalf(
			"unexpected records: payments=%d (want %d), events=%d (want %d), outbox=%d (want %d)",
			payments, wantPayments, events, wantEvents, outbox, wantOutbox,
		)
	}
}
