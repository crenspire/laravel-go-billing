package billing_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/web"
	"go.laravel.com/webtest"

	"github.com/crenspire/laravel-go-billing"
)

const (
	stripeSecret          = "sk_test_123"
	stripeWebhookSecret   = "whsec_test_123"
	razorpayKeyID         = "rzp_test_key"
	razorpayKeySecret     = "rzp_test_secret"
	razorpayWebhookSecret = "rzp_webhook_secret"
)

// User is the test application's billable user model.
type User struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AuthIdentifier implements auth.Authenticatable, which ActingAs requires.
func (u User) AuthIdentifier() string { return strconv.FormatInt(u.ID, 10) }

// AuthPassword implements auth.Authenticatable. Test users have no password.
func (u User) AuthPassword() string { return "" }

// AuthRememberToken implements auth.Authenticatable.
func (u User) AuthRememberToken() string { return "" }

// BillingEmail gives new customers the user's email.
func (u User) BillingEmail() string { return u.Email }

// BillingName gives new customers the user's name.
func (u User) BillingName() string { return u.Name }

func createUsersTable(ctx context.Context) error {
	return schema.Create(ctx, "users", func(table *schema.Blueprint) {
		table.ID()
		table.String("name")
		table.String("email")
		table.Timestamps()
	})
}

func testEnv(provider string) map[string]string {
	return map[string]string{
		"DATABASE_URL":            "sqlite::memory:",
		"BILLING_PROVIDER":        provider,
		"STRIPE_SECRET":           stripeSecret,
		"STRIPE_WEBHOOK_SECRET":   stripeWebhookSecret,
		"RAZORPAY_KEY_ID":         razorpayKeyID,
		"RAZORPAY_KEY_SECRET":     razorpayKeySecret,
		"RAZORPAY_WEBHOOK_SECRET": razorpayWebhookSecret,
	}
}

func newApp(t testing.TB, with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	with = append([]laraveltest.Option{
		laraveltest.Env(testEnv(billing.ProviderStripe)),
		laraveltest.RefreshDatabase,
	}, with...)

	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{billing.New()},
		Migrations: []db.Migration{
			{Name: "0001_01_01_000000_create_users_table", Run: createUsersTable},
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				ok := func(r *web.Request) *web.Response { return web.Text("ok") }

				route.Get("/dashboard", ok).
					Middleware(billing.RequireSubscription[User]{RedirectTo: "/pricing"})
				route.Get("/pro", ok).
					Middleware(billing.RequireSubscription[User]{Plans: []string{"price_pro"}})
			},
		},
	}, with...)
}

// newRazorpayApp is newApp with Razorpay as the provider.
func newRazorpayApp(t testing.TB) *laraveltest.Client {
	t.Helper()

	return newApp(t, laraveltest.Env(testEnv(billing.ProviderRazorpay)))
}

func createUser(t testing.TB, ctx context.Context, name string) User {
	t.Helper()

	user := User{Name: name, Email: name + "@example.com"}
	must(t, model.Create(ctx, &user))

	return user
}

// insertSubscription stores a subscription for user directly, as a webhook
// would have.
func insertSubscription(t testing.TB, ctx context.Context, user User, provider, id string, change ...func(values db.Values)) {
	t.Helper()

	now := date.Now(ctx)
	values := db.Values{
		"billable_type":            "user",
		"billable_id":              user.ID,
		"provider":                 provider,
		"type":                     billing.DefaultType,
		"provider_subscription_id": id,
		"provider_plan_id":         "price_monthly",
		"status":                   billing.StatusActive,
		"quantity":                 1,
		"trial_ends_at":            nil,
		"ends_at":                  nil,
		"created_at":               now,
		"updated_at":               now,
	}
	for _, c := range change {
		c(values)
	}
	must(t, db.Table("billing_subscriptions").Insert(ctx, values))
}

// insertCustomer stores a customer for user directly.
func insertCustomer(t testing.TB, ctx context.Context, user User, provider, id string) {
	t.Helper()

	now := date.Now(ctx)
	must(t, db.Table("billing_customers").Insert(ctx, db.Values{
		"billable_type":        "user",
		"billable_id":          user.ID,
		"provider":             provider,
		"provider_customer_id": id,
		"email":                user.Email,
		"created_at":           now,
		"updated_at":           now,
	}))
}

// stripeSubscription is a Stripe subscription object as the API returns
// it, changed by extra.
func stripeSubscription(id, status, price string, periodEnd time.Time, extra map[string]any) map[string]any {
	sub := map[string]any{
		"id":                   id,
		"object":               "subscription",
		"customer":             "cus_123",
		"status":               status,
		"cancel_at_period_end": false,
		"cancel_at":            nil,
		"canceled_at":          nil,
		"ended_at":             nil,
		"trial_end":            nil,
		"metadata":             map[string]string{},
		"items": map[string]any{
			"object": "list",
			"data": []any{map[string]any{
				"id":                 "si_123",
				"quantity":           1,
				"current_period_end": periodEnd.Unix(),
				"price":              map[string]any{"id": price},
			}},
		},
	}
	maps.Copy(sub, extra)

	return sub
}

// razorpaySubscription is a Razorpay subscription entity, changed by
// extra.
func razorpaySubscription(id, status string, extra map[string]any) map[string]any {
	sub := map[string]any{
		"id":          id,
		"entity":      "subscription",
		"plan_id":     "plan_monthly",
		"customer_id": nil,
		"status":      status,
		"quantity":    1,
		"start_at":    nil,
		"current_end": nil,
		"ended_at":    nil,
		"end_at":      nil,
		"short_url":   "https://rzp.io/i/" + id,
		"notes":       []any{},
	}
	maps.Copy(sub, extra)

	return sub
}

func encode(t testing.TB, value any) []byte {
	t.Helper()

	body, err := json.Marshal(value)
	must(t, err)

	return body
}

// postStripeWebhook posts event to the Stripe webhook route, signed now.
func postStripeWebhook(t testing.TB, client *laraveltest.Client, event map[string]any) *webtest.Response {
	t.Helper()

	body := encode(t, event)
	timestamp := date.Now(client.Context()).Unix()
	signature := fmt.Sprintf("t=%d,v1=%s", timestamp, billing.StripeSignature(stripeWebhookSecret, timestamp, body))

	return client.WithHeader("Stripe-Signature", signature).PostBody(billing.StripeWebhookPath, "application/json", body)
}

// postRazorpayWebhook posts event to the Razorpay webhook route, signed,
// with id as its X-Razorpay-Event-Id.
func postRazorpayWebhook(t testing.TB, client *laraveltest.Client, id string, event map[string]any) *webtest.Response {
	t.Helper()

	body := encode(t, event)

	return client.
		WithHeader("X-Razorpay-Signature", billing.RazorpaySignature(razorpayWebhookSecret, body)).
		WithHeader("X-Razorpay-Event-Id", id).
		PostBody(billing.RazorpayWebhookPath, "application/json", body)
}

func must(t testing.TB, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func check(t testing.TB, got bool, err error, want bool) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}
