// Package billing adds subscriptions and one-off payments to a Laravel Go
// application, in the spirit of Laravel Cashier, with Stripe and Razorpay as
// providers behind one provider-neutral API.
//
// Any model can be billable (usually your User). Send it to the provider's
// hosted checkout, then check its subscription anywhere:
//
//	checkout, err := billing.Checkout(r, &user, "price_monthly", billing.CheckoutOptions{
//		SuccessURL: "https://example.com/billing/done",
//		CancelURL:  "https://example.com/pricing",
//	})
//	return web.Redirect(checkout.URL)
//
//	subscribed, err := billing.Subscribed(ctx, &user, "default")
//
// The package registers a webhook route for each provider, which keeps the
// billing_subscriptions table in step with the provider and dispatches
// events such as [SubscriptionCreated] and [PaymentSucceeded].
//
// Install it by listing it in laravel.Options.Packages:
//
//	Packages: []laravel.Package{billing.New()},
package billing

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/crenspire/laravel-go-billing/migrations"
)

// Names of the providers, as BILLING_PROVIDER and the provider columns hold
// them.
const (
	// ProviderStripe is Stripe (stripe.com).
	ProviderStripe = "stripe"
	// ProviderRazorpay is Razorpay (razorpay.com).
	ProviderRazorpay = "razorpay"
)

// Key types for the billable_id columns. Pick the one that matches the
// primary key of your billable models.
const (
	// KeyInt stores billable keys in a big integer column, for int64 IDs.
	KeyInt = "int"
	// KeyUUID stores billable keys in a UUID column, for uuid.UUID IDs.
	KeyUUID = "uuid"
	// KeyString stores billable keys in a string column, for ULIDs and
	// other string IDs.
	KeyString = "string"
)

// Paths of the webhook routes. Point each provider's dashboard at your
// application's URL followed by the path.
const (
	// StripeWebhookPath receives Stripe's webhooks.
	StripeWebhookPath = "/billing/stripe/webhook"
	// RazorpayWebhookPath receives Razorpay's webhooks.
	RazorpayWebhookPath = "/billing/razorpay/webhook"
)

// DefaultType is the type (name) of a billable's subscription when you
// don't give one, as in Cashier.
const DefaultType = "default"

// Config is the package's settings.
type Config struct {
	// Provider is the provider new customers, checkouts and payments use:
	// ProviderStripe or ProviderRazorpay. BILLING_PROVIDER sets it, and it
	// is stripe unless set. Rows created with another provider keep using
	// the provider they were created with.
	Provider string
	// Currency is the lowercase ISO currency code of one-off charges, such
	// as usd or inr. BILLING_CURRENCY sets it. Unless set, it is inr when
	// Provider is razorpay and usd otherwise.
	Currency string
	// KeyType is the column type of billable_id in the package's tables:
	// KeyInt, KeyUUID, or KeyString. BILLING_KEY_TYPE sets it, and it is
	// KeyInt unless set. Changing it after the migrations have run needs a
	// migration of your own.
	KeyType string
	// Webhooks registers the webhook routes at StripeWebhookPath and
	// RazorpayWebhookPath. BILLING_WEBHOOKS sets it, and it is on unless
	// set.
	Webhooks bool

	// StripeKey is Stripe's publishable key (pk_...), for your own
	// front end; the package itself doesn't send it. STRIPE_KEY sets it.
	StripeKey string
	// StripeSecret is Stripe's secret key (sk_... or rk_...). STRIPE_SECRET
	// sets it.
	StripeSecret string
	// StripeWebhookSecret is the signing secret (whsec_...) of your Stripe
	// webhook endpoint. STRIPE_WEBHOOK_SECRET sets it.
	StripeWebhookSecret string
	// StripeWebhookTolerance is how old a Stripe webhook's signed timestamp
	// may be. STRIPE_WEBHOOK_TOLERANCE sets it in seconds, and it is 300
	// unless set.
	StripeWebhookTolerance time.Duration
	// StripeAPIVersion pins the Stripe-Version header, such as
	// 2025-03-31.basil. STRIPE_API_VERSION sets it. Unless set, requests use
	// your Stripe account's default API version.
	StripeAPIVersion string
	// StripeBaseURL is Stripe's API URL. It is https://api.stripe.com/v1.
	StripeBaseURL string

	// RazorpayKeyID is Razorpay's key ID (rzp_live_... or rzp_test_...).
	// RAZORPAY_KEY_ID sets it.
	RazorpayKeyID string
	// RazorpayKeySecret is Razorpay's key secret. RAZORPAY_KEY_SECRET sets
	// it.
	RazorpayKeySecret string
	// RazorpayWebhookSecret is the secret you entered for your Razorpay
	// webhook. RAZORPAY_WEBHOOK_SECRET sets it.
	RazorpayWebhookSecret string
	// RazorpayTotalCount is how many billing cycles a new Razorpay
	// subscription runs for when the checkout doesn't say (Razorpay
	// requires a total_count). RAZORPAY_TOTAL_COUNT sets it, and it is 120
	// unless set.
	RazorpayTotalCount int
	// RazorpayBaseURL is Razorpay's API URL. It is
	// https://api.razorpay.com/v1.
	RazorpayBaseURL string
}

