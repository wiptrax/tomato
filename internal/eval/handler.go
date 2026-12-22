package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
	"github.com/wiptrax/tomato/internal/response"
)

const riderLocationsKey = "tomato:riders:locations"

type Handler struct {
	db           *pgxpool.Pool
	redis        *redis.Client
	tokens       *auth.TokenManager
	offlineAfter time.Duration
}

func NewHandler(
	db *pgxpool.Pool,
	redisClient *redis.Client,
	tokens *auth.TokenManager,
	offlineAfter time.Duration,
) *Handler {
	if offlineAfter <= 0 {
		offlineAfter = 60 * time.Second
	}

	return &Handler{
		db:           db,
		redis:        redisClient,
		tokens:       tokens,
		offlineAfter: offlineAfter,
	}
}

type Coordinates struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type CreateActorsRequest struct {
	Riders        int          `json:"riders"`
	Restaurants   int          `json:"restaurants"`
	Customers     int          `json:"customers"`
	Near          *Coordinates `json:"near"`
	RiderCapacity int          `json:"rider_capacity"`
}

type Actor struct {
	ID       uuid.UUID `json:"id"`
	Token    string    `json:"token"`
	Capacity int       `json:"capacity,omitempty"`
}

type CreateActorsResponse struct {
	Riders      []Actor `json:"riders"`
	Restaurants []Actor `json:"restaurants"`
	Customers   []Actor `json:"customers"`
}

func (h *Handler) CreateActors(w http.ResponseWriter, r *http.Request) {
	requestID := r.Header.Get("X-Request-ID")

	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	defer r.Body.Close()

	var input CreateActorsRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&input); err != nil {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Invalid evaluator actor request", requestID)
		return
	}

	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Request must contain exactly one JSON object", requestID)
		return
	}

	if input.RiderCapacity < 1 {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Actor counts must be non-negative and within the supported limit", requestID)
		return
	}

	if input.Near == nil ||
		input.Near.Lat < -90 || input.Near.Lat > 90 ||
		input.Near.Lng < -180 || input.Near.Lng > 180 {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"Valid near.lat and near.lng coordinates are required", requestID)
		return
	}

	if input.RiderCapacity == 0 {
		input.RiderCapacity = 1
	}
	if input.RiderCapacity < 1 || input.RiderCapacity > 100 {
		response.Error(w, http.StatusBadRequest, response.ErrValidation,
			"rider_capacity must be between 1 and 100", requestID)
		return
	}

	ctx := r.Context()

	result := CreateActorsResponse{
		Riders:      make([]Actor, 0, input.Riders),
		Restaurants: make([]Actor, 0, input.Restaurants),
		Customers:   make([]Actor, 0, input.Customers),
	}

	tx, err := h.db.Begin(ctx)
	if err != nil {
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not create evaluator actors", requestID)
		return
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	riderIDs := make([]uuid.UUID, 0, input.Riders)

	createActor := func(role auth.Role, name string) (Actor, error) {
		id := uuid.New()
		email := fmt.Sprintf("eval-%s@tomato.invalid", id.String())

		_, err := tx.Exec(ctx, `
			INSERT INTO users (id, role, name, email)
			VALUES ($1, $2, $3, $4)
		`, id, string(role), name, email)
		if err != nil {
			return Actor{}, err
		}

		actor := Actor{ID: id}

		switch role {
		case auth.RoleCustomer:
			_, err = tx.Exec(ctx,
				`INSERT INTO customers (user_id) VALUES ($1)`, id)

		case auth.RoleRestaurant:
			_, err = tx.Exec(ctx, `
				INSERT INTO restaurants (user_id, name, latitude, longitude)
				VALUES ($1, $2, $3, $4)
			`, id, name, input.Near.Lat, input.Near.Lng)

		case auth.RoleRider:
			_, err = tx.Exec(ctx, `
				INSERT INTO riders (
					user_id, capacity, last_latitude, last_longitude, last_location_at
				)
				VALUES ($1, $2, $3, $4, NOW())
			`, id, input.RiderCapacity, input.Near.Lat, input.Near.Lng)
			actor.Capacity = input.RiderCapacity
		}

		if err != nil {
			return Actor{}, err
		}

		token, _, err := h.tokens.Issue(id, role)
		if err != nil {
			return Actor{}, err
		}
		actor.Token = token

		return actor, nil
	}

	for i := 0; i < input.Riders; i++ {
		actor, err := createActor(auth.RoleRider, fmt.Sprintf("Evaluator Rider %d", i+1))
		if err != nil {
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not create evaluator riders", requestID)
			return
		}
		result.Riders = append(result.Riders, actor)
		riderIDs = append(riderIDs, actor.ID)
	}

	for i := 0; i < input.Restaurants; i++ {
		actor, err := createActor(auth.RoleRestaurant, fmt.Sprintf("Evaluator Restaurant %d", i+1))
		if err != nil {
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not create evaluator restaurants", requestID)
			return
		}
		result.Restaurants = append(result.Restaurants, actor)
	}

	for i := 0; i < input.Customers; i++ {
		actor, err := createActor(auth.RoleCustomer, fmt.Sprintf("Evaluator Customer %d", i+1))
		if err != nil {
			response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
				"Could not create evaluator customers", requestID)
			return
		}
		result.Customers = append(result.Customers, actor)
	}

	// Seed rider locations before committing the database transaction.
	// If Redis or the database commit fails, remove the seeded Redis entries.
	if len(riderIDs) > 0 {
		pipe := h.redis.Pipeline()

		for _, id := range riderIDs {
			pipe.GeoAdd(ctx, riderLocationsKey, &redis.GeoLocation{
				Name:      id.String(),
				Longitude: input.Near.Lng,
				Latitude:  input.Near.Lat,
			})
			pipe.Set(ctx, "tomato:rider:online:"+id.String(), "1", h.offlineAfter)
		}

		if _, err := pipe.Exec(ctx); err != nil {
			cleanupRiders(ctx, h.redis, riderIDs)
			response.Error(w, http.StatusServiceUnavailable, response.ErrInternalServer,
				"Could not initialize evaluator rider locations", requestID)
			return
		}
	}

	if err := tx.Commit(ctx); err != nil {
		cleanupRiders(ctx, h.redis, riderIDs)
		response.Error(w, http.StatusInternalServerError, response.ErrInternalServer,
			"Could not save evaluator actors", requestID)
		return
	}

	response.JSON(w, http.StatusCreated, result)
}

func cleanupRiders(ctx context.Context, client *redis.Client, riderIDs []uuid.UUID) {
	if len(riderIDs) == 0 {
		return
	}

	pipe := client.Pipeline()
	members := make([]interface{}, 0, len(riderIDs))

	for _, id := range riderIDs {
		members = append(members, id.String())
		pipe.Del(ctx, "tomato:rider:online:"+id.String())
	}

	pipe.ZRem(ctx, riderLocationsKey, members...)
	_, _ = pipe.Exec(ctx)
}
