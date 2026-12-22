package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/wiptrax/tomato/internal/auth"
)

const (
	customerCount     = 20
	restaurantCount   = 5
	defaultRiders     = 100
	testPasswordBytes = 32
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

type location struct {
	name string
	lat  float64
	lon  float64
}

var restaurantLocations = []location{
	{"Chandigarh Sector 8", 30.7415, 76.7970},
	{"Chandigarh Sector 17", 30.7410, 76.7820},
	{"Chandigarh Sector 22", 30.7280, 76.7720},
	{"Chandigarh Sector 26", 30.7250, 76.8010},
	{"Chandigarh Sector 35", 30.7160, 76.7640},
}

func main() {
	riderCount := flag.Int("riders", defaultRiders, "number of test riders")
	output := flag.String("out", "tests/load/manifest.json", "manifest output path")
	flag.Parse()

	if *riderCount < 1 || *riderCount > 500 {
		fatal(errors.New("rider count must be between 1 and 500"))
	}

	_ = godotenv.Load()

	databaseURL := os.Getenv("DATABASE_URL")
	jwtSecret := os.Getenv("JWT_SECRET")

	if databaseURL == "" || len(jwtSecret) < 32 {
		fatal(errors.New("DATABASE_URL and a JWT_SECRET of at least 32 characters are required"))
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

	// Generate one random password for all dedicated test identities.
	passwordBytes := make([]byte, testPasswordBytes)
	if _, err := rand.Read(passwordBytes); err != nil {
		fatal(err)
	}
	passwordHash, err := auth.HashPassword(hex.EncodeToString(passwordBytes))
	if err != nil {
		fatal(err)
	}

	tokens, err := auth.NewTokenManager(jwtSecret, 24*time.Hour)
	if err != nil {
		fatal(err)
	}

	runID := uuid.New().String()

	tx, err := pool.Begin(ctx)
	if err != nil {
		fatal(err)
	}
	defer tx.Rollback(context.Background())

	result := manifest{
		RunID:       runID,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Customers:   make([]identity, 0, customerCount),
		Restaurants: make([]restaurant, 0, restaurantCount),
		Riders:      make([]rider, 0, *riderCount),
	}

	// Create or reuse 20 permanent customer accounts.
	for i := 1; i <= customerCount; i++ {
		email := fmt.Sprintf("test_customer_%02d@test.invalid", i)
		name := fmt.Sprintf("Load Test Customer %02d", i)

		userID := ensureUser(ctx, tx, email, name, "customer", passwordHash)
		_, err := tx.Exec(ctx,
			`INSERT INTO customers (user_id) VALUES ($1) ON CONFLICT (user_id) DO NOTHING`,
			userID,
		)
		if err != nil {
			fatal(fmt.Errorf("ensure customer profile %d: %w", i, err))
		}

		token, _, err := tokens.Issue(userID, auth.RoleCustomer)
		if err != nil {
			fatal(err)
		}

		result.Customers = append(result.Customers, identity{
			ID: userID.String(), Token: token,
		})
	}

	// Create or reuse five permanent restaurants and their menu items.
	for i, loc := range restaurantLocations {
		number := i + 1
		email := fmt.Sprintf("test_restaurant_%02d@test.invalid", number)
		name := fmt.Sprintf("Tomato Test Restaurant %02d", number)

		userID := ensureUser(ctx, tx, email, name, "restaurant", passwordHash)

		_, err := tx.Exec(ctx, `
			INSERT INTO restaurants (
				user_id, name, address, latitude, longitude, is_active
			)
			VALUES (
				$1, $2,
				'{"city":"Chandigarh","state":"Chandigarh","country":"India"}',
				$3, $4, TRUE
			)
			ON CONFLICT (user_id) DO UPDATE SET
				name = EXCLUDED.name,
				latitude = EXCLUDED.latitude,
				longitude = EXCLUDED.longitude,
				is_active = TRUE
		`, userID, name, loc.lat, loc.lon)
		if err != nil {
			fatal(fmt.Errorf("ensure restaurant %d: %w", number, err))
		}

		menuItemID := ensureMenuItem(ctx, tx, userID, number)

		token, _, err := tokens.Issue(userID, auth.RoleRestaurant)
		if err != nil {
			fatal(err)
		}

		result.Restaurants = append(result.Restaurants, restaurant{
			identity:   identity{ID: userID.String(), Token: token},
			Name:       name,
			MenuItemID: menuItemID.String(),
			Latitude:   loc.lat,
			Longitude:  loc.lon,
		})
	}

	// Create or reuse riders. Each rider is assigned a restaurant zone.
	for i := 1; i <= *riderCount; i++ {
		email := fmt.Sprintf("test_rider_%03d@test.invalid", i)
		name := fmt.Sprintf("Load Test Rider %03d", i)

		userID := ensureUser(ctx, tx, email, name, "rider", passwordHash)

		_, err := tx.Exec(ctx, `
			INSERT INTO riders (user_id, capacity, is_active)
			VALUES ($1, 1, TRUE)
			ON CONFLICT (user_id) DO UPDATE SET
				capacity = 1,
				is_active = TRUE
		`, userID)
		if err != nil {
			fatal(fmt.Errorf("ensure rider profile %d: %w", i, err))
		}

		zone := (i - 1) % restaurantCount
		loc := restaurantLocations[zone]

		// Small deterministic offsets distribute riders around their zone.
		offset := float64((i-1)/restaurantCount%9) * 0.001
		lat := loc.lat + offset
		lon := loc.lon - offset

		token, _, err := tokens.Issue(userID, auth.RoleRider)
		if err != nil {
			fatal(err)
		}

		result.Riders = append(result.Riders, rider{
			identity:  identity{ID: userID.String(), Token: token},
			Zone:      zone + 1,
			Latitude:  lat,
			Longitude: lon,
		})
	}

	// Refuse to overwrite existing manifests or temporary files.
	tempPath := *output + ".tmp"
	for _, path := range []string{*output, tempPath} {
		if _, err := os.Stat(path); err == nil {
			fatal(fmt.Errorf("refusing to overwrite existing file %s", path))
		} else if !os.IsNotExist(err) {
			fatal(fmt.Errorf("check output path %s: %w", path, err))
		}
	}

	if err := os.MkdirAll(filepath.Dir(*output), 0700); err != nil {
		fatal(fmt.Errorf("create manifest directory: %w", err))
	}

	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fatal(fmt.Errorf("serialize manifest: %w", err))
	}

	tempFile, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		fatal(fmt.Errorf("create temporary manifest: %w", err))
	}

	if _, err := tempFile.Write(data); err != nil {
		_ = tempFile.Close()
		_ = os.Remove(tempPath)
		fatal(fmt.Errorf("write manifest: %w", err))
	}
	if err := tempFile.Sync(); err != nil {
		_ = tempFile.Close()
		_ = os.Remove(tempPath)
		fatal(fmt.Errorf("sync manifest: %w", err))
	}
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempPath)
		fatal(err)
	}

	// Commit the reusable identities and publish the manifest.
	if err := tx.Commit(ctx); err != nil {
		_ = os.Remove(tempPath)
		fatal(fmt.Errorf("commit test identities: %w", err))
	}

	if err := os.Rename(tempPath, *output); err != nil {
		fatal(fmt.Errorf(
			"database committed, but manifest publication failed; recover from %s: %w",
			tempPath, err,
		))
	}

	fmt.Println("Reusable load-test identities provisioned.")
	fmt.Printf("Customers: %d\n", len(result.Customers))
	fmt.Printf("Restaurants: %d\n", len(result.Restaurants))
	fmt.Printf("Riders: %d\n", len(result.Riders))
	fmt.Printf("Run ID: %s\n", result.RunID)
	fmt.Printf("Manifest: %s\n", *output)
	fmt.Println("JWTs were written to the manifest; they were not printed.")
}