// Billing is the package. Install it with laravel.Options.Packages.
type Billing struct {
	configure []func(cfg *Config)
	cfg       Config
	providers map[string]Provider
}

// New returns the package. Each configure function changes the settings that
// the package read from the environment:
//
//	billing.New(func(cfg *billing.Config) {
//		cfg.KeyType = billing.KeyUUID
//	})
func New(configure ...func(cfg *Config)) *Billing {
	return &Billing{configure: configure}
}

var currencyCode = regexp.MustCompile(`^[a-z]{3}$`)

// Register installs the package in an application.
func (b *Billing) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := Config{
		Provider:               env.String("BILLING_PROVIDER", ProviderStripe),
		Currency:               env.String("BILLING_CURRENCY", ""),
		KeyType:                env.String("BILLING_KEY_TYPE", KeyInt),
		Webhooks:               env.Bool("BILLING_WEBHOOKS", true),
		StripeKey:              env.String("STRIPE_KEY", ""),
		StripeSecret:           env.String("STRIPE_SECRET", ""),
		StripeWebhookSecret:    env.String("STRIPE_WEBHOOK_SECRET", ""),
		StripeWebhookTolerance: time.Duration(env.Int("STRIPE_WEBHOOK_TOLERANCE", 300)) * time.Second,
		StripeAPIVersion:       env.String("STRIPE_API_VERSION", ""),
		StripeBaseURL:          "https://api.stripe.com/v1",
		RazorpayKeyID:          env.String("RAZORPAY_KEY_ID", ""),
		RazorpayKeySecret:      env.String("RAZORPAY_KEY_SECRET", ""),
		RazorpayWebhookSecret:  env.String("RAZORPAY_WEBHOOK_SECRET", ""),
		RazorpayTotalCount:     env.Int("RAZORPAY_TOTAL_COUNT", 120),
		RazorpayBaseURL:        "https://api.razorpay.com/v1",
	}
	for _, change := range b.configure {
		change(&cfg)
	}

	cfg.Provider = strings.ToLower(strings.TrimSpace(cfg.Provider))
	if cfg.Provider != ProviderStripe && cfg.Provider != ProviderRazorpay {
		return fmt.Errorf("billing: the provider %q isn't stripe or razorpay: set BILLING_PROVIDER to one of them", cfg.Provider)
	}
	if cfg.Currency == "" {
		cfg.Currency = "usd"
		if cfg.Provider == ProviderRazorpay {
			cfg.Currency = "inr"
		}
	}
	cfg.Currency = strings.ToLower(strings.TrimSpace(cfg.Currency))
	if !currencyCode.MatchString(cfg.Currency) {
		return fmt.Errorf("billing: the currency %q isn't a three-letter ISO code: set BILLING_CURRENCY to one, such as usd or inr", cfg.Currency)
	}
	if !slices.Contains([]string{KeyInt, KeyUUID, KeyString}, cfg.KeyType) {
		return fmt.Errorf("billing: the key type %q isn't one of int, uuid, or string: set BILLING_KEY_TYPE to the type of your billable models' IDs", cfg.KeyType)
	}
	if strings.HasPrefix(cfg.StripeSecret, "pk_") {
		return fmt.Errorf("billing: STRIPE_SECRET holds a publishable key (pk_...): set it to your secret key (sk_...) and STRIPE_KEY to the publishable one")
	}
	if cfg.StripeWebhookTolerance <= 0 {
		return fmt.Errorf("billing: STRIPE_WEBHOOK_TOLERANCE must be a positive number of seconds")
	}
	if cfg.RazorpayTotalCount <= 0 {
		return fmt.Errorf("billing: RAZORPAY_TOTAL_COUNT must be a positive number of billing cycles")
	}

	b.cfg = cfg
	b.providers = map[string]Provider{
		ProviderStripe:   newStripe(cfg),
		ProviderRazorpay: newRazorpay(cfg),
	}

	app.Services(b)
	app.Migrations(migrations.For(cfg.KeyType)...)
	if cfg.Webhooks {
		app.Bare(func(route *routing.Router, _ *config.Config) {
			// Provider events can hold more fields than a form may send.
			hooks := route.Limits(web.Limits{Fields: web.NoLimit})
			hooks.Post(StripeWebhookPath, b.webhookHandler(ProviderStripe)).Name("billing.stripe.webhook")
			hooks.Post(RazorpayWebhookPath, b.webhookHandler(ProviderRazorpay)).Name("billing.razorpay.webhook")
		})
	}

	return nil
}

// Config returns the settings the package registered with.
func (b *Billing) Config() Config {
	return b.cfg
}

// Provider returns the provider named name (ProviderStripe or
// ProviderRazorpay), or the default provider when name is empty.
func (b *Billing) Provider(name string) (Provider, error) {
	if name == "" {
		name = b.cfg.Provider
	}
	p, ok := b.providers[name]
	if !ok {
		return nil, &UnknownProviderError{Provider: name}
	}

	return p, nil
}

// From returns the Billing that ctx's application installed. It panics if
// the application didn't list the package in laravel.Options.Packages.
func From(ctx context.Context) *Billing {
	return laravel.ServicesOf[*Billing](ctx)
}
