package tracking

import (
	"testing"
	"time"
)

func floatPtr(value float64) *float64 {
	return &value
}

func TestCalculateETA(t *testing.T) {
	now := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	recentLocation := now.Add(-20 * time.Second)
	staleLocation := now.Add(-2 * time.Minute)

	tests := []struct {
		name          string
		status        string
		riderLat      *float64
		riderLon      *float64
		deliveryLat   *float64
		deliveryLon   *float64
		locationAt    *time.Time
		wantAvailable bool
		wantReason    string
	}{
		{
			name:          "valid picked up order",
			status:        "PICKED_UP",
			riderLat:      floatPtr(26.1445),
			riderLon:      floatPtr(91.7362),
			deliveryLat:   floatPtr(26.1500),
			deliveryLon:   floatPtr(91.7400),
			locationAt:    &recentLocation,
			wantAvailable: true,
		},
		{
			name:        "order not picked up",
			status:      "READY",
			riderLat:    floatPtr(26.1445),
			riderLon:    floatPtr(91.7362),
			deliveryLat: floatPtr(26.1500),
			deliveryLon: floatPtr(91.7400),
			locationAt:  &recentLocation,
			wantReason:  "delivery_not_picked_up",
		},
		{
			name:        "missing rider location",
			status:      "PICKED_UP",
			deliveryLat: floatPtr(26.1500),
			deliveryLon: floatPtr(91.7400),
			locationAt:  &recentLocation,
			wantReason:  "rider_location_unavailable",
		},
		{
			name:       "missing destination",
			status:     "PICKED_UP",
			riderLat:   floatPtr(26.1445),
			riderLon:   floatPtr(91.7362),
			locationAt: &recentLocation,
			wantReason: "delivery_coordinates_unavailable",
		},
		{
			name:        "stale rider location",
			status:      "PICKED_UP",
			riderLat:    floatPtr(26.1445),
			riderLon:    floatPtr(91.7362),
			deliveryLat: floatPtr(26.1500),
			deliveryLon: floatPtr(91.7400),
			locationAt:  &staleLocation,
			wantReason:  "rider_location_stale",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := CalculateETA(
				test.status,
				test.riderLat,
				test.riderLon,
				test.deliveryLat,
				test.deliveryLon,
				test.locationAt,
				now,
			)

			if result.Available != test.wantAvailable {
				t.Fatalf("Available = %v, want %v",
					result.Available, test.wantAvailable)
			}

			if result.Reason != test.wantReason {
				t.Fatalf("Reason = %q, want %q",
					result.Reason, test.wantReason)
			}

			if test.wantAvailable {
				if result.DistanceKM <= 0 {
					t.Fatalf("expected positive distance, got %f",
						result.DistanceKM)
				}
				if result.MinimumMinutes < 1 {
					t.Fatalf("invalid minimum ETA: %d",
						result.MinimumMinutes)
				}
				if result.MaximumMinutes < result.MinimumMinutes {
					t.Fatalf("maximum ETA is less than minimum ETA")
				}
			}
		})
	}
}

func TestHaversineSamePoint(t *testing.T) {
	distance := haversineKM(26.1445, 91.7362, 26.1445, 91.7362)

	if distance != 0 {
		t.Fatalf("same-point distance = %f, want 0", distance)
	}
}
