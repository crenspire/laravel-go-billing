package billing_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/eventtest"
	"go.laravel.com/httpclienttest"

	"github.com/crenspire/laravel-go-billing"
)

func razorpayAuthorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(razorpayKeyID+":"+razorpayKeySecret))
}

func TestRazorpayCheckoutCreatesAnIncompleteSubscription(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	dispatched := eventtest.New(client)
	razorpay := httpclienttest.New(client).
		Respond("api.razorpay.com/v1/subscriptions", httpclienttest.JSON(razorpaySubscription("sub_R1", "created", nil))).
		PreventStrayRequests()

	session, err := billing.Checkout(ctx, &user, "plan_monthly", billing.CheckoutOptions{})
	must(t, err)

	if session.URL != "https://rzp.io/i/sub_R1" || session.ID != "sub_R1" {
		t.Fatalf("got %+v", session)
	}
	razorpay.AssertSent(func(req *httpclienttest.Request) bool {
		body, err := req.JSON[map[string]any]()
		notes, _ := body["notes"].(map[string]any)
		return err == nil &&
			req.Method == http.MethodPost &&
			req.HasHeader("Authorization", razorpayAuthorization()) &&
			body["plan_id"] == "plan_monthly" &&
			body["total_count"] == float64(120) &&
			body["quantity"] == float64(1) &&
			notes["billable_id"] == strconv.FormatInt(user.ID, 10) &&
			notes["subscription_type"] == "default"
	})
	client.AssertDatabaseHas("billing_subscriptions", db.Values{
		"billable_id":              user.ID,
		"provider":                 "razorpay",
		"provider_subscription_id": "sub_R1",
		"provider_plan_id":         "plan_monthly",
		"status":                   "incomplete",
	})
	dispatched.AssertDispatchedTimes[billing.SubscriptionCreated](1)
	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)
}

func TestRazorpayTrialsStartLater(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	start := date.Now(ctx).AddDate(0, 0, 7).Unix()
	razorpay := httpclienttest.New(client).
		Respond("api.razorpay.com/v1/subscriptions", httpclienttest.JSON(razorpaySubscription("sub_R2", "created", map[string]any{
			"start_at": start,
		}))).
		PreventStrayRequests()

	_, err := billing.Checkout(ctx, &user, "plan_monthly", billing.CheckoutOptions{TrialDays: 7, TotalCount: 12})
	must(t, err)

	razorpay.AssertSent(func(req *httpclienttest.Request) bool {
		body, _ := req.JSON[map[string]any]()
		return body["total_count"] == float64(12) && body["start_at"] != nil
	})
	sub, err := billing.FindSubscription(ctx, &user, "default")
	must(t, err)
	if sub.TrialEndsAt == nil || sub.TrialEndsAt.Unix() != start {
		t.Fatalf("got trial end %v, want %v", sub.TrialEndsAt, time.Unix(start, 0))
	}
}

func TestRazorpaySubscriptionWebhooksSyncTheSubscription(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertSubscription(t, ctx, user, billing.ProviderRazorpay, "sub_R1", func(values db.Values) {
		values["status"] = billing.StatusIncomplete
		values["provider_plan_id"] = "plan_monthly"
	})
	dispatched := eventtest.New(client)
	activated := map[string]any{
		"entity":   "event",
		"event":    "subscription.activated",
		"contains": []string{"subscription"},
		"payload": map[string]any{
			"subscription": map[string]any{"entity": razorpaySubscription("sub_R1", "active", map[string]any{
				"customer_id": "cust_1",
				"current_end": date.Now(ctx).AddDate(0, 1, 0).Unix(),
			})},
		},
	}

	postRazorpayWebhook(t, client, "evt_R1", activated).AssertOK()
	postRazorpayWebhook(t, client, "evt_R1", activated).AssertOK()

	client.AssertDatabaseHas("billing_subscriptions", db.Values{"provider_subscription_id": "sub_R1", "status": "active"})
	client.AssertDatabaseHas("billing_customers", db.Values{"provider": "razorpay", "provider_customer_id": "cust_1", "billable_id": user.ID})
	dispatched.AssertDispatchedTimes[billing.SubscriptionUpdated](1)
	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, true)

	postRazorpayWebhook(t, client, "evt_R2", map[string]any{
		"entity": "event",
		"event":  "subscription.charged",
		"payload": map[string]any{
			"subscription": map[string]any{"entity": razorpaySubscription("sub_R1", "active", nil)},
			"payment": map[string]any{"entity": map[string]any{
				"id":          "pay_1",
				"entity":      "payment",
				"amount":      49900,
				"currency":    "INR",
				"customer_id": "cust_1",
				"notes":       []any{},
			}},
		},
	}).AssertOK()

	dispatched.AssertDispatched(func(e billing.PaymentSucceeded) bool {
		return e.Payment.ID == "pay_1" && e.Payment.Amount == 49900 && e.Payment.Currency == "inr" &&
			e.Payment.SubscriptionID == "sub_R1" && e.BillableID == strconv.FormatInt(user.ID, 10)
	})

	postRazorpayWebhook(t, client, "evt_R3", map[string]any{
		"entity": "event",
		"event":  "subscription.halted",
		"payload": map[string]any{
			"subscription": map[string]any{"entity": razorpaySubscription("sub_R1", "halted", nil)},
		},
	}).AssertOK()

	client.AssertDatabaseHas("billing_subscriptions", db.Values{"provider_subscription_id": "sub_R1", "status": "unpaid"})
	subscribed, err = billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)
}

