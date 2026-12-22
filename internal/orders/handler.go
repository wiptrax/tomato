package orders

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/http/middleware"
	"github.com/wiptrax/tomato/internal/response"
	"github.com/wiptrax/tomato/internal/tracking"
)

type Handler struct {
	db    *pgxpool.Pool
	redis *redis.Client
}

func NewHandler(db *pgxpool.Pool, rdb *redis.Client) *Handler {
	return &Handler{
		db:    db,
		redis: rdb,
	}
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	requestID := middleware.GetRequestID(r.Context())

	identity, ok := auth.IdentityFromContext(r.Context())
	if !ok || identity.Role != auth.RoleCustomer {
		response.Error(w, http.StatusForbidden, response.ErrForbidden,
			"Only customers can create orders", requestID)
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"A valid Idempotency-Key header is required (maximum 128 characters)", requestID)
		return
	}

	var req CreateOrderRequest
	if err := decodeRequest(w, r, &req); err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid JSON request body", requestID)
		return
	}

	if err := validateRequest(&req); err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			err.Error(), requestID)
		return
	}

	requestBytes, err := json.Marshal(req)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not process order request", requestID)
		return
	}

	hash := sha256.Sum256(requestBytes)
	requestHash := hex.EncodeToString(hash[:])

	result, status, err := h.createOrder(
		r.Context(),
		identity.UserID,
		idempotencyKey,
		requestHash,
		req,
	)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdempotencyConflict):
			response.Error(w, http.StatusConflict, response.ErrValidation,
				"Idempotency-Key was already used with a different request", requestID)
		case errors.Is(err, ErrMenuItemUnavailable):
			response.Error(w, http.StatusConflict, response.ErrValidation,
				"One or more menu items are unavailable", requestID)
		case errors.Is(err, ErrRestaurantUnavailable):
			response.Error(w, http.StatusConflict, response.ErrValidation,
				"Restaurant is unavailable", requestID)
		default:
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not create order", requestID)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(result)
}

func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(dst); err != nil {
		return err
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("request must contain exactly one JSON object")
	}

	return nil
}

func validateRequest(req *CreateOrderRequest) error {
	if req.RestaurantID == uuid.Nil {
		return errors.New("restaurant_id is required")
	}
	if len(req.Items) == 0 || len(req.Items) > 50 {
		return errors.New("items must contain between 1 and 50 entries")
	}
	if len(req.DeliveryAddress) == 0 || !json.Valid(req.DeliveryAddress) {
		return errors.New("delivery_address is required and must be valid JSON")
	}

	var address map[string]any
	if err := json.Unmarshal(req.DeliveryAddress, &address); err != nil || address == nil {
		return errors.New("delivery_address must be a JSON object")
	}

	for _, item := range req.Items {
		if item.MenuItemID == uuid.Nil {
			return errors.New("each item requires a valid menu_item_id")
		}
		if item.Quantity < 1 || item.Quantity > 99 {
			return errors.New("item quantity must be between 1 and 99")
		}
	}

	if len(req.Notes) > 1000 {
		return errors.New("notes cannot exceed 1000 characters")
	}

	if (req.DeliveryLatitude == nil) != (req.DeliveryLongitude == nil) {
		return errors.New("delivery_latitude and delivery_longitude must be provided together")
	}

	if req.DeliveryLatitude != nil {
		if math.IsNaN(*req.DeliveryLatitude) ||
			math.IsInf(*req.DeliveryLatitude, 0) ||
			*req.DeliveryLatitude < -90 ||
			*req.DeliveryLatitude > 90 {
			return errors.New("delivery_latitude must be between -90 and 90")
		}

		if math.IsNaN(*req.DeliveryLongitude) ||
			math.IsInf(*req.DeliveryLongitude, 0) ||
			*req.DeliveryLongitude < -180 ||
			*req.DeliveryLongitude > 180 {
			return errors.New("delivery_longitude must be between -180 and 180")
		}
	}

	return nil
}