func ensureUser(
	ctx context.Context,
	tx pgx.Tx,
	email string,
	name string,
	role string,
	passwordHash string,
) uuid.UUID {
	var id uuid.UUID
	var existingRole string

	err := tx.QueryRow(ctx, `
		SELECT id, role
		FROM users
		WHERE LOWER(email) = LOWER($1)
	`, email).Scan(&id, &existingRole)

	if err == nil {
		if existingRole != role {
			fatal(fmt.Errorf("test identity %s exists with unexpected role %s", email, existingRole))
		}
		_, err = tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, id, passwordHash)
		if err != nil {
			fatal(fmt.Errorf("refresh test identity password %s: %w", email, err))
		}
		return id
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		fatal(fmt.Errorf("look up test identity %s: %w", email, err))
	}

	id = uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO users (id, role, name, email, password_hash)
		VALUES ($1, $2, $3, $4, $5)
	`, id, role, name, email, passwordHash)
	if err != nil {
		fatal(fmt.Errorf("create test identity %s: %w", email, err))
	}

	return id
}

func ensureMenuItem(ctx context.Context, tx pgx.Tx, restaurantID uuid.UUID, number int) uuid.UUID {
	name := fmt.Sprintf("Load Test Meal %02d", number)

	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id
		FROM menu_items
		WHERE restaurant_id = $1 AND name = $2
	`, restaurantID, name).Scan(&id)

	if err == nil {
		_, err = tx.Exec(ctx, `
			UPDATE menu_items
			SET is_available = TRUE,
				price = 12000,
				description = 'Dedicated load-test menu item',
				updated_at = NOW()
			WHERE id = $1
		`, id)
		if err != nil {
			fatal(fmt.Errorf("refresh test menu item: %w", err))
		}
		return id
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		fatal(fmt.Errorf("look up test menu item: %w", err))
	}

	id = uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO menu_items (
			id, restaurant_id, name, description, price, is_available
		)
		VALUES ($1, $2, $3, 'Dedicated load-test menu item', 12000, TRUE)
	`, id, restaurantID, name)
	if err != nil {
		fatal(fmt.Errorf("create test menu item: %w", err))
	}

	return id
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "loadseed:", strings.TrimSpace(err.Error()))
	os.Exit(1)
}
