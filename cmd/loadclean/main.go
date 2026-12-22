package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	platformredis "github.com/wiptrax/tomato/internal/platform/redis"
)

type identity struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type restaurant struct {
	identity
	Name       string  `json:"name"`
	MenuItemID string  `json:"menu_item_id"`
	Latitude   float64 `json:"latitude"`
	Longitude  float64 `json:"longitude"`
}

type rider struct {
	identity
	Zone      int     `json:"zone"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

type manifest struct {
	RunID       string       `json:"run_id"`
	CreatedAt   string       `json:"created_at"`
	Customers   []identity   `json:"customers"`
	Restaurants []restaurant `json:"restaurants"`
	Riders      []rider      `json:"riders"`
}

func main() {
	manifestPath := flag.String("manifest", "tests/load/manifest.json", "load-test manifest")
	runIDFlag := flag.String("run-id", "", "exact run ID to clean up")
	flag.Parse()

	if *runIDFlag == "" {
		fatal(errors.New("explicit -run-id is required"))
	}

	expectedRunID, err := uuid.Parse(*runIDFlag)
	if err != nil {
		fatal(fmt.Errorf("invalid run ID: %w", err))
	}

	_ = godotenv.Load()

	databaseURL := os.Getenv("DATABASE_URL")
	redisURL := os.Getenv("REDIS_URL")
	if databaseURL == "" || redisURL == "" {
		fatal(errors.New("DATABASE_URL and REDIS_URL are required"))
	}

	data, err := os.ReadFile(*manifestPath)
	if err != nil {
		fatal(fmt.Errorf("read manifest: %w", err))
	}

	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		fatal(fmt.Errorf("parse manifest: %w", err))
	}

	manifestRunID, err := uuid.Parse(m.RunID)
	if err != nil || manifestRunID != expectedRunID {
		fatal(errors.New("run ID does not match manifest"))
	}

	if len(m.Customers) != 20 || len(m.Restaurants) != 5 || len(m.Riders) == 0 {
		fatal(errors.New("manifest has unexpected customer, restaurant, or rider counts"))
	}

	customerIDs := make([]uuid.UUID, 0, len(m.Customers))
	restaurantIDs := make([]uuid.UUID, 0, len(m.Restaurants))
	riderIDs := make([]uuid.UUID, 0, len(m.Riders))
	menuItemIDs := make([]uuid.UUID, 0, len(m.Restaurants))

	expected := make(map[uuid.UUID]struct {
		email string
		role  string
	})

	addIdentity := func(idText, email, role string) uuid.UUID {
		id, err := uuid.Parse(idText)
		if err != nil {
			fatal(fmt.Errorf("invalid identity UUID: %w", err))
		}
		if _, exists := expected[id]; exists {
			fatal(fmt.Errorf("duplicate identity ID in manifest: %s", id))
		}
		expected[id] = struct {
			email string
			role  string
		}{email: email, role: role}
		return id
	}

	for i, c := range m.Customers {
		customerIDs = append(customerIDs, addIdentity(
			c.ID,
			fmt.Sprintf("test_customer_%02d@test.invalid", i+1),
			"customer",
		))
	}

	for i, r := range m.Restaurants {
		restaurantIDs = append(restaurantIDs, addIdentity(
			r.ID,
			fmt.Sprintf("test_restaurant_%02d@test.invalid", i+1),
			"restaurant",
		))
		menuItemIDs = append(menuItemIDs, mustUUID(r.MenuItemID))
	}

	for i, r := range m.Riders {
		riderIDs = append(riderIDs, addIdentity(
			r.ID,
			fmt.Sprintf("test_rider_%03d@test.invalid", i+1),
			"rider",
		))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		fatal(err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		fatal(err)
	}

	// Verify every manifest identity against its exact test email and role.
	for id, want := range expected {
		var email, role string
		err := pool.QueryRow(ctx,
			`SELECT email, role FROM users WHERE id = $1`, id,
		).Scan(&email, &role)
		if err != nil {
			fatal(fmt.Errorf("verify test identity %s: %w", id, err))
		}
		if email != want.email || role != want.role {
			fatal(fmt.Errorf("identity verification failed for %s", id))
		}
	}

	// Verify each menu item belongs to its corresponding test restaurant.
	for i, menuID := range menuItemIDs {
		var owner uuid.UUID
		err := pool.QueryRow(ctx,
			`SELECT restaurant_id FROM menu_items WHERE id = $1`, menuID,
		).Scan(&owner)
		if err != nil {
			fatal(fmt.Errorf("verify test menu item: %w", err))
		}
		if owner != restaurantIDs[i] {
			fatal(errors.New("menu item belongs to an unexpected restaurant"))
		}
	}

	marker := "load-run:" + m.RunID

	tx, err := pool.Begin(ctx)
	if err != nil {
		fatal(err)
	}
	defer tx.Rollback(context.Background())

	// Refuse cleanup if the marker appears on orders outside this test dataset.
	var externalOrders int
	err = tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM orders
		WHERE notes = $1
		  AND (
			customer_id <> ALL($2::uuid[])
			OR restaurant_id <> ALL($3::uuid[])
		  )
	`, marker, customerIDs, restaurantIDs).Scan(&externalOrders)
	if err != nil {
		fatal(fmt.Errorf("check run ownership: %w", err))
	}
	if externalOrders != 0 {
		fatal(errors.New("refusing cleanup: run marker exists on orders outside the test identities"))
	}

	var orderCount int
	err = tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM orders
		WHERE notes = $1
		  AND customer_id = ANY($2::uuid[])
		  AND restaurant_id = ANY($3::uuid[])
	`, marker, customerIDs, restaurantIDs).Scan(&orderCount)
	if err != nil {
		fatal(fmt.Errorf("count run orders: %w", err))
	}

	// Refuse cleanup if test riders have assignments or offers outside this run.
	var unsafeAssignments int
	err = tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM orders
		WHERE rider_id = ANY($1::uuid[])
		  AND (
			notes IS DISTINCT FROM $2
			OR NOT (
				customer_id = ANY($3::uuid[])
				AND restaurant_id = ANY($4::uuid[])
			)
		  )
	`, riderIDs, marker, customerIDs, restaurantIDs).Scan(&unsafeAssignments)
	if err != nil {
		fatal(fmt.Errorf("check rider assignments: %w", err))
	}

	var unsafeOffers int
	err = tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM dispatch_offers d
		JOIN orders o ON o.id = d.order_id
		WHERE d.rider_id = ANY($1::uuid[])
		  AND (
			o.notes IS DISTINCT FROM $2
			OR NOT (
				o.customer_id = ANY($3::uuid[])
				AND o.restaurant_id = ANY($4::uuid[])
			)
		  )
	`, riderIDs, marker, customerIDs, restaurantIDs).Scan(&unsafeOffers)
	if err != nil {
		fatal(fmt.Errorf("check rider offers: %w", err))
	}

	if unsafeAssignments != 0 || unsafeOffers != 0 {
		fatal(fmt.Errorf(
			"refusing cleanup: %d external assignments and %d external offers found",
			unsafeAssignments, unsafeOffers,
		))
	}

	// Delete run-specific records only. Permanent identities and menu items remain.
	statements := []struct {
		name string
		sql  string
		args []any
	}{
		{
			"payment events",
			`DELETE FROM payment_events
			 WHERE order_id IN (
				SELECT id FROM orders WHERE notes = $1
			 )`,
			[]any{marker},
		},
		{
			"payments",
			`DELETE FROM payments
			 WHERE order_id IN (
				SELECT id FROM orders WHERE notes = $1
			 )`,
			[]any{marker},
		},
		{
			"dispatch offers",
			`DELETE FROM dispatch_offers
			 WHERE order_id IN (
				SELECT id FROM orders WHERE notes = $1
			 )`,
			[]any{marker},
		},
		{
			"outbox events",
			`DELETE FROM outbox_events
			 WHERE aggregate_type = 'order'
			   AND aggregate_id IN (
				SELECT id FROM orders WHERE notes = $1
			   )`,
			[]any{marker},
		},
		{
			"idempotency keys",
			`DELETE FROM idempotency_keys
			 WHERE idempotency_key LIKE $1`,
			[]any{"load:" + m.RunID + ":%"},
		},
		{
			"orders",
			`DELETE FROM orders WHERE notes = $1`,
			[]any{marker},
		},
	}

	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			fatal(fmt.Errorf("delete %s: %w", statement.name, err))
		}
	}

	if err := tx.Commit(ctx); err != nil {
		fatal(fmt.Errorf("commit database cleanup: %w", err))
	}

	// Remove only the test riders' Redis location and online keys.
	rdb, err := platformredis.NewRedis(ctx, redisURL)
	if err != nil {
		fatal(fmt.Errorf("database cleaned, but Redis connection failed: %w", err))
	}
	defer rdb.Close()

	for _, id := range riderIDs {
		if err := rdb.ZRem(ctx, "tomato:riders:locations", id.String()).Err(); err != nil {
			fatal(fmt.Errorf("Redis GEO cleanup failed for %s: %w", id, err))
		}
		if err := rdb.Del(ctx, "tomato:rider:online:"+id.String()).Err(); err != nil {
			fatal(fmt.Errorf("Redis online-key cleanup failed for %s: %w", id, err))
		}
	}

	fmt.Println("Load-test run cleanup completed.")
	fmt.Printf("Run ID: %s\n", m.RunID)
	fmt.Printf("Orders removed: %d\n", orderCount)
	fmt.Printf("Permanent customers preserved: %d\n", len(customerIDs))
	fmt.Printf("Permanent restaurants preserved: %d\n", len(restaurantIDs))
	fmt.Printf("Permanent riders preserved: %d\n", len(riderIDs))
	fmt.Println("Permanent menu items preserved.")
}

func mustUUID(value string) uuid.UUID {
	id, err := uuid.Parse(value)
	if err != nil {
		fatal(fmt.Errorf("invalid UUID in manifest: %w", err))
	}
	return id
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "loadclean:", err)
	os.Exit(1)
}
