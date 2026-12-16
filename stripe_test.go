package billing_test

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/eventtest"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"

	"github.com/crenspire/laravel-go-billing"
)

func TestStripeCheckoutCreatesTheCustomerAndASession(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	stripe := httpclienttest.New(client).
		Respond("api.stripe.com/v1/customers", httpclienttest.JSON(map[string]any{"id": "cus_123", "object": "customer"})).
		Respond("api.stripe.com/v1/checkout/sessions", httpclienttest.JSON(map[string]any{
			"id":  "cs_test_1",
			"url": "https://checkout.stripe.com/c/pay/cs_test_1",
		})).
		PreventStrayRequests()

	session, err := billing.Checkout(ctx, &user, "price_monthly", billing.CheckoutOptions{
		TrialDays:  14,
		SuccessURL: "https://example.com/done",
		CancelURL:  "https://example.com/pricing",
	})
	must(t, err)

	if session.URL != "https://checkout.stripe.com/c/pay/cs_test_1" || session.ID != "cs_test_1" {
		t.Fatalf("got %+v", session)
	}
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		data := req.Data()
		return req.Method == http.MethodPost &&
			req.URL == "https://api.stripe.com/v1/customers" &&
			req.HasHeader("Authorization", "Bearer "+stripeSecret) &&
			data["email"] == "taylor@example.com" &&
			data["name"] == "taylor" &&
			data["metadata[billable_type]"] == "user" &&
			data["metadata[billable_id]"] == strconv.FormatInt(user.ID, 10)
	})
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		data := req.Data()
		return req.URL == "https://api.stripe.com/v1/checkout/sessions" &&
			data["mode"] == "subscription" &&
			data["customer"] == "cus_123" &&
			data["line_items[0][price]"] == "price_monthly" &&
			data["line_items[0][quantity]"] == "1" &&
			data["subscription_data[trial_period_days]"] == "14" &&
			data["subscription_data[metadata][billable_id]"] == strconv.FormatInt(user.ID, 10) &&
			data["subscription_data[metadata][subscription_type]"] == "default" &&
			data["success_url"] == "https://example.com/done"
	})
	client.AssertDatabaseHas("billing_customers", db.Values{
		"billable_type":        "user",
		"billable_id":          user.ID,
		"provider":             "stripe",
		"provider_customer_id": "cus_123",
		"email":                "taylor@example.com",
	})

	// A second checkout reuses the customer.
	_, err = billing.Checkout(ctx, &user, "price_monthly", billing.CheckoutOptions{
		SuccessURL: "https://example.com/done",
		CancelURL:  "https://example.com/pricing",
	})
	must(t, err)
	stripe.AssertSentCount(3)
	client.AssertDatabaseCount("billing_customers", 1)
}

func TestStripeErrorsBecomeProviderErrors(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	httpclienttest.New(client).Respond("api.stripe.com/*", httpclienttest.JSON(map[string]any{
		"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing", "message": "No such price: 'price_nope'"},
	}).WithStatus(400))

	_, err := billing.Checkout(ctx, &user, "price_nope", billing.CheckoutOptions{})

	var providerErr *billing.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Status != 400 || providerErr.Message != "No such price: 'price_nope'" {
		t.Fatalf("got %v, want a *billing.ProviderError with Stripe's message", err)
	}
}

func TestStripeNeedsItsSecret(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"STRIPE_SECRET": ""}))
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	stripe := httpclienttest.New(client)

	_, err := billing.CreateCustomer(ctx, &user, billing.CustomerOptions{})

	var notConfigured *billing.NotConfiguredError
	if !errors.As(err, &notConfigured) || notConfigured.Setting != "STRIPE_SECRET" {
		t.Fatalf("got %v, want a *billing.NotConfiguredError for STRIPE_SECRET", err)
	}
	stripe.AssertNothingSent()
}

