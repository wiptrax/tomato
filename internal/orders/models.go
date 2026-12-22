package orders

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type CreateOrderRequest struct {
	RestaurantID      uuid.UUID        `json:"restaurant_id"`
	Items             []OrderItemInput `json:"items"`
	DeliveryAddress   json.RawMessage  `json:"delivery_address"`
	DeliveryLatitude  *float64         `json:"delivery_latitude"`
	DeliveryLongitude *float64         `json:"delivery_longitude"`
	Notes             string           `json:"notes"`
}

type OrderItemInput struct {
	MenuItemID uuid.UUID `json:"menu_item_id"`
	Quantity   int32     `json:"quantity"`
}

type OrderResponse struct {
	ID            uuid.UUID `json:"id"`
	Status        string    `json:"status"`
	PaymentStatus string    `json:"payment_status"`
	Total         int64     `json:"total"`
	Currency      string    `json:"currency"`
}

type OrderItemResponse struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Quantity  int32     `json:"quantity"`
	UnitPrice int64     `json:"unit_price"`
	LineTotal int64     `json:"line_total"`
}

type OrderDetailResponse struct {
	ID              uuid.UUID           `json:"id"`
	CustomerID      uuid.UUID           `json:"customer_id"`
	RestaurantID    uuid.UUID           `json:"restaurant_id"`
	RiderID         *uuid.UUID          `json:"rider_id,omitempty"`
	Status          string              `json:"status"`
	PaymentStatus   string              `json:"payment_status"`
	Subtotal        int64               `json:"subtotal"`
	DeliveryFee     int64               `json:"delivery_fee"`
	Total           int64               `json:"total"`
	Currency        string              `json:"currency"`
	DeliveryAddress json.RawMessage     `json:"delivery_address"`
	Notes           *string             `json:"notes,omitempty"`
	Items           []OrderItemResponse `json:"items"`
	CreatedAt       time.Time           `json:"created_at"`
	UpdatedAt       time.Time           `json:"updated_at"`
}

type UpdateOrderStatusRequest struct {
	Status string `json:"status"`
}
