package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wiptrax/tomato/internal/response"
)

const (
	maxWebhookBody = 1 << 20
	signatureTTL   = 5 * time.Minute
)

var ErrEventConflict = errors.New("payment event ID reused with different data")

type Handler struct {
	db     *pgxpool.Pool
	secret []byte
}

func NewHandler(db *pgxpool.Pool, secret string) *Handler {
	return &Handler{
		db:     db,
		secret: []byte(secret),
	}
}

type webhookRequest struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		OrderID uuid.UUID `json:"order_id"`
		Amount  int64     `json:"amount"`
	} `json:"data"`
}

func (h *Handler) Webhook(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")

	if r.Method != http.MethodPost {
		response.Error(w, http.StatusMethodNotAllowed, response.ErrValidation,
			"Method not allowed", requestID)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid webhook request body", requestID)
		return
	}

	timestamp, signature, err := parseSignature(r.Header.Get("X-Signature"))
	if err != nil || !h.verifySignature(timestamp, signature, body) {
		response.Error(w, http.StatusUnauthorized, response.ErrUnauthorized,
			"Invalid webhook signature", requestID)
		return
	}

	var event webhookRequest
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&event); err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid webhook payload", requestID)
		return
	}

	if event.ID == "" || len(event.ID) > 255 ||
		event.Type != "payment.succeeded" ||
		event.Data.OrderID == uuid.Nil ||
		event.Data.Amount < 0 {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid payment event", requestID)
		return
	}

	if err := h.processSucceeded(r.Context(), event, body); err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			response.Error(w, http.StatusNotFound, response.ErrNotFound,
				"Order not found", requestID)
		case errors.Is(err, ErrAmountMismatch):
			response.Error(w, http.StatusConflict, response.ErrValidation,
				"Payment amount does not match order total", requestID)
		case errors.Is(err, ErrEventConflict):
			response.Error(w, http.StatusConflict, response.ErrValidation,
				"Payment event ID was reused with different data", requestID)
		default:
			log.Printf("payment webhook processing failed: %v", err)
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not process payment event", requestID)
		}
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"received": true,
		"event_id": event.ID,
	})
}

func parseSignature(header string) (int64, string, error) {
	var timestamp int64
	var signature string
	var hasTimestamp, hasSignature bool

	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return 0, "", errors.New("malformed signature")
		}

		switch key {
		case "t":
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, "", err
			}
			timestamp = parsed
			hasTimestamp = true
		case "v1":
			signature = value
			hasSignature = true
		}
	}

	if !hasTimestamp || !hasSignature || signature == "" {
		return 0, "", errors.New("missing signature fields")
	}

	return timestamp, signature, nil
}

func (h *Handler) verifySignature(timestamp int64, signature string, body []byte) bool {
	eventTime := time.Unix(timestamp, 0)
	delta := time.Since(eventTime)
	if delta < -signatureTTL || delta > signatureTTL {
		return false
	}

	provided, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}

	message := strconv.FormatInt(timestamp, 10) + "." + string(body)

	mac := hmac.New(sha256.New, h.secret)
	_, _ = mac.Write([]byte(message))
	expected := mac.Sum(nil)

	return hmac.Equal(provided, expected)
}

var ErrAmountMismatch = errors.New("payment amount mismatch")

func (h *Handler) processSucceeded(
	ctx context.Context,
	event webhookRequest,
	rawBody []byte,
) error {
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.ReadCommitted,
	})
	if err != nil {
		return fmt.Errorf("begin payment transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var (
		totalAmount   int64
		currency      string
		paymentStatus string
	)

	err = tx.QueryRow(ctx, `
		SELECT total_amount, currency, payment_status
		FROM orders
		WHERE id = $1
		FOR UPDATE
	`, event.Data.OrderID).Scan(
		&totalAmount,
		&currency,
		&paymentStatus,
	)
	if err != nil {
		return err
	}

	if event.Data.Amount != totalAmount {
		return ErrAmountMismatch
	}

	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal payment event: %w", err)
	}

	// The provider event ID is unique. A duplicate delivery is harmless.
	tag, err := tx.Exec(ctx, `
		INSERT INTO payment_events (
			provider_event_id, order_id, event_type, payload
		)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (provider_event_id) DO NOTHING
	`, event.ID, event.Data.OrderID, event.Type, payload)
	if err != nil {
		return fmt.Errorf("insert payment event: %w", err)
	}

	if tag.RowsAffected() == 0 {
		var (
			existingOrderID uuid.UUID
			existingType    string
			existingPayload []byte
		)

		err := tx.QueryRow(ctx, `
		SELECT order_id, event_type, payload
		FROM payment_events
		WHERE provider_event_id = $1
	`, event.ID).Scan(
			&existingOrderID,
			&existingType,
			&existingPayload,
		)
		if err != nil {
			return fmt.Errorf("read duplicate payment event: %w", err)
		}

		if existingOrderID != event.Data.OrderID ||
			existingType != event.Type {
			return ErrEventConflict
		}

		var existingEvent webhookRequest
		if err := json.Unmarshal(existingPayload, &existingEvent); err != nil {
			return fmt.Errorf("decode existing payment event: %w", err)
		}

		if existingEvent.Data.Amount != event.Data.Amount {
			return errors.New("payment event ID reused with different amount")
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit duplicate event: %w", err)
		}
		return nil
	}

	var paymentID uuid.UUID

	if paymentStatus == "SUCCEEDED" {
		// A different event may report success for an already-paid order.
		// Link it to the existing successful payment instead of creating
		// another payment record.
		err = tx.QueryRow(ctx, `
			SELECT id
			FROM payments
			WHERE order_id = $1 AND status = 'SUCCEEDED'
			ORDER BY created_at DESC
			LIMIT 1
		`, event.Data.OrderID).Scan(&paymentID)

		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find existing successful payment: %w", err)
		}
	}

	if paymentID == uuid.Nil {
		err = tx.QueryRow(ctx, `
			INSERT INTO payments (
				order_id, amount, currency, status
			)
			VALUES ($1, $2, $3, 'SUCCEEDED')
			RETURNING id
		`, event.Data.OrderID, event.Data.Amount, currency).Scan(&paymentID)
		if err != nil {
			return fmt.Errorf("insert successful payment: %w", err)
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE payment_events
		SET payment_id = $2
		WHERE provider_event_id = $1
	`, event.ID, paymentID)
	if err != nil {
		return fmt.Errorf("link payment event: %w", err)
	}

	if paymentStatus != "SUCCEEDED" {
		_, err = tx.Exec(ctx, `
			UPDATE orders
			SET payment_status = 'SUCCEEDED',
			    updated_at = NOW()
			WHERE id = $1
		`, event.Data.OrderID)
		if err != nil {
			return fmt.Errorf("update order payment status: %w", err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO outbox_events (
				aggregate_type, aggregate_id, event_type, payload
			)
			VALUES (
				'order',
				$1::uuid,
				'payment.succeeded',
				jsonb_build_object(
					'order_id', $1::uuid,
					'payment_id', $2::uuid,
					'amount', $3::bigint,
					'currency', $4::text
				)
			)
		`, event.Data.OrderID, paymentID, event.Data.Amount, currency)
		if err != nil {
			return fmt.Errorf("insert payment outbox event: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit payment transaction: %w", err)
	}

	return nil
}
