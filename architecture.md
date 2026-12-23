# Tomato Backend Architecture

## 1. Overview

Tomato is a Go-based backend for a food-delivery platform. It exposes HTTP APIs for customers, restaurants, and riders, processes payment-provider webhooks, and coordinates delivery dispatch.

The backend is organized as a modular Go application. The API and background dispatch worker share application, domain, and infrastructure code.

## 2. High-level architecture

```mermaid
flowchart TB
    Customer[Customer Client]
    Restaurant[Restaurant Client]
    Rider[Rider Client]
    Provider[Payment Provider]

    API[Tomato HTTP API]
    Auth[Authentication and Authorization]
    Orders[Order Management]
    Payments[Payment Webhook Handler]
    Dispatch[Dispatch and Rider Workflow]
    Events[Transactional Outbox]
    Worker[Dispatch Worker]

    DB[(PostgreSQL Database)]

    Customer --> API
    Restaurant --> API
    Rider --> API
    Provider --> Payments
    API --> Auth
    Auth --> Orders
    Auth --> Dispatch
    API --> Payments
    Orders --> DB
    Payments --> DB
    Orders --> Events
    Events --> DB
    DB --> Worker
    Worker --> Dispatch
    Dispatch --> DB
```

This is a logical view of the system. The exact deployment topology and any optional infrastructure depend on the configured environment.

## 3. Main components

### HTTP API

The HTTP API is the entry point for client requests. It exposes endpoints for the main delivery workflows, including:

- Creating and retrieving orders.
- Updating order status as fulfilment progresses.
- Receiving payment-provider webhook events.
- Updating rider location.
- Listing and accepting rider dispatch offers.
- Reporting worker health.

Request logging middleware records request metadata such as method, path, status code, duration, and request ID. The API health endpoint is `/healthz`.

### Authentication and authorization

The backend uses signed JWT access tokens. Tokens carry actor identity and role, and are validated before protected operations are performed.

Role-based authorization separates customer, restaurant, and rider actions. For example, a restaurant can advance its own order through restaurant fulfilment states, while a rider performs pickup and delivery actions for an assigned order.

The JWT signing secret is supplied through environment configuration. It must not be committed to source control or printed in logs.

### Order management

Order management handles order creation, retrieval, and lifecycle transitions. An order is associated with a customer and restaurant and contains the information needed for fulfilment.

The lifecycle exercised by the application is:

```text
PLACED -> ACCEPTED -> READY -> PICKED_UP -> DELIVERED
```

Transitions are validated by the backend. Invalid transitions are rejected rather than silently changing order state. Payment state is tracked separately from fulfilment state.

### Payments and webhooks

The payment webhook endpoint accepts provider events and verifies their signature using the configured webhook secret. Successful payment events are persisted with provider event ID, payment ID, order ID, event type, payload, and receipt time.

Payment success and delivery completion are separate concerns: a successfully paid order is not necessarily accepted, picked up, or delivered.

Webhook handling should be idempotent so retries or duplicate provider event deliveries do not apply the same payment event more than once.

### Dispatch and rider workflow

Riders can publish location updates and retrieve available dispatch offers. An eligible rider can accept an offer, after which the rider workflow can progress the order through pickup and delivery.

Dispatch offers are persisted and have a state, including acceptance. Dispatch eligibility can depend on rider availability, location, and capacity.

The dispatch worker is monitored through `/api/worker/health`. The worker processes order-related work asynchronously rather than requiring every dispatch operation to complete inside the original customer request.

### Transactional outbox and background processing

Order status changes are recorded as outbox events so asynchronous processing can react to committed domain changes. The `order.status_changed` event type is used by the dispatch processing flow.

The outbox separates the transaction that changes business state from later background processing. This supports reliable asynchronous work and makes processing state observable.

## 4. Persistence model

PostgreSQL is the primary relational data store. The production environment used during testing was hosted on Neon.

The database contains records for core business concepts, including:

- Orders and their fulfilment/payment state.
- Payment events received from the payment provider.
- Dispatch offers made to riders.
- Outbox events used for asynchronous processing.
- User and role identities for customers, restaurants, and riders.

Database constraints and relationships support persisted-data integrity. Application services enforce business rules such as valid order-state transitions.

## 5. Important API workflows

### Customer order and payment

1. The customer authenticates and submits an order.
2. The API validates the request and creates the order in `PLACED` state.
3. The payment provider sends a signed webhook event.
4. The API verifies the signature and records the successful payment event.
5. Payment state is updated independently of fulfilment state.

### Restaurant fulfilment

1. The restaurant authenticates.
2. The restaurant accepts the order.
3. The restaurant marks the order `READY` when preparation is complete.
4. The order becomes eligible for rider dispatch.

### Rider delivery

1. The rider publishes location and availability.
2. The rider retrieves available offers.
3. The rider accepts an offer.
4. The rider marks the order `PICKED_UP`.
5. The rider marks the order `DELIVERED`.

Each state transition is authorized and validated by the backend.

## 6. Configuration and secrets

Runtime configuration is supplied through environment variables. Important configuration includes:

- `DATABASE_URL` for database connectivity.
- `JWT_SECRET` for signing and validating access tokens.
- `PAYMENT_WEBHOOK_SECRET` for verifying payment webhook signatures.

Production secrets must be configured in the deployment environment, not committed to Git. Local `.env` files and generated load-test manifests containing JWTs must remain untracked.

## 7. Deployment and operations

The application is deployed as a Go service on Render, with PostgreSQL hosted on Neon in the production test environment.

Operational checks include:

- `/healthz` for API process health.
- `/api/worker/health` for dispatch worker health.
- Structured HTTP request logs with request IDs and response durations.
- Database inspection of order, payment-event, dispatch-offer, and outbox state when diagnosing workflow failures.

A successful health check confirms that the health endpoint is responding; it does not by itself prove that payment, restaurant, or dispatch workflows are functioning end to end.

## 8. Testing

The project includes Go tests and a k6 load-test simulator.

The simulator provisions test identities, creates orders, submits signed payment webhooks, brings riders online, exercises restaurant and rider workflows, and audits final order assignment.

Load tests against production create persistent records. They should use dedicated test identities and a unique run ID. A production run should not be repeated with an old manifest/run ID because idempotency keys may cause existing orders to be reused. Payment and fulfilment states must be checked separately when interpreting results.

Recommended validation before release:

```bash
go test ./... -count=1
go test -race ./... -count=1
```

Run production load tests only with explicit approval, a fresh run ID, and a plan for handling test orders and payments.

## 9. Design considerations

- **Explicit state transitions:** order lifecycle changes are validated centrally.
- **Role separation:** customer, restaurant, and rider operations require the appropriate identity and permissions.
- **Webhook integrity:** payment events are authenticated using a signature and persisted for traceability.
- **Asynchronous dispatch:** outbox events allow dispatch work to happen outside the request that changes order state.
- **Observability:** request IDs and structured logs support tracing API requests; worker health is exposed separately.
- **Payment/fulfilment separation:** payment success must not be interpreted as proof of delivery.

---