func (h *Handler) createOrder(
	ctx context.Context,
	customerID uuid.UUID,
	idempotencyKey string,
	requestHash string,
	req CreateOrderRequest,
) ([]byte, int, error) {
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.ReadCommitted,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("begin order transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	// Claim the idempotency key. A concurrent insert with the same key
	// waits for the first transaction to commit or roll back.
	tag, err := tx.Exec(ctx, `
		INSERT INTO idempotency_keys (
			customer_id, idempotency_key, request_hash, expires_at
		)
		VALUES ($1, $2, $3, NOW() + INTERVAL '24 hours')
		ON CONFLICT (customer_id, idempotency_key) DO NOTHING
	`, customerID, idempotencyKey, requestHash)
	if err != nil {
		return nil, 0, fmt.Errorf("claim idempotency key: %w", err)
	}

	if tag.RowsAffected() == 0 {
		var (
			existingHash string
			orderID      *uuid.UUID
			status       *int
			body         []byte
			expiresAt    time.Time
		)

		err := tx.QueryRow(ctx, `
			SELECT request_hash, order_id, response_status,
			       response_body, expires_at
			FROM idempotency_keys
			WHERE customer_id = $1 AND idempotency_key = $2
			FOR UPDATE
		`, customerID, idempotencyKey).Scan(
			&existingHash, &orderID, &status, &body, &expiresAt,
		)
		if err != nil {
			return nil, 0, fmt.Errorf("read idempotency record: %w", err)
		}

		if expiresAt.After(time.Now()) {
			if existingHash != requestHash {
				return nil, 0, ErrIdempotencyConflict
			}
			if status == nil || len(body) == 0 {
				return nil, 0, errors.New("idempotency record has no stored response")
			}

			return body, *status, nil
		}

		// An expired key can be reused.
		_, err = tx.Exec(ctx, `
			UPDATE idempotency_keys
			SET request_hash = $3,
			    order_id = NULL,
			    response_status = NULL,
			    response_body = NULL,
			    created_at = NOW(),
			    expires_at = NOW() + INTERVAL '24 hours'
			WHERE customer_id = $1 AND idempotency_key = $2
		`, customerID, idempotencyKey, requestHash)
		if err != nil {
			return nil, 0, fmt.Errorf("renew idempotency record: %w", err)
		}
	}

	// Verify restaurant availability.
	var restaurantActive bool
	err = tx.QueryRow(ctx, `
		SELECT is_active
		FROM restaurants
		WHERE user_id = $1
		FOR SHARE
	`, req.RestaurantID).Scan(&restaurantActive)

	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !restaurantActive) {
		return nil, 0, ErrRestaurantUnavailable
	}
	if err != nil {
		return nil, 0, fmt.Errorf("check restaurant: %w", err)
	}

	var subtotal int64

	// Lock menu rows while reading prices so concurrent price changes
	// cannot produce inconsistent order-item snapshots.
	for _, item := range req.Items {
		var (
			itemName string
			price    int64
		)

		err := tx.QueryRow(ctx, `
			SELECT name, price
			FROM menu_items
			WHERE id = $1
			  AND restaurant_id = $2
			  AND is_available = TRUE
			FOR SHARE
		`, item.MenuItemID, req.RestaurantID).Scan(&itemName, &price)

		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, ErrMenuItemUnavailable
		}
		if err != nil {
			return nil, 0, fmt.Errorf("read menu item: %w", err)
		}

		quantity := int64(item.Quantity)
		if price > math.MaxInt64/quantity {
			return nil, 0, errors.New("order item total overflow")
		}
		lineTotal := price * quantity

		if subtotal > math.MaxInt64-lineTotal {
			return nil, 0, errors.New("order subtotal overflow")
		}
		subtotal += lineTotal

		// Temporarily retain item snapshots in PostgreSQL after the order
		// is created below. We insert the order items in a second pass.
		_ = itemName
	}

	const deliveryFee int64 = 0
	total := subtotal + deliveryFee
	if total < subtotal {
		return nil, 0, errors.New("order total overflow")
	}

	var orderID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO orders (
			customer_id,
			restaurant_id,
			status,
			payment_status,
			currency,
			subtotal_amount,
			delivery_fee,
			total_amount,
			delivery_address,
			notes,
			delivery_latitude,
			delivery_longitude
		)
		VALUES ($1, $2, 'PLACED', 'PENDING', 'INR', $3, $4, $5, $6, $7, $8, $9)
		RETURNING id
	`,
		customerID,
		req.RestaurantID,
		subtotal,
		deliveryFee,
		total,
		req.DeliveryAddress,
		nullableNotes(req.Notes),
		req.DeliveryLatitude,
		req.DeliveryLongitude,
	).Scan(&orderID)
	if err != nil {
		return nil, 0, fmt.Errorf("insert order: %w", err)
	}

	for _, item := range req.Items {
		var itemName string
		var price int64

		err := tx.QueryRow(ctx, `
			SELECT name, price
			FROM menu_items
			WHERE id = $1
			  AND restaurant_id = $2
			  AND is_available = TRUE
		`, item.MenuItemID, req.RestaurantID).Scan(&itemName, &price)
		if err != nil {
			return nil, 0, fmt.Errorf("read item snapshot: %w", err)
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO order_items (
				order_id, item_name, quantity, unit_price, line_total
			)
			VALUES ($1, $2, $3, $4, $5)
		`, orderID, itemName, item.Quantity, price, price*int64(item.Quantity))
		if err != nil {
			return nil, 0, fmt.Errorf("insert order item: %w", err)
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO order_status_history (
			order_id, previous_status, new_status, changed_by
		)
		VALUES ($1, NULL, 'PLACED', $2)
	`, orderID, customerID)
	if err != nil {
		return nil, 0, fmt.Errorf("insert order history: %w", err)
	}

	result, err := json.Marshal(OrderResponse{
		ID:            orderID,
		Status:        "PLACED",
		PaymentStatus: "PENDING",
		Total:         total,
		Currency:      "INR",
	})
	if err != nil {
		return nil, 0, fmt.Errorf("encode order response: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE idempotency_keys
		SET order_id = $3,
		    response_status = 201,
		    response_body = $4
		WHERE customer_id = $1 AND idempotency_key = $2
	`, customerID, idempotencyKey, orderID, result)
	if err != nil {
		return nil, 0, fmt.Errorf("save idempotency response: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit order: %w", err)
	}

	return result, http.StatusCreated, nil
}

