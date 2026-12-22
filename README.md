# Tomato — Food Delivery Backend

Tomato is a Go-based food delivery backend featuring order management, payment verification, real-time rider dispatch, live delivery tracking, and AI-powered customer support.

## Features

- JWT authentication with customer, restaurant, rider, and admin roles.
- Order creation with idempotency protection.
- Transactional order state transitions.
- PostgreSQL-backed order and payment management.
- Redis-backed rider locations and dispatch coordination.
- Automatic rider dispatch with expiring offers and retry handling.
- Rider capacity enforcement and concurrent assignment protection.
- Real-time order tracking using Server-Sent Events (SSE).
- ETA estimates based on verified rider location and delivery coordinates.
- HMAC-SHA256 payment webhook verification and replay protection.
- AI customer support using Groq tool calls, with a database-backed fallback.
- Evaluator-only test actor creation endpoint.
- Load simulator for high-concurrency dispatch testing.

## Technology Stack

- Go
- PostgreSQL 16
- Redis 7
- Docker and Docker Compose
- Chi HTTP router
- JWT authentication
- Groq API for AI support
- k6 for load testing

## Architecture

The application runs as two processes using the same Go binary:

- **API:** Handles authentication, orders, payments, rider operations, support, and tracking.
- **Worker:** Processes pending dispatch events, creates rider offers, expires timed-out offers, and schedules retries.

PostgreSQL stores persistent application data. Redis supports rider geolocation, online status, dispatch coordination, and live tracking events.

## Prerequisites

- Go version compatible with `go.mod`.
- Docker and Docker Compose.
- PostgreSQL and Redis are provided through Docker Compose.
- Goose CLI for database migrations.
- k6 for load testing.

## Configuration

Create a `.env` file in the project root.

Example local development configuration:

```env
APP_ENV=development
PORT=8080
APP_MODE=all

POSTGRES_USER=tomato
POSTGRES_PASSWORD=tomato_dev
POSTGRES_DB=tomato
POSTGRES_PORT=5432
DATABASE_URL=postgres://tomato:tomato_dev@localhost:5432/tomato?sslmode=disable
REDIS_PORT=6379
REDIS_URL=redis://localhost:6379/0

JWT_SECRET=replace_with_a_random_secret_at_least_32_characters
PAYMENT_WEBHOOK_SECRET=whsec_aiopen_r2_test

ENABLE_EVAL_ENDPOINT=true

GROQ_API_KEY=
GROQ_MODEL=openai/gpt-oss-20b
GROQ_BASE_URL=https://api.groq.com/openai/v1
```

Never use development credentials in production.

### Application environment variables

| Variable | Description |
|---|---|
| `APP_ENV` | Application environment |
| `APP_MODE` | `api`, `worker`, or `all` |
| `PORT` | HTTP server port |
| `DATABASE_URL` | PostgreSQL connection URL |
| `REDIS_URL` | Redis connection URL |
| `JWT_SECRET` | JWT signing secret, minimum 32 characters |
| `PAYMENT_WEBHOOK_SECRET` | Payment webhook HMAC secret |
| `ENABLE_EVAL_ENDPOINT` | Enables evaluator actor creation |
| `GROQ_API_KEY` | Optional Groq API key |
| `GROQ_MODEL` | Groq model name |
| `GROQ_BASE_URL` | Groq API base URL |

Dispatch configuration includes a 30-second offer timeout, a 60-second rider offline threshold, and a 5 km search radius.

## Local Setup

### 1. Start PostgreSQL and Redis

```bash
docker compose up -d postgres redis
```

### 2. Apply database migrations

Install the standalone Goose CLI if it is not already installed.

Apply migrations from the project root:

```bash
goose -dir migrations postgres "postgres://tomato:tomato_dev@localhost:5432/tomato?sslmode=disable" up
```

The migration files are located in `migrations/`.

### 3. Build and start the API and worker

```bash
docker compose up -d --build api worker
```

### 4. Verify services

```bash
docker compose ps
```

API base URL:

```text
http://localhost:8080
```

API documentation:

```text
http://localhost:8080/docs
```

OpenAPI specification:

```text
http://localhost:8080/docs/openapi.yaml
```

## Running Without Dockerized API and Worker

Start the infrastructure:

```bash
docker compose up -d postgres redis
```

Run the API:

```bash
go run ./cmd/tomato api
```

Run the worker in a separate terminal:

```bash
go run ./cmd/tomato worker
```

Run both in one process:

```bash
go run ./cmd/tomato all
```

## API Overview

All application endpoints are prefixed with `/api`.

