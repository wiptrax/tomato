package tracking

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func Channel(orderID uuid.UUID) string {
	return fmt.Sprintf("tomato:order:%s:tracking", orderID)
}

type Message struct {
	Event string `json:"event"`
	Data  any    `json:"data"`
}

// Publish sends a tracking event to subscribers for one order.
func Publish(
	ctx context.Context,
	client *redis.Client,
	orderID uuid.UUID,
	event string,
	data any,
) error {
	payload, err := json.Marshal(Message{
		Event: event,
		Data:  data,
	})
	if err != nil {
		return fmt.Errorf("marshal tracking event: %w", err)
	}

	if err := client.Publish(ctx, Channel(orderID), payload).Err(); err != nil {
		return fmt.Errorf("publish tracking event: %w", err)
	}

	return nil
}
