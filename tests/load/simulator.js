import http from "k6/http";
import { check, sleep } from "k6";
import crypto from "k6/crypto";
import exec from "k6/execution";
import { Counter, Rate } from "k6/metrics";

const BASE_URL = __ENV.BASE_URL || "http://localhost:8080";
const PAYMENT_SECRET = __ENV.PAYMENT_WEBHOOK_SECRET;
const manifest = JSON.parse(open("./manifest.json"));
const ORDER_COUNT = Number(__ENV.ORDER_COUNT || 300);
const RIDER_VUS = Number(__ENV.RIDER_VUS || 100);

const ordersCreated = new Counter("load_orders_created");
const paymentsSucceeded = new Counter("load_payments_succeeded");
const ordersReady = new Counter("load_orders_ready");
const ordersAssigned = new Counter("load_orders_assigned");
const ordersUnassigned = new Counter("load_orders_unassigned");
const riderLocations = new Counter("load_rider_locations");
const offersSeen = new Counter("load_offers_seen");
const offersAccepted = new Counter("load_offers_accepted");
const capacityConflicts = new Counter("load_capacity_conflicts");
const deliveriesCompleted = new Counter("load_deliveries_completed");
const apiErrors = new Rate("load_api_error_rate");

export const options = {
    scenarios: {
        restaurants: {
            executor: "per-vu-iterations",
            vus: 5,
            iterations: 1,
            exec: "restaurantFlow",
            startTime: "0s",
            maxDuration: "120s",
        },
        moving_riders: {
            executor: "constant-vus",
            vus: RIDER_VUS,
            duration: __ENV.RIDER_DURATION || "120s",
            exec: "riderFlow",
            startTime: "0s",
        },
    },
    thresholds: {
        checks: ["rate>0.90"],
        http_req_duration: ["p(95)<3000"],
        load_orders_ready: [`count==${ORDER_COUNT}`],
        load_orders_assigned: [`count==${ORDER_COUNT}`],
    },
};

function headers(token, extra = {}) {
    return {
        "Content-Type": "application/json",
        Authorization: `Bearer ${token}`,
        ...extra,
    };
}

function requestParams(token, extra = {}) {
    return {
        headers: headers(token, extra),
        timeout: "15s",
    };
}

function batchRequests(requests, size = 20) {
    const responses = [];

    for (let i = 0; i < requests.length; i += size) {
        const chunk = requests.slice(i, i + size);
        responses.push(...http.batch(chunk));
    }

    return responses;
}

function requireStatus(response, expected, label) {
    const ok = response.status === expected;
    check(response, {
        [`${label}: HTTP ${expected}`]: () => ok,
    });

    if (!ok) {
        throw new Error(
            `${label} failed: HTTP ${response.status}; response=${String(response.body).slice(0, 300)}`
        );
    }
}

