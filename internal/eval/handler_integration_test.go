package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wiptrax/tomato/internal/auth"
)

func TestCreateActorsIntegration(t *testing.T) {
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

	redisClientOptions, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse test Redis URL: %v", err)
	}

	redisClient := redis.NewClient(redisClientOptions)
	t.Cleanup(func() {
		_ = redisClient.Close()
	})

	if err := redisClient.Ping(ctx).Err(); err != nil {
		t.Fatalf("ping test Redis: %v", err)
	}

	tokenManager, err := auth.NewTokenManager(
		"test-secret-with-at-least-32-characters",
		15*time.Minute,
	)
	if err != nil {
		t.Fatalf("create token manager: %v", err)
	}

	handler := NewHandler(pool, redisClient, tokenManager, time.Minute)

	body := []byte(`{
		"riders": 2,
		"restaurants": 1,
		"customers": 1,
		"near": {
			"lat": 26.1445,
			"lng": 91.7362
		},
		"rider_capacity": 2
	}`)

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/eval/actors",
		bytes.NewReader(body),
	)
	recorder := httptest.NewRecorder()

	handler.CreateActors(recorder, req)

	if recorder.Code != http.StatusCreated {
		t.Fatalf(
			"expected status %d, got %d: %s",
			http.StatusCreated,
			recorder.Code,
			recorder.Body.String(),
		)
	}

	var result CreateActorsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(result.Riders) != 2 ||
		len(result.Restaurants) != 1 ||
		len(result.Customers) != 1 {
		t.Fatalf("unexpected actor counts: %+v", result)
	}

	allActors := []struct {
		actor Actor
		role  auth.Role
	}{
		{result.Riders[0], auth.RoleRider},
		{result.Riders[1], auth.RoleRider},
		{result.Restaurants[0], auth.RoleRestaurant},
		{result.Customers[0], auth.RoleCustomer},
	}

	userIDs := make([]uuid.UUID, 0, len(allActors))
	riderIDs := make([]uuid.UUID, 0, len(result.Riders))

	for _, item := range allActors {
		userIDs = append(userIDs, item.actor.ID)

		claims, err := tokenManager.Parse(item.actor.Token)
		if err != nil {
			t.Fatalf("parse actor JWT: %v", err)
		}

		if claims.Subject != item.actor.ID.String() {
			t.Errorf("JWT subject does not match actor ID")
		}

		if claims.Role != item.role {
			t.Errorf("expected JWT role %s, got %s", item.role, claims.Role)
		}
	}

	for _, rider := range result.Riders {
		if rider.Capacity != 2 {
			t.Errorf("expected rider capacity 2, got %d", rider.Capacity)
		}
		riderIDs = append(riderIDs, rider.ID)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cleanupCancel()

		members := make([]interface{}, 0, len(riderIDs))
		for _, id := range riderIDs {
			members = append(members, id.String())
			_ = redisClient.Del(
				cleanupCtx,
				"tomato:rider:online:"+id.String(),
			).Err()
		}

		if len(members) > 0 {
			_ = redisClient.ZRem(
				cleanupCtx,
				riderLocationsKey,
				members...,
			).Err()
		}

		_, _ = pool.Exec(
			cleanupCtx,
			`DELETE FROM users WHERE id = ANY($1::uuid[])`,
			userIDs,
		)
	})

	var profileCount int
	err = pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM riders WHERE user_id = ANY($1::uuid[])) +
			(SELECT COUNT(*) FROM restaurants WHERE user_id = ANY($1::uuid[])) +
			(SELECT COUNT(*) FROM customers WHERE user_id = ANY($1::uuid[]))
	`, userIDs).Scan(&profileCount)
	if err != nil {
		t.Fatalf("count actor profiles: %v", err)
	}

	if profileCount != 4 {
		t.Fatalf("expected four actor profiles, got %d", profileCount)
	}

	for _, id := range riderIDs {
		positions, err := redisClient.GeoPos(
			ctx,
			riderLocationsKey,
			id.String(),
		).Result()
		if err != nil {
			t.Fatalf("read rider GEO position: %v", err)
		}

		if len(positions) != 1 || positions[0] == nil {
			t.Fatalf("rider %s has no Redis GEO position", id)
		}

		online, err := redisClient.Get(
			ctx,
			"tomato:rider:online:"+id.String(),
		).Result()
		if err != nil {
			t.Fatalf("read rider online key: %v", err)
		}

		if online != "1" {
			t.Errorf("rider %s has unexpected online value %q", id, online)
		}
	}

	// Ensure response IDs correspond to the persisted database users.
	var persistedCount int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM users WHERE id = ANY($1::uuid[])
	`, userIDs).Scan(&persistedCount)
	if err != nil {
		t.Fatalf("count persisted users: %v", err)
	}

	if persistedCount != 4 {
		t.Fatalf("expected four persisted users, got %d", persistedCount)
	}
}