### Authentication

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/auth/register` | Register an account |
| POST | `/api/auth/login` | Authenticate |
| GET | `/api/auth/me` | Get authenticated customer identity |

Protected endpoints use:

```http
Authorization: Bearer <JWT>
```

### Orders

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/orders` | Create an order |
| GET | `/api/orders/{id}` | Retrieve order details |
| POST | `/api/orders/{id}/status` | Update order status |
| GET | `/api/orders/{id}/track` | Stream live tracking events |

Order creation supports the `Idempotency-Key` header.

The supported forward state transitions are:

```text
PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED
```

Restaurant and assigned-rider permissions are enforced during status transitions.

### Riders and Dispatch

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/riders/{id}/location` | Update rider location |
| GET | `/api/riders/{id}/offers` | List rider offers |
| POST | `/api/riders/{id}/offers/{offerId}/accept` | Accept an offer |

The dispatch worker selects eligible nearby riders, enforces capacity, and manages offer expiry and retries.

### Payments

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/payments/webhook` | Receive payment webhook events |

Payment webhooks use HMAC-SHA256 signature verification and timestamp validation.

### AI Customer Support

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/support/ask` | Ask a question about an order |

Support answers are grounded in authenticated customer order data and backend tools for order status, rider location, ETA, and delay classification.

If Groq or its tools are unavailable, the application uses a database-backed fallback response.

### Evaluator Endpoint

| Method | Endpoint | Description |
|---|---|---|
| POST | `/api/eval/actors` | Create evaluator test actors |

This endpoint is available only when:

```env
ENABLE_EVAL_ENDPOINT=true
```

It creates rider, restaurant, and customer test actors and returns their IDs and authentication tokens.

Keep this endpoint disabled in production unless explicitly required.

## Live Tracking

Order tracking uses Server-Sent Events.

Connect to:

```text
GET /api/orders/{id}/track
```

The endpoint sends an initial `tracking.snapshot` event, followed by published tracking events.

The connection uses keep-alive comments and ends when the client disconnects.

Tracking access is restricted to authorized order participants.

## Payment Webhook Verification

Webhook signatures use the following format:

```text
X-Signature: t=<unix_timestamp>,v1=<hex_hmac>
```

The HMAC-SHA256 input is:

```text
<timestamp>.<raw_request_body>
```

The signing key is configured using `PAYMENT_WEBHOOK_SECRET`.

The webhook handler validates signatures and timestamps and protects against replayed event processing.

## Testing

Run all Go tests:

```bash
go test ./... -count=1
```

Run the race detector:

```bash
go test -race ./... -count=1
```

Build the application:

```bash
go build ./cmd/tomato
```

## Load Testing

The k6 simulator is located at:

```text
tests/load/simulator.js
```

Run:

```bash
k6 run tests/load/simulator.js
```

The default evaluation scenario uses 100 virtual users and 300 orders.

The simulator exercises order creation, payment processing, restaurant status updates, rider movement, dispatch offer acceptance, and delivery completion.

It also checks assignment results and reports load-test metrics.

Test actors and load-test data should be managed using the provided load seed and cleanup utilities. Cleanup should always target the specific test run ID.

## Database Migrations

SQL migrations use Goose formatting.

Migration files:

```text
migrations/
  00001_initial_schema.sql
  00002_auth_credentials.sql
  00003_menu_items.sql
  00004_rider_locations.sql
  00005_order_delivery_coordinates.sql
```

Apply migrations:

```bash
goose -dir migrations postgres "$DATABASE_URL" up
```

Check migration status:

```bash
goose -dir migrations postgres "$DATABASE_URL" status
```

## Docker Operations

Start all services:

```bash
docker compose up -d
```

View logs:

```bash
docker compose logs -f
```

View running services:

```bash
docker compose ps
```

Stop application containers while preserving database volumes:

```bash
docker compose stop api worker
```

Stop all containers:

```bash
docker compose down
```

**Warning:** `docker compose down -v` deletes persistent database and Redis volumes.

## Project Structure

```text
tomato/
├── cmd/
│   ├── tomato/
│   ├── loadseed/
│   └── loadclean/
├── deployments/
│   └── docker/
├── internal/
│   ├── app/
│   ├── auth/
│   ├── config/
│   ├── dispatch/
│   ├── eval/
│   ├── health/
│   ├── http/
│   ├── orders/
│   ├── payments/
│   ├── riders/
│   ├── support/
│   └── tracking/
├── migrations/
├── tests/
│   └── load/
├── docker-compose.yml
├── go.mod
└── MakeFile
```

## License

Add the applicable project license before public distribution.