func nullableNotes(notes string) *string {
	if strings.TrimSpace(notes) == "" {
		return nil
	}
	return &notes
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	requestID := middleware.GetRequestID(r.Context())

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

	var order OrderDetailResponse

	err = h.db.QueryRow(r.Context(), `
		SELECT id, customer_id, restaurant_id, rider_id,
		       status, payment_status, subtotal_amount,
		       delivery_fee, total_amount, currency,
		       delivery_address, notes, created_at, updated_at
		FROM orders
		WHERE id = $1
		  AND (
		      customer_id = $2
		      OR restaurant_id = $2
		      OR rider_id = $2
		      OR $3 = 'admin'
		  )
	`, orderID, identity.UserID, string(identity.Role)).Scan(
		&order.ID,
		&order.CustomerID,
		&order.RestaurantID,
		&order.RiderID,
		&order.Status,
		&order.PaymentStatus,
		&order.Subtotal,
		&order.DeliveryFee,
		&order.Total,
		&order.Currency,
		&order.DeliveryAddress,
		&order.Notes,
		&order.CreatedAt,
		&order.UpdatedAt,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		response.Error(w, http.StatusNotFound, response.ErrNotFound,
			"Order not found", requestID)
		return
	}
	if err != nil {
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not retrieve order", requestID)
		return
	}

	rows, err := h.db.Query(r.Context(), `
		SELECT id, item_name, quantity, unit_price, line_total
		FROM order_items
		WHERE order_id = $1
		ORDER BY created_at, id
	`, orderID)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not retrieve order items", requestID)
		return
	}
	defer rows.Close()

	order.Items = make([]OrderItemResponse, 0)

	for rows.Next() {
		var item OrderItemResponse

		if err := rows.Scan(
			&item.ID,
			&item.Name,
			&item.Quantity,
			&item.UnitPrice,
			&item.LineTotal,
		); err != nil {
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not read order items", requestID)
			return
		}

		order.Items = append(order.Items, item)
	}

	if err := rows.Err(); err != nil {
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not read order items", requestID)
		return
	}

	response.JSON(w, http.StatusOK, order)
}

func (h *Handler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	requestID := middleware.GetRequestID(r.Context())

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

	var req UpdateOrderStatusRequest
	if err := decodeRequest(w, r, &req); err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid JSON request body", requestID)
		return
	}

	req.Status = strings.ToUpper(strings.TrimSpace(req.Status))

	if req.Status != "ACCEPTED" &&
		req.Status != "READY" &&
		req.Status != "PICKED_UP" &&
		req.Status != "DELIVERED" {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Unsupported order status", requestID)
		return
	}

	err = h.updateOrderStatus(r.Context(), orderID, identity.UserID,
		string(identity.Role), req.Status)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
		response.Error(w, http.StatusNotFound, response.ErrNotFound,
			"Order not found", requestID)
		return
	case errors.Is(err, ErrOrderForbidden):
		response.Error(w, http.StatusForbidden, response.ErrForbidden,
			"You are not allowed to update this order", requestID)
		return
	case errors.Is(err, ErrInvalidOrderTransition):
		response.Error(w, http.StatusConflict, response.ErrValidation,
			"Invalid order status transition", requestID)
		return
	case errors.Is(err, ErrPaymentRequired):
		response.Error(w, http.StatusConflict, response.ErrValidation,
			"Payment must succeed before the restaurant can accept this order", requestID)
		return
	case err != nil:
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not update order status", requestID)
		return
	}

	response.JSON(w, http.StatusOK, map[string]any{
		"order_id": orderID,
		"status":   req.Status,
	})
}

