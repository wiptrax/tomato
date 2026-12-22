package tracking

import (
	"math"
	"time"
)

const (
	maxLocationAge     = 60 * time.Second
	roadDistanceFactor = 1.3
	minRiderSpeedKMPH  = 15.0
	maxRiderSpeedKMPH  = 25.0
	earthRadiusKM      = 6371.0
)

type ETA struct {
	Available       bool      `json:"available"`
	Reason          string    `json:"reason,omitempty"`
	DistanceKM      float64   `json:"distance_km,omitempty"`
	MinimumMinutes  int       `json:"minimum_minutes,omitempty"`
	MaximumMinutes  int       `json:"maximum_minutes,omitempty"`
	LocationAgeSecs int64     `json:"location_age_seconds,omitempty"`
	GeneratedAt     time.Time `json:"generated_at,omitempty"`
}

// CalculateETA estimates remaining delivery time using the rider's latest
// location and the order's destination coordinates.
// It is a demo estimate, not a guaranteed arrival time.
func CalculateETA(
	status string,
	riderLatitude, riderLongitude *float64,
	deliveryLatitude, deliveryLongitude *float64,
	locationAt *time.Time,
	now time.Time,
) ETA {
	unavailable := func(reason string) ETA {
		return ETA{
			Available: false,
			Reason:    reason,
		}
	}

	if status != "PICKED_UP" {
		return unavailable("delivery_not_picked_up")
	}

	if riderLatitude == nil || riderLongitude == nil {
		return unavailable("rider_location_unavailable")
	}

	if deliveryLatitude == nil || deliveryLongitude == nil {
		return unavailable("delivery_coordinates_unavailable")
	}

	if locationAt == nil {
		return unavailable("rider_location_timestamp_unavailable")
	}

	age := now.Sub(*locationAt)
	if age < 0 {
		age = 0
	}
	if age > maxLocationAge {
		return unavailable("rider_location_stale")
	}

	distance := haversineKM(
		*riderLatitude,
		*riderLongitude,
		*deliveryLatitude,
		*deliveryLongitude,
	)

	roadDistance := distance * roadDistanceFactor

	minutesAtMaxSpeed := roadDistance / maxRiderSpeedKMPH * 60
	minutesAtMinSpeed := roadDistance / minRiderSpeedKMPH * 60

	minimum := int(math.Ceil(minutesAtMaxSpeed))
	maximum := int(math.Ceil(minutesAtMinSpeed))

	// Avoid showing a zero-minute ETA for a non-zero distance.
	if distance > 0 && minimum < 1 {
		minimum = 1
	}
	if maximum < minimum {
		maximum = minimum
	}

	return ETA{
		Available:       true,
		DistanceKM:      math.Round(roadDistance*100) / 100,
		MinimumMinutes:  minimum,
		MaximumMinutes:  maximum,
		LocationAgeSecs: int64(age.Seconds()),
		GeneratedAt:     now.UTC(),
	}
}

func haversineKM(lat1, lon1, lat2, lon2 float64) float64 {
	toRadians := func(degrees float64) float64 {
		return degrees * math.Pi / 180
	}

	latitudeDifference := toRadians(lat2 - lat1)
	longitudeDifference := toRadians(lon2 - lon1)

	a := math.Sin(latitudeDifference/2)*math.Sin(latitudeDifference/2) +
		math.Cos(toRadians(lat1))*math.Cos(toRadians(lat2))*
			math.Sin(longitudeDifference/2)*math.Sin(longitudeDifference/2)

	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))

	return earthRadiusKM * c
}