func TestStripeSubscriptionWebhooksSyncTheSubscription(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	dispatched := eventtest.New(client)
	periodEnd := date.Now(ctx).Add(30 * 24 * time.Hour)
	created := map[string]any{
		"id":   "evt_1",
		"type": "customer.subscription.created",
		"data": map[string]any{"object": stripeSubscription("sub_1", "active", "price_monthly", periodEnd, map[string]any{
			"metadata": map[string]string{
				"billable_type":     "user",
				"billable_id":       strconv.FormatInt(user.ID, 10),
				"subscription_type": "default",
			},
		})},
	}

	postStripeWebhook(t, client, created).AssertOK()
	// Stripe retries; the second delivery changes nothing.
	postStripeWebhook(t, client, created).AssertOK()

	client.AssertDatabaseHas("billing_subscriptions", db.Values{
		"billable_type":            "user",
		"billable_id":              user.ID,
		"provider":                 "stripe",
		"type":                     "default",
		"provider_subscription_id": "sub_1",
		"provider_plan_id":         "price_monthly",
		"status":                   "active",
	})
	client.AssertDatabaseHas("billing_customers", db.Values{"provider_customer_id": "cus_123", "billable_id": user.ID})
	client.AssertDatabaseCount("billing_webhook_events", 1)
	dispatched.AssertDispatchedTimes[billing.SubscriptionCreated](1)
	dispatched.AssertDispatchedTimes[billing.WebhookHandled](1)
	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, true)

	postStripeWebhook(t, client, map[string]any{
		"id":   "evt_2",
		"type": "customer.subscription.updated",
		"data": map[string]any{"object": stripeSubscription("sub_1", "active", "price_monthly", periodEnd, map[string]any{
			"cancel_at_period_end": true,
		})},
	}).AssertOK()

	dispatched.AssertDispatched(func(e billing.SubscriptionCancelled) bool {
		return e.Subscription.EndsAt != nil && e.Subscription.EndsAt.Unix() == periodEnd.Unix()
	})
	onGrace, err := billing.OnGracePeriod(ctx, &user, "default")
	check(t, onGrace, err, true)

	postStripeWebhook(t, client, map[string]any{
		"id":   "evt_3",
		"type": "customer.subscription.deleted",
		"data": map[string]any{"object": stripeSubscription("sub_1", "canceled", "price_monthly", periodEnd, map[string]any{
			"ended_at": date.Now(ctx).Unix(),
		})},
	}).AssertOK()

	client.AssertDatabaseHas("billing_subscriptions", db.Values{"provider_subscription_id": "sub_1", "status": "canceled"})
	subscribed, err = billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)
}

func TestStripeCheckoutCompletedFetchesTheSubscription(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertCustomer(t, ctx, user, billing.ProviderStripe, "cus_123")
	periodEnd := date.Now(ctx).Add(30 * 24 * time.Hour)
	stripe := httpclienttest.New(client).
		Respond("api.stripe.com/v1/subscriptions/sub_9", httpclienttest.JSON(stripeSubscription("sub_9", "trialing", "price_monthly", periodEnd, map[string]any{
			"trial_end": periodEnd.Unix(),
		}))).
		PreventStrayRequests()

	postStripeWebhook(t, client, map[string]any{
		"id":   "evt_10",
		"type": "checkout.session.completed",
		"data": map[string]any{"object": map[string]any{
			"id":             "cs_1",
			"object":         "checkout.session",
			"mode":           "subscription",
			"customer":       "cus_123",
			"subscription":   "sub_9",
			"payment_status": "paid",
			"metadata":       map[string]string{},
		}},
	}).AssertOK()

	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Method == http.MethodGet && req.URL == "https://api.stripe.com/v1/subscriptions/sub_9"
	})
	// The subscription had no metadata, so its customer tied it to the user.
	client.AssertDatabaseHas("billing_subscriptions", db.Values{
		"billable_id":              user.ID,
		"provider_subscription_id": "sub_9",
		"status":                   "trialing",
	})
	onTrial, err := billing.OnTrial(ctx, &user, "default")
	check(t, onTrial, err, true)
}