func TestRazorpayWebhooksNeedAValidSignature(t *testing.T) {
	client := newRazorpayApp(t)
	body := encode(t, map[string]any{"event": "subscription.activated", "payload": map[string]any{}})

	client.PostBody(billing.RazorpayWebhookPath, "application/json", body).AssertBadRequest()
	client.WithHeader("X-Razorpay-Signature", billing.RazorpaySignature("wrong", body)).
		PostBody(billing.RazorpayWebhookPath, "application/json", body).
		AssertBadRequest()

	client.AssertDatabaseCount("billing_webhook_events", 0)
}

func TestRazorpayCancelKeepsItsEndThroughLaterWebhooks(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertSubscription(t, ctx, user, billing.ProviderRazorpay, "sub_R1", func(values db.Values) {
		values["provider_plan_id"] = "plan_monthly"
	})
	currentEnd := date.Now(ctx).AddDate(0, 0, 20).Unix()
	razorpay := httpclienttest.New(client).
		Respond("api.razorpay.com/v1/subscriptions/sub_R1/cancel", httpclienttest.AnswerFunc(func(req *httpclienttest.Request) httpclienttest.Answer {
			body, _ := req.JSON[map[string]any]()
			if body["cancel_at_cycle_end"] == float64(0) {
				return httpclienttest.JSON(razorpaySubscription("sub_R1", "cancelled", map[string]any{
					"ended_at": date.Now(ctx).Unix(),
				}))
			}

			return httpclienttest.JSON(razorpaySubscription("sub_R1", "active", map[string]any{"current_end": currentEnd}))
		})).
		PreventStrayRequests()

	sub, err := billing.Cancel(ctx, &user, "default")
	must(t, err)
	if sub.EndsAt == nil || sub.EndsAt.Unix() != currentEnd || !sub.OnGracePeriod(ctx) {
		t.Fatalf("got %+v, want it to end at the end of the cycle", sub)
	}
	razorpay.AssertSent(func(req *httpclienttest.Request) bool {
		body, _ := req.JSON[map[string]any]()
		return body["cancel_at_cycle_end"] == float64(1)
	})

	// Razorpay's entity doesn't show the scheduled cancellation, so a later
	// webhook keeps ends_at.
	postRazorpayWebhook(t, client, "evt_R9", map[string]any{
		"event": "subscription.charged",
		"payload": map[string]any{
			"subscription": map[string]any{"entity": razorpaySubscription("sub_R1", "active", nil)},
		},
	}).AssertOK()
	onGrace, err := billing.OnGracePeriod(ctx, &user, "default")
	check(t, onGrace, err, true)

	_, err = billing.Resume(ctx, &user, "default")
	if _, ok := errors.AsType[*billing.UnsupportedError](err); !ok {
		t.Fatalf("got %v, want a *billing.UnsupportedError", err)
	}

	sub, err = billing.CancelNow(ctx, &user, "default")
	must(t, err)
	if sub.Status != billing.StatusCanceled || sub.Valid(ctx) {
		t.Fatalf("got %+v, want a cancelled subscription", sub)
	}
}

func TestRazorpayHasNoPortalOrSwap(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	insertSubscription(t, ctx, user, billing.ProviderRazorpay, "sub_R1")
	razorpay := httpclienttest.New(client).PreventStrayRequests()

	_, err := billing.PortalURL(ctx, &user, "https://example.com/account")
	if _, ok := errors.AsType[*billing.UnsupportedError](err); !ok {
		t.Fatalf("got %v, want a *billing.UnsupportedError", err)
	}
	_, err = billing.Swap(ctx, &user, "default", "plan_yearly", billing.SwapOptions{})
	if _, ok := errors.AsType[*billing.UnsupportedError](err); !ok {
		t.Fatalf("got %v, want a *billing.UnsupportedError", err)
	}
	razorpay.AssertNothingSent()
}

func TestRazorpayChargeCreatesAPaymentLink(t *testing.T) {
	client := newRazorpayApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	dispatched := eventtest.New(client)
	razorpay := httpclienttest.New(client).
		Respond("api.razorpay.com/v1/payment_links", httpclienttest.JSON(map[string]any{
			"id":        "plink_1",
			"short_url": "https://rzp.io/i/plink1",
		})).
		PreventStrayRequests()

	session, err := billing.Charge(ctx, &user, billing.ChargeOptions{
		Amount:      49900,
		Description: "Panel design review",
		SuccessURL:  "https://example.com/thanks",
	})
	must(t, err)

	if session.URL != "https://rzp.io/i/plink1" {
		t.Fatalf("got %+v", session)
	}
	razorpay.AssertSent(func(req *httpclienttest.Request) bool {
		body, _ := req.JSON[map[string]any]()
		customer, _ := body["customer"].(map[string]any)
		return body["amount"] == float64(49900) &&
			body["currency"] == "INR" &&
			body["callback_url"] == "https://example.com/thanks" &&
			customer["email"] == "taylor@example.com"
	})

	postRazorpayWebhook(t, client, "evt_P1", map[string]any{
		"event": "payment_link.paid",
		"payload": map[string]any{
			"payment_link": map[string]any{"entity": map[string]any{
				"id":          "plink_1",
				"amount_paid": 49900,
				"currency":    "INR",
				"notes":       map[string]string{"billable_type": "user", "billable_id": strconv.FormatInt(user.ID, 10)},
			}},
			"payment": map[string]any{"entity": map[string]any{
				"id":       "pay_9",
				"amount":   49900,
				"currency": "INR",
				"notes":    []any{},
			}},
		},
	}).AssertOK()

	dispatched.AssertDispatched(func(e billing.PaymentSucceeded) bool {
		return e.Payment.ID == "pay_9" && e.BillableID == strconv.FormatInt(user.ID, 10)
	})
}