func (h *Handler) updateOrderStatus(
	ctx context.Context,
	orderID uuid.UUID,
	userID uuid.UUID,
	role string,
	nextStatus string,
) error {
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.ReadCommitted,
	})
	if err != nil {
		return fmt.Errorf("begin status transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	var (
		customerID   uuid.UUID
		restaurantID uuid.UUID
		riderID      *uuid.UUID
		current      string
		payment      string
	)

	err = tx.QueryRow(ctx, `
		SELECT customer_id, restaurant_id, rider_id,
		       status, payment_status
		FROM orders
		WHERE id = $1
		FOR UPDATE
	`, orderID).Scan(
		&customerID,
		&restaurantID,
		&riderID,
		&current,
		&payment,
	)
	if err != nil {
		return err
	}

	allowed := false

	switch {
	case current == "PLACED" && nextStatus == "ACCEPTED":
		allowed = role == string(auth.RoleRestaurant) &&
			userID == restaurantID

		if allowed && payment != "SUCCEEDED" {
			return ErrPaymentRequired
		}

	case current == "ACCEPTED" && nextStatus == "READY":
		allowed = role == string(auth.RoleRestaurant) &&
			userID == restaurantID

	case current == "READY" && nextStatus == "PICKED_UP":
		allowed = role == string(auth.RoleRider) &&
			riderID != nil && userID == *riderID

	case current == "PICKED_UP" && nextStatus == "DELIVERED":
		allowed = role == string(auth.RoleRider) &&
			riderID != nil && userID == *riderID
	}

	if !allowed {
		if (current == "PLACED" && nextStatus == "ACCEPTED") ||
			(current == "ACCEPTED" && nextStatus == "READY") ||
			(current == "READY" && nextStatus == "PICKED_UP") ||
			(current == "PICKED_UP" && nextStatus == "DELIVERED") {
			return ErrOrderForbidden
		}

		return ErrInvalidOrderTransition
	}

	_, err = tx.Exec(ctx, `
		UPDATE orders
		SET status = $2,
		    accepted_at = CASE WHEN $2 = 'ACCEPTED' THEN NOW() ELSE accepted_at END,
		    ready_at = CASE WHEN $2 = 'READY' THEN NOW() ELSE ready_at END,
		    picked_up_at = CASE WHEN $2 = 'PICKED_UP' THEN NOW() ELSE picked_up_at END,
		    delivered_at = CASE WHEN $2 = 'DELIVERED' THEN NOW() ELSE delivered_at END,
		    updated_at = NOW()
		WHERE id = $1
	`, orderID, nextStatus)
	if err != nil {
		return fmt.Errorf("update order: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO order_status_history (
			order_id, previous_status, new_status, changed_by
		)
		VALUES ($1, $2, $3, $4)
	`, orderID, current, nextStatus, userID)
	if err != nil {
		return fmt.Errorf("insert order status history: %w", err)
	}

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
				'previous_status', $2::text,
				'status', $3::text
			)
		)
	`, orderID, current, nextStatus)

	if err != nil {
		return fmt.Errorf("insert order outbox event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit status transaction: %w", err)
	}

	_ = tracking.Publish(ctx, h.redis, orderID, "order.status", map[string]any{
		"order_id":        orderID,
		"previous_status": current,
		"status":          nextStatus,
	})

	return nil
}

var (
	ErrIdempotencyConflict    = errors.New("idempotency key conflict")
	ErrMenuItemUnavailable    = errors.New("menu item unavailable")
	ErrRestaurantUnavailable  = errors.New("restaurant unavailable")
	ErrOrderForbidden         = errors.New("order update forbidden")
	ErrInvalidOrderTransition = errors.New("invalid order transition")
	ErrPaymentRequired        = errors.New("payment required")
)