func TestStripePaymentWebhooksDispatchPaymentEvents(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertCustomer(t, ctx, user, billing.ProviderStripe, "cus_123")
	dispatched := eventtest.New(client)

	postStripeWebhook(t, client, map[string]any{
		"id":   "evt_20",
		"type": "checkout.session.completed",
		"data": map[string]any{"object": map[string]any{
			"id":             "cs_2",
			"mode":           "payment",
			"customer":       "cus_123",
			"payment_intent": "pi_1",
			"payment_status": "paid",
			"amount_total":   4999,
			"currency":       "usd",
			"metadata":       map[string]string{"order": "42"},
		}},
	}).AssertOK()
	postStripeWebhook(t, client, map[string]any{
		"id":   "evt_21",
		"type": "invoice.payment_failed",
		"data": map[string]any{"object": map[string]any{
			"id":           "in_1",
			"customer":     "cus_123",
			"subscription": "sub_1",
			"amount_paid":  0,
			"amount_due":   1500,
			"currency":     "usd",
		}},
	}).AssertOK()

	userID := strconv.FormatInt(user.ID, 10)
	dispatched.AssertDispatched(func(e billing.PaymentSucceeded) bool {
		return e.Payment.ID == "pi_1" && e.Payment.Amount == 4999 && e.Payment.Metadata["order"] == "42" &&
			e.BillableType == "user" && e.BillableID == userID
	})
	dispatched.AssertDispatched(func(e billing.PaymentFailed) bool {
		return e.Payment.ID == "in_1" && e.Payment.Amount == 1500 && e.Payment.SubscriptionID == "sub_1" && e.BillableID == userID
	})
}

func TestStripeWebhooksNeedAValidSignature(t *testing.T) {
	client := newApp(t)
	body := encode(t, map[string]any{"id": "evt_1", "type": "customer.subscription.created", "data": map[string]any{"object": map[string]any{}}})
	now := date.Now(client.Context()).Unix()

	client.PostBody(billing.StripeWebhookPath, "application/json", body).AssertBadRequest()
	client.WithHeader("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", now, billing.StripeSignature("whsec_wrong", now, body))).
		PostBody(billing.StripeWebhookPath, "application/json", body).
		AssertBadRequest()
	old := now - 3600
	client.WithHeader("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", old, billing.StripeSignature(stripeWebhookSecret, old, body))).
		PostBody(billing.StripeWebhookPath, "application/json", body).
		AssertBadRequest()

	client.AssertDatabaseCount("billing_webhook_events", 0)
}

func TestCancelResumeAndCancelNowOnStripe(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertSubscription(t, ctx, user, billing.ProviderStripe, "sub_1")
	periodEnd := date.Now(ctx).Add(10 * 24 * time.Hour).Truncate(time.Second)
	dispatched := eventtest.New(client)
	stripe := httpclienttest.New(client).
		Respond("api.stripe.com/v1/subscriptions/sub_1", httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
			switch {
			case req.Method == http.MethodDelete:
				return httpclienttest.JSON(stripeSubscription("sub_1", "canceled", "price_monthly", periodEnd, map[string]any{
					"ended_at": date.Now(ctx).Unix(),
				}))
			case req.Data()["cancel_at_period_end"] == "true":
				return httpclienttest.JSON(stripeSubscription("sub_1", "active", "price_monthly", periodEnd, map[string]any{
					"cancel_at_period_end": true,
				}))
			}

			return httpclienttest.JSON(stripeSubscription("sub_1", "active", "price_monthly", periodEnd, nil))
		})).
		PreventStrayRequests()

	sub, err := billing.Cancel(ctx, &user, "default")
	must(t, err)
	if !sub.OnGracePeriod(ctx) || !sub.Valid(ctx) || !sub.EndsAt.Equal(periodEnd) {
		t.Fatalf("got %+v, want a subscription on its grace period until %v", sub, periodEnd)
	}
	dispatched.AssertDispatchedTimes[billing.SubscriptionCancelled](1)

	sub, err = billing.Resume(ctx, &user, "default")
	must(t, err)
	if sub.EndsAt != nil || sub.Canceled() {
		t.Fatalf("got %+v, want a resumed subscription", sub)
	}
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Data()["cancel_at_period_end"] == "false"
	})

	_, err = billing.Resume(ctx, &user, "default")
	if !errors.Is(err, billing.ErrNotOnGracePeriod) {
		t.Fatalf("got %v, want ErrNotOnGracePeriod", err)
	}

	sub, err = billing.CancelNow(ctx, &user, "default")
	must(t, err)
	if sub.Status != billing.StatusCanceled || sub.Valid(ctx) {
		t.Fatalf("got %+v, want a cancelled subscription", sub)
	}
	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)
}