export function setup() {
    if (!PAYMENT_SECRET) {
        throw new Error("PAYMENT_WEBHOOK_SECRET environment variable is required");
    }

    if (
        manifest.customers.length !== 20 ||
        manifest.restaurants.length !== 5 ||
        manifest.riders.length !== 100
    ) {
        throw new Error("Unexpected manifest counts; expected 20 customers, 5 restaurants and 100 riders");
    }

    if (!Number.isInteger(ORDER_COUNT) || ORDER_COUNT < 1 || ORDER_COUNT > 300) {
        throw new Error("ORDER_COUNT must be between 1 and 300");
    }
    if (!Number.isInteger(RIDER_VUS) || RIDER_VUS < 1 || RIDER_VUS > 100) {
        throw new Error("RIDER_VUS must be between 1 and 100");
    }

    const runID = manifest.run_id;
    const marker = `load-run:${runID}`;
    const orderRequests = [];

    // Create 300 orders, evenly distributed across customers and restaurants.
    for (let i = 0; i < ORDER_COUNT; i++) {
        const customer = manifest.customers[i % manifest.customers.length];
        const restaurant = manifest.restaurants[i % manifest.restaurants.length];

        const latitude = restaurant.latitude + ((i % 7) - 3) * 0.001;
        const longitude = restaurant.longitude + ((i % 9) - 4) * 0.001;

        const body = JSON.stringify({
            restaurant_id: restaurant.id,
            items: [
                {
                    menu_item_id: restaurant.menu_item_id,
                    quantity: 1,
                },
            ],
            delivery_address: {
                city: "Chandigarh",
                state: "Chandigarh",
                country: "India",
                label: `Load Test Delivery ${i + 1}`,
            },
            delivery_latitude: latitude,
            delivery_longitude: longitude,
            notes: marker,
        });

        orderRequests.push({
            method: "POST",
            url: `${BASE_URL}/api/orders`,
            body,
            params: requestParams(customer.token, {
                "Idempotency-Key": `load:${runID}:${i + 1}`,
            }),
        });
    }

    const orderResponses = batchRequests(orderRequests);
    const orders = [];

    for (let i = 0; i < orderResponses.length; i++) {
        const response = orderResponses[i];
        requireStatus(response, 201, `create order ${i + 1}`);

        const parsed = JSON.parse(response.body);
        if (!parsed.id) {
            throw new Error(`Order ${i + 1} response did not contain an ID`);
        }

        orders.push({
            id: parsed.id,
            restaurantIndex: i % manifest.restaurants.length,
            customerToken: manifest.customers[i % manifest.customers.length].token,
        });
        ordersCreated.add(1);
    }

    // Sign and submit 300 payment webhooks.
    const paymentRequests = [];

    for (let i = 0; i < orders.length; i++) {
        const timestamp = Math.floor(Date.now() / 1000);
        const body = JSON.stringify({
            id: `load-${runID}-payment-${i + 1}`,
            type: "payment.succeeded",
            data: {
                order_id: orders[i].id,
                amount: 12000,
            },
        });

        const signature = crypto.hmac(
            "sha256",
            PAYMENT_SECRET,
            `${timestamp}.${body}`,
            "hex"
        );

        paymentRequests.push({
            method: "POST",
            url: `${BASE_URL}/api/payments/webhook`,
            body,
            params: {
                headers: {
                    "Content-Type": "application/json",
                    "X-Signature": `t=${timestamp},v1=${signature}`,
                },
                timeout: "15s",
            },
        });
    }

    const paymentResponses = batchRequests(paymentRequests);

    for (let i = 0; i < paymentResponses.length; i++) {
        requireStatus(paymentResponses[i], 200, `payment ${i + 1}`);
        paymentsSucceeded.add(1);
    }

    // Bring every rider online before restaurants start marking orders READY.
    const activeRiders = Array.from(
        { length: RIDER_VUS },
        (_, i) => manifest.riders[
            Math.floor(i * manifest.riders.length / RIDER_VUS)
        ]
    );
    const locationRequests = activeRiders.map((rider) => ({
        method: "POST",
        url: `${BASE_URL}/api/riders/${rider.id}/location`,
        body: JSON.stringify({
            latitude: rider.latitude,
            longitude: rider.longitude,
        }),
        params: requestParams(rider.token),
    }));

    const locationResponses = batchRequests(locationRequests);

    for (let i = 0; i < locationResponses.length; i++) {
        requireStatus(locationResponses[i], 200, `initial rider location ${i + 1}`);
        riderLocations.add(1);
    }

    console.log(`Prepared ${orders.length} paid orders for run ${runID}.`);
    console.log(`Initial location updates sent to ${activeRiders.length} riders.`);

    return {
        manifest,
        orders,
        activeRiders,
    };
}

export function teardown(data) {
    const auditRequests = data.orders.map((order) => ({
        method: "GET",
        url: `${BASE_URL}/api/orders/${order.id}`,
        params: requestParams(order.customerToken),
    }));

    const auditResponses = batchRequests(auditRequests);

    for (let i = 0; i < auditResponses.length; i++) {
        const response = auditResponses[i];

        requireStatus(response, 200, `assignment audit order ${i + 1}`);

        let order;
        try {
            order = JSON.parse(response.body);
        } catch (_) {
            throw new Error(`Assignment audit order ${i + 1} returned invalid JSON`);
        }

        if (order.rider_id) {
            ordersAssigned.add(1);
        } else {
            ordersUnassigned.add(1);
        }
    }

    console.log(
        `Assignment audit complete: checked ${data.orders.length} orders.`
    );
}

