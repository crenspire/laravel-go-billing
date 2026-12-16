# Billing

<!-- crenspire:header -->
[![Go Reference](https://pkg.go.dev/badge/github.com/crenspire/laravel-go-billing.svg)](https://pkg.go.dev/github.com/crenspire/laravel-go-billing) ![Laravel Go 0.3](https://img.shields.io/badge/Laravel%20Go-0.3-ff2d20) ![Go 1.27+](https://img.shields.io/badge/go-1.27%2B-00add8) [![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Also available for Laravel Rust: [crenspire/laravel-rust-billing](https://github.com/crenspire/laravel-rust-billing).

<!-- crenspire:docs -->
**Documentation:** [crenspire.github.io/laravel-go-billing](https://crenspire.github.io/laravel-go-billing/)

Subscriptions and one-off payments for [Laravel Go](https://laravel.com/go), in the spirit of Laravel Cashier, with **Stripe** and **Razorpay** behind one provider-neutral API.

> [!NOTE]
> Laravel Go is in beta (0.x). This package targets `go.laravel.com` v0.3 and may need changes when the framework releases breaking changes.

> [!WARNING]
> The package calls Stripe's and Razorpay's REST APIs directly, without their SDKs, and several request and response fields were written from memory. **Check every field marked in [Provider fields to verify](#provider-fields-to-verify) against the providers' API references, in test mode, before you take real payments.**

- [Installation](#installation)
- [Configuration](#configuration)
- [Billable models](#billable-models)
- [Customers](#customers)
- [Subscribing](#subscribing)
- [Checking subscriptions](#checking-subscriptions)
- [Changing subscriptions](#changing-subscriptions)
- [The customer portal](#the-customer-portal)
- [One-off charges](#one-off-charges)
- [Webhooks](#webhooks)
- [Events](#events)
- [Middleware](#middleware)
- [Provider differences](#provider-differences)
- [Provider fields to verify](#provider-fields-to-verify)
- [Testing](#testing)
- [Roadmap](#roadmap)

## Installation

```shell
go get github.com/crenspire/laravel-go-billing
```

List the package in `bootstrap/app.go`:

```go
import "github.com/crenspire/laravel-go-billing"

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{billing.New()},
		// ...
	}
}
```

Then run your migrations. The package adds three tables: `billing_customers`, `billing_subscriptions`, and `billing_webhook_events`.

```shell
laravel migrate
```

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `BILLING_PROVIDER` | `stripe` | `stripe` or `razorpay`: the provider new customers, checkouts, and charges use. |
| `BILLING_CURRENCY` | `usd` (Stripe), `inr` (Razorpay) | Currency of one-off charges. |
| `BILLING_KEY_TYPE` | `int` | Column type of `billable_id`: `int`, `uuid`, or `string`. Set it before the first `migrate`. |
| `BILLING_WEBHOOKS` | `true` | Register the webhook routes. |
| `STRIPE_KEY` | none | Publishable key (`pk_...`), for your own front end. |
| `STRIPE_SECRET` | none | Secret key (`sk_...` or a restricted `rk_...`). |
| `STRIPE_WEBHOOK_SECRET` | none | The endpoint's signing secret (`whsec_...`). |
| `STRIPE_WEBHOOK_TOLERANCE` | `300` | Seconds a webhook's signed timestamp may be off. |
| `STRIPE_API_VERSION` | account default | Pins the `Stripe-Version` header, such as `2025-03-31.basil`. Recommended. |
| `RAZORPAY_KEY_ID` | none | Key ID (`rzp_test_...` or `rzp_live_...`). |
| `RAZORPAY_KEY_SECRET` | none | Key secret. |
| `RAZORPAY_WEBHOOK_SECRET` | none | The secret you entered for the webhook. |
| `RAZORPAY_TOTAL_COUNT` | `120` | Billing cycles of a new Razorpay subscription, when the checkout doesn't say. Razorpay requires one; check its limit for your plan's period. |

Missing keys don't stop the application from starting (so `laravel key:generate` works on a fresh clone). A call that needs a missing key returns a `*billing.NotConfiguredError` naming it. An unknown provider, key type, or currency, or a publishable key in `STRIPE_SECRET`, stops the application at startup.

You may also change settings in code:

```go
billing.New(func(cfg *billing.Config) {
	cfg.KeyType = billing.KeyUUID
})
```

## Billable models

Any model can be billable: the package stores its morph name (`model.MorphName`) and key in `billable_type` and `billable_id`, so there's nothing to embed. To fill in new customers' details, give the model either or both of these methods:

```go
func (u User) BillingEmail() string { return u.Email }
func (u User) BillingName() string  { return u.Name }
```

## Customers

```go
customer, err := billing.CreateCustomer(ctx, &user, billing.CustomerOptions{})
customer, err := billing.CustomerOf(ctx, &user) // *billing.NoCustomerError if none
```

`CreateCustomer` returns the existing customer when there is one. Checkouts and charges on Stripe create the customer for you.

## Subscribing

Send the user to the provider's hosted checkout for a plan: a Stripe **price ID** (`price_...`) or a Razorpay **plan ID** (`plan_...`).

```go
func Subscribe(r *web.Request) *web.Response {
	user := auth.User[models.User](r)

	checkout, err := billing.Checkout(r, user, "price_monthly", billing.CheckoutOptions{
		TrialDays:  14,
		SuccessURL: urls.To(r, "/billing/done"),
		CancelURL:  urls.To(r, "/pricing"),
	})
	if err != nil {
		return web.Fail(err)
	}

	return web.Redirect(checkout.URL)
}
```

`CheckoutOptions` also take a `Type` (default `"default"`, for apps with several subscriptions), `Quantity`, `TotalCount` (Razorpay cycles), and `Metadata`.

With **Stripe**, the subscription is stored when its webhook arrives. If you'd rather not wait on the success page, pass `{CHECKOUT_SESSION_ID}` in your success URL, read the session's subscription yourself, and call `billing.From(r).SyncSubscription(r, billing.ProviderStripe, "sub_...")`.

With **Razorpay**, the checkout creates the subscription at once, so it is stored right away with the status `incomplete` until the customer authorizes it on the `short_url` page and the `subscription.activated` webhook arrives.

## Checking subscriptions

```go
subscribed, err := billing.Subscribed(ctx, &user, "default")
pro, err := billing.Subscribed(ctx, &user, "default", "price_pro_monthly", "price_pro_yearly")

onTrial, err := billing.OnTrial(ctx, &user, "default")
onGrace, err := billing.OnGracePeriod(ctx, &user, "default")

sub, err := billing.FindSubscription(ctx, &user, "default") // *billing.NoSubscriptionError if none
sub.Valid(ctx)        // active, on trial, or on grace period
sub.Active(ctx)       // paid up (past_due, incomplete, unpaid, paused count as not active)
sub.OnTrial(ctx)
sub.OnGracePeriod(ctx)
sub.Canceled()
sub.Ended(ctx)
sub.Recurring(ctx)
sub.HasPlan("price_pro_monthly")
```

Statuses are provider-neutral: `active`, `trialing`, `past_due`, `unpaid`, `incomplete`, `incomplete_expired`, `paused`, and `canceled`. Razorpay's are mapped: `created` → `incomplete`, `authenticated` → `trialing` (when its `start_at` is ahead) or `incomplete`, `pending` → `past_due`, `halted` → `unpaid`, `cancelled`/`completed` → `canceled`, `expired` → `incomplete_expired`.

## Changing subscriptions

```go
sub, err := billing.Cancel(ctx, &user, "default")    // at the end of the period (or trial)
sub, err := billing.Resume(ctx, &user, "default")    // while on the grace period; Stripe only
sub, err := billing.CancelNow(ctx, &user, "default")
sub, err := billing.Swap(ctx, &user, "default", "price_yearly", billing.SwapOptions{}) // Stripe only
```

`Swap` prorates unless you pass `billing.SwapOptions{NoProrate: true}`.

## The customer portal

Stripe's billing portal lets customers manage payment methods, invoices, and subscriptions:

```go
portal, err := billing.PortalURL(r, user, urls.To(r, "/account"))
return web.Redirect(portal)
```

Razorpay has no portal, so `PortalURL` returns a `*billing.UnsupportedError` (`501`).

## One-off charges

```go
checkout, err := billing.Charge(r, user, billing.ChargeOptions{
	Amount:      49900, // smallest unit: cents or paise
	Description: "Panel design review",
	SuccessURL:  urls.To(r, "/thanks"),
	CancelURL:   urls.To(r, "/cart"),
})
return web.Redirect(checkout.URL)
```

Stripe uses a Checkout Session in `payment` mode (or `Price` for a Stripe price ID), and Razorpay a payment link. Listen for `billing.PaymentSucceeded` to fulfil the order; put your order ID in `Metadata` to find it there.

## Webhooks

The package registers two bare routes (no session, no CSRF):

| Provider | Path | Events to enable |
| --- | --- | --- |
| Stripe | `POST /billing/stripe/webhook` | `customer.subscription.created`, `.updated`, `.deleted`, `checkout.session.completed`, `checkout.session.async_payment_succeeded`, `checkout.session.async_payment_failed`, `invoice.payment_succeeded`, `invoice.payment_failed` |
| Razorpay | `POST /billing/razorpay/webhook` | `subscription.*`, `payment_link.paid`, `payment.failed` |

Each webhook's signature is verified against the raw body (Stripe's `Stripe-Signature`, Razorpay's `X-Razorpay-Signature`). Its ID (Stripe's event ID, Razorpay's `X-Razorpay-Event-Id` header, or a hash of the body) is recorded in `billing_webhook_events`, so a retried webhook is handled once. Everything a webhook does runs in one transaction: if it fails, the webhook answers with an error and the provider retries it.

Subscriptions that the package can't tie to a billable (for example, ones created in the provider's dashboard for customers the package doesn't know) are skipped with an info log line. Webhooks are handled synchronously; providers retry failures.

## Events

| Event | When |
| --- | --- |
| `billing.SubscriptionCreated` | A subscription row is added. It may be `incomplete`: check `Subscription.Valid`. |
| `billing.SubscriptionUpdated` | Status, plan, quantity, trial, or end changed (with `Previous`). |
| `billing.SubscriptionCancelled` | A subscription is cancelled, now or at the end of its period. |
| `billing.PaymentSucceeded` | A renewal or one-off charge succeeded, with `BillableType`/`BillableID` when known. |
| `billing.PaymentFailed` | A payment failed. |
| `billing.WebhookHandled` | Every verified webhook, after the package handled it, with the raw `Payload`, so you can handle other events. |

```go
var All = []laravel.Listener{
	laravel.Listen(func(ctx context.Context, e billing.PaymentSucceeded) error {
		// Fulfil the order in e.Payment.Metadata["order_id"]...
		return nil
	}),
}
```

Webhook events dispatch inside the webhook's transaction, so listeners run after it commits.

## Middleware

```go
route.Middleware(billing.RequireSubscription[models.User]{RedirectTo: "/pricing"}).Group(func(route *routing.Router) {
	route.Get("/dashboard", dashboard.Show)
})

route.Get("/reports", reports.Index).
	Middleware(billing.RequireSubscription[models.User]{Plans: []string{"price_pro"}})
```

Guests get a `401`. Users without a valid subscription are redirected to `RedirectTo`, or get `402 Payment Required` when it's empty or the request expects JSON. Add it after the application's `auth.Session` middleware.

## Provider differences

| | Stripe | Razorpay |
| --- | --- | --- |
| Checkout | Checkout Session; subscription stored by webhook | Subscription created at once; `short_url` page; stored as `incomplete` |
| Trials | `trial_period_days` | `start_at` in the future |
| Cancel at period end | `cancel_at_period_end=true` | `cancel_at_cycle_end=1` |
| Resume | yes | no (`UnsupportedError`) |
| Swap | yes (item price swap) | no (`UnsupportedError`) |
| Customer portal | yes | no (`UnsupportedError`) |
| One-off charge | Checkout Session, `mode=payment` | Payment link |

## Provider fields to verify

These were written from memory, not from the providers' current references. Verify each before production.

**Stripe** (form-encoded, `Authorization: Bearer <secret>`, base `https://api.stripe.com/v1`):

- `POST /customers`: `email`, `name`, `metadata[...]`.
- `POST /checkout/sessions`: `mode`, `customer`, `customer_email`, `line_items[0][price]`, `line_items[0][quantity]`, `line_items[0][price_data][currency|unit_amount|product_data][name]]`, `success_url`, `cancel_url`, `subscription_data[trial_period_days]`, `subscription_data[metadata][...]`, `payment_intent_data[metadata][...]`. Response `id`, `url`.
- `POST /billing_portal/sessions`: `customer`, `return_url`; response `url`. The portal must be configured in the dashboard.
- Subscription object: `status`, `customer`, `cancel_at_period_end`, `cancel_at`, `canceled_at`, `ended_at`, `trial_end`, `metadata`, `items.data[].id|quantity|price.id`, and **`current_period_end`, which newer API versions (2025-03-31.basil and later) moved from the subscription to `items.data[]`**; the package reads both. Pin `STRIPE_API_VERSION`.
- `POST /subscriptions/{id}` with `cancel_at_period_end`, and with `items[0][id]`, `items[0][price]`, `items[0][quantity]`, `proration_behavior` (`create_prorations`/`none`); `DELETE /subscriptions/{id}`.
- Webhooks: `Stripe-Signature: t=...,v1=...`, HMAC-SHA256 of `"{t}.{body}"` with the whole `whsec_...` string as the key. Checkout Session fields `mode`, `subscription`, `payment_intent`, `payment_status`, `amount_total`, `currency`, `metadata`. Invoice fields `customer`, `amount_paid`, `amount_due`, `currency`, and `subscription`, **which newer API versions moved to `parent.subscription_details.subscription`**; the package reads both.

**Razorpay** (JSON, HTTP basic auth `key_id:key_secret`, base `https://api.razorpay.com/v1`):

- `POST /customers`: `name`, `email`, `fail_existing: "0"`, `notes`. Check whether `name` or `contact` is required.
- `POST /subscriptions`: `plan_id`, `total_count` (required), `quantity`, `customer_notify`, `start_at`, `notes`. Response `id`, `status`, `short_url`. The package doesn't send `customer_id` (unsure it's accepted); the customer is learned from webhooks.
- Subscription entity: `status` values, `customer_id`, `current_end`, `start_at`, `ended_at`, `end_at`, `quantity`, `notes` (**sent as `[]` when empty**; the package accepts both).
- `POST /subscriptions/{id}/cancel` with `cancel_at_cycle_end` as `1`/`0` (check whether a boolean is expected), and **whether the entity shows a scheduled cancellation**: the package assumes it doesn't and keeps its stored `ends_at`.
- `POST /payment_links`: `amount` (paise), `currency` (uppercase), `description`, `customer{name,email}`, `callback_url`, `callback_method: "get"`, `notes`. Response `id`, `short_url`.
- Webhooks: `X-Razorpay-Signature` (hex HMAC-SHA256 of the raw body), **`X-Razorpay-Event-Id` header** for idempotency (the package falls back to a hash of the body), payload shape `{"event", "payload": {"subscription": {"entity"}, "payment": {"entity"}, "payment_link": {"entity"}}}`, and payment fields `id`, `amount`, `currency`, `customer_id`, `notes`.
- Error body `{"error": {"code", "description"}}`.

## Testing

Fake the providers with `httpclienttest`, which intercepts the package's requests:

```go
client := tests.New(t)
httpclienttest.New(client).
	Respond("api.stripe.com/v1/customers", httpclienttest.JSON(map[string]any{"id": "cus_123"})).
	Respond("api.stripe.com/v1/checkout/sessions", httpclienttest.JSON(map[string]any{"id": "cs_1", "url": "https://checkout.stripe.com/c/pay/cs_1"})).
	PreventStrayRequests()
```

To post a signed webhook, sign the body with `billing.StripeSignature(secret, timestamp, body)` or `billing.RazorpaySignature(secret, body)`. The package's own tests show complete examples. Run them with:

```shell
go mod tidy
go test ./...
```

## Roadmap

- Razorpay plan swaps (`PATCH /subscriptions/{id}`) and pause/resume, once verified.
- Stripe quantities (`IncrementQuantity`), coupons and promotion codes, invoices list and PDFs.
- Queued webhook processing, and a `billing:sync` command.
- Multiple items per subscription (metered prices).

## More packages

This package is one of crenspire's community packages for Laravel Go. See them all at [github.com/crenspire](https://github.com/crenspire).

## License

MIT. See [LICENSE](LICENSE).