func TestSwapOnStripe(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertSubscription(t, ctx, user, billing.ProviderStripe, "sub_1")
	periodEnd := date.Now(ctx).Add(10 * 24 * time.Hour)
	stripe := httpclienttest.New(client).
		Respond("api.stripe.com/v1/subscriptions/sub_1", httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
			if req.Method == http.MethodGet {
				return httpclienttest.JSON(stripeSubscription("sub_1", "active", "price_monthly", periodEnd, nil))
			}

			return httpclienttest.JSON(stripeSubscription("sub_1", "active", "price_yearly", periodEnd, nil))
		})).
		PreventStrayRequests()

	sub, err := billing.Swap(ctx, &user, "default", "price_yearly", billing.SwapOptions{NoProrate: true})
	must(t, err)

	if sub.ProviderPlanID != "price_yearly" {
		t.Fatalf("got plan %q, want price_yearly", sub.ProviderPlanID)
	}
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		data := req.Data()
		return req.Method == http.MethodPost &&
			data["items[0][id]"] == "si_123" &&
			data["items[0][price]"] == "price_yearly" &&
			data["proration_behavior"] == "none"
	})
}

func TestStripePortalAndCharge(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")

	_, err := billing.PortalURL(ctx, &user, "https://example.com/account")
	if _, ok := errors.AsType[*billing.NoCustomerError](err); !ok {
		t.Fatalf("got %v, want a *billing.NoCustomerError", err)
	}

	insertCustomer(t, ctx, user, billing.ProviderStripe, "cus_123")
	stripe := httpclienttest.New(client).
		Respond("api.stripe.com/v1/billing_portal/sessions", httpclienttest.JSON(map[string]any{"url": "https://billing.stripe.com/p/session/1"})).
		Respond("api.stripe.com/v1/checkout/sessions", httpclienttest.JSON(map[string]any{"id": "cs_9", "url": "https://checkout.stripe.com/c/pay/cs_9"})).
		PreventStrayRequests()

	portal, err := billing.PortalURL(ctx, &user, "https://example.com/account")
	must(t, err)
	if portal != "https://billing.stripe.com/p/session/1" {
		t.Fatalf("got %q", portal)
	}

	session, err := billing.Charge(ctx, &user, billing.ChargeOptions{
		Amount:      4999,
		Description: "Design review",
		SuccessURL:  "https://example.com/thanks",
		CancelURL:   "https://example.com/cart",
	})
	must(t, err)
	if session.URL != "https://checkout.stripe.com/c/pay/cs_9" {
		t.Fatalf("got %+v", session)
	}
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		data := req.Data()
		return req.URL == "https://api.stripe.com/v1/billing_portal/sessions" &&
			data["customer"] == "cus_123" && data["return_url"] == "https://example.com/account"
	})
	stripe.AssertSent(func(req *httpclienttest.Request) bool {
		data := req.Data()
		return req.URL == "https://api.stripe.com/v1/checkout/sessions" &&
			data["mode"] == "payment" &&
			data["customer"] == "cus_123" &&
			data["line_items[0][price_data][currency]"] == "usd" &&
			data["line_items[0][price_data][unit_amount]"] == "4999" &&
			data["line_items[0][price_data][product_data][name]"] == "Design review"
	})
}
