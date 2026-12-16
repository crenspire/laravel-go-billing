package billing_test

import (
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/laraveltest"

	"github.com/crenspire/laravel-go-billing"
)

func TestTheCurrencyDefaultsByProvider(t *testing.T) {
	client := newApp(t)
	if got := billing.From(client.Context()).Config().Currency; got != "usd" {
		t.Fatalf("got %q, want usd for stripe", got)
	}

	client = newRazorpayApp(t)
	if got := billing.From(client.Context()).Config().Currency; got != "inr" {
		t.Fatalf("got %q, want inr for razorpay", got)
	}

	client = newApp(t, laraveltest.Env(map[string]string{"BILLING_CURRENCY": "EUR"}))
	if got := billing.From(client.Context()).Config().Currency; got != "eur" {
		t.Fatalf("got %q, want eur", got)
	}
}

func TestInvalidSettingsStopTheApplication(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"provider": {map[string]string{"BILLING_PROVIDER": "paypal"}, "BILLING_PROVIDER"},
		"key type": {map[string]string{"BILLING_KEY_TYPE": "bigint"}, "BILLING_KEY_TYPE"},
		"currency": {map[string]string{"BILLING_CURRENCY": "dollars"}, "BILLING_CURRENCY"},
		"secret":   {map[string]string{"STRIPE_SECRET": "pk_test_123"}, "publishable"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := laravel.New(laravel.Options{
				Config:   laraveltest.Config(),
				Env:      config.NewEnv(c.env),
				Packages: []laravel.Package{billing.New()},
			})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error about %s", err, c.want)
			}
		})
	}
}

func TestAnApplicationCanChangeSettingsInCode(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{billing.New(func(cfg *billing.Config) {
			cfg.Provider = "nope"
		})},
	})
	if err == nil {
		t.Fatal("got no error for a provider set in code that doesn't exist")
	}
}

func TestSubscriptionStates(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	now := date.Now(ctx)
	future, past := now.Add(24*time.Hour), now.Add(-24*time.Hour)

	active := billing.Subscription{Status: billing.StatusActive}
	if !active.Valid(ctx) || !active.Active(ctx) || !active.Recurring(ctx) || active.Canceled() {
		t.Fatalf("an active subscription should be valid, active, recurring, and not cancelled")
	}

	trial := billing.Subscription{Status: billing.StatusTrialing, TrialEndsAt: &future}
	if !trial.OnTrial(ctx) || !trial.Valid(ctx) || trial.Recurring(ctx) {
		t.Fatalf("a subscription on its trial should be valid and not recurring")
	}

	grace := billing.Subscription{Status: billing.StatusActive, EndsAt: &future}
	if !grace.OnGracePeriod(ctx) || !grace.Valid(ctx) || !grace.Canceled() || grace.Ended(ctx) {
		t.Fatalf("a cancelled subscription on its grace period should be valid")
	}

	ended := billing.Subscription{Status: billing.StatusCanceled, EndsAt: &past}
	if ended.Valid(ctx) || !ended.Ended(ctx) {
		t.Fatalf("an ended subscription shouldn't be valid")
	}

	pastDue := billing.Subscription{Status: billing.StatusPastDue}
	if pastDue.Valid(ctx) || !pastDue.PastDue() {
		t.Fatalf("a past due subscription shouldn't be valid")
	}

	incomplete := billing.Subscription{Status: billing.StatusIncomplete}
	if incomplete.Valid(ctx) {
		t.Fatalf("an incomplete subscription shouldn't be valid")
	}

	expired := billing.Subscription{Status: billing.StatusActive, TrialEndsAt: &past}
	if !expired.HasExpiredTrial(ctx) || expired.OnTrial(ctx) {
		t.Fatalf("a subscription whose trial ended should have an expired trial")
	}
}

func TestSubscribedChecksTheTypeAndPlans(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")

	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)

	insertSubscription(t, ctx, user, billing.ProviderStripe, "sub_1")

	subscribed, err = billing.Subscribed(ctx, &user, "")
	check(t, subscribed, err, true)
	subscribed, err = billing.Subscribed(ctx, &user, "default", "price_monthly", "price_yearly")
	check(t, subscribed, err, true)
	subscribed, err = billing.Subscribed(ctx, &user, "default", "price_pro")
	check(t, subscribed, err, false)
	subscribed, err = billing.Subscribed(ctx, &user, "swimming")
	check(t, subscribed, err, false)

	other := createUser(t, ctx, "abigail")
	subscribed, err = billing.Subscribed(ctx, &other, "default")
	check(t, subscribed, err, false)

	_, err = billing.FindSubscription(ctx, &other, "default")
	if _, ok := err.(*billing.NoSubscriptionError); !ok {
		t.Fatalf("got %v, want a *billing.NoSubscriptionError", err)
	}
}

func TestOnTrialAndOnGracePeriod(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")
	future := date.Now(ctx).Add(72 * time.Hour)
	insertSubscription(t, ctx, user, billing.ProviderStripe, "sub_1", func(values db.Values) {
		values["status"] = billing.StatusTrialing
		values["trial_ends_at"] = future
		values["ends_at"] = future
	})

	onTrial, err := billing.OnTrial(ctx, &user, "default")
	check(t, onTrial, err, true)
	onGrace, err := billing.OnGracePeriod(ctx, &user, "default")
	check(t, onGrace, err, true)

	client.Travel(96 * time.Hour)
	ctx = client.Context()
	onTrial, err = billing.OnTrial(ctx, &user, "default")
	check(t, onTrial, err, false)
	subscribed, err := billing.Subscribed(ctx, &user, "default")
	check(t, subscribed, err, false)
}

func TestTheMiddlewareRequiresASubscription(t *testing.T) {
	client := newApp(t)
	ctx := client.Context()
	user := createUser(t, ctx, "taylor")

	client.Get("/dashboard").AssertUnauthorized()
	client.ActingAs(&user).Get("/dashboard").AssertRedirect("/pricing")
	client.ActingAs(&user).GetJSON("/dashboard").AssertPaymentRequired()

	insertSubscription(t, ctx, user, billing.ProviderStripe, "sub_1")

	client.ActingAs(&user).Get("/dashboard").AssertOK()
	client.ActingAs(&user).Get("/pro").AssertPaymentRequired()
}