export function restaurantFlow(data) {
    const restaurantIndex =
        exec.scenario.iterationInTest % data.manifest.restaurants.length;
    const restaurant = data.manifest.restaurants[restaurantIndex];

    const restaurantOrders = data.orders.filter(
        (order) => order.restaurantIndex === restaurantIndex
    );

    const acceptRequests = restaurantOrders.map((order) => ({
        method: "POST",
        url: `${BASE_URL}/api/orders/${order.id}/status`,
        body: JSON.stringify({ status: "ACCEPTED" }),
        params: requestParams(restaurant.token),
    }));

    const acceptResponses = batchRequests(acceptRequests);

    for (let i = 0; i < acceptResponses.length; i++) {
        requireStatus(
            acceptResponses[i],
            200,
            `restaurant ${restaurantIndex + 1} accept order ${i + 1}`
        );
    }

    const readyRequests = restaurantOrders.map((order) => ({
        method: "POST",
        url: `${BASE_URL}/api/orders/${order.id}/status`,
        body: JSON.stringify({ status: "READY" }),
        params: requestParams(restaurant.token),
    }));

    const readyResponses = batchRequests(readyRequests);

    for (let i = 0; i < readyResponses.length; i++) {
        requireStatus(
            readyResponses[i],
            200,
            `restaurant ${restaurantIndex + 1} ready order ${i + 1}`
        );
        ordersReady.add(1);
    }
}

export function riderFlow(data) {
    const rider = data.activeRiders[
        (__VU - 1) % data.activeRiders.length
    ];
    let iteration = 0;

    while (true) {
        // Move around the rider's assigned Chandigarh restaurant zone.
        const latOffset = Math.sin(iteration / 5) * 0.003;
        const lonOffset = Math.cos(iteration / 5) * 0.003;

        const location = http.post(
            `${BASE_URL}/api/riders/${rider.id}/location`,
            JSON.stringify({
                latitude: rider.latitude + latOffset,
                longitude: rider.longitude + lonOffset,
            }),
            requestParams(rider.token)
        );

        if (location.status === 200) {
            riderLocations.add(1);
            apiErrors.add(false);
        } else {
            apiErrors.add(true);
        }

        const offerResponse = http.get(
            `${BASE_URL}/api/riders/${rider.id}/offers`,
            requestParams(rider.token)
        );

        if (offerResponse.status === 200) {
            apiErrors.add(false);

            const offerData = JSON.parse(offerResponse.body);
            const offers = offerData.offers || [];
            offersSeen.add(offers.length);

            // Accept at most one offer per polling cycle.
            if (offers.length > 0) {
                const offer = offers[0];

                const accepted = http.post(
                    `${BASE_URL}/api/riders/${rider.id}/offers/${offer.offer_id}/accept`,
                    null,
                    requestParams(rider.token)
                );

                if (accepted.status === 200) {
                    offersAccepted.add(1);

                    const pickedUp = http.post(
                        `${BASE_URL}/api/orders/${offer.order_id}/status`,
                        JSON.stringify({ status: "PICKED_UP" }),
                        requestParams(rider.token)
                    );

                    if (pickedUp.status === 200) {
                        const delivered = http.post(
                            `${BASE_URL}/api/orders/${offer.order_id}/status`,
                            JSON.stringify({ status: "DELIVERED" }),
                            requestParams(rider.token)
                        );

                        if (delivered.status === 200) {
                            deliveriesCompleted.add(1);
                        } else {
                            apiErrors.add(true);
                        }
                    } else {
                        apiErrors.add(true);
                    }
                } else if (accepted.status === 409) {
                    // A competing or stale offer is not an infrastructure failure.
                    capacityConflicts.add(1);
                } else {
                    apiErrors.add(true);
                }
            }
        } else {
            apiErrors.add(true);
        }

        iteration++;
        sleep(1);
    }
}