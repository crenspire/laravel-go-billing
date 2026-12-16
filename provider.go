package billing

import (
	"context"
	"net/http"
	"time"
)

// Statuses of a subscription, as the status column holds them. Each provider's
// own statuses are mapped onto these, and the provider's word is kept in
// [RemoteSubscription.ProviderStatus].
const (
	// StatusActive is a subscription that is paid up.
	StatusActive = "active"
	// StatusTrialing is a subscription in its trial.
	StatusTrialing = "trialing"
	// StatusPastDue is a subscription whose latest payment failed and is
	// being retried.
	StatusPastDue = "past_due"
	// StatusUnpaid is a subscription whose payments failed for good, or
	// that the provider halted.
	StatusUnpaid = "unpaid"
	// StatusIncomplete is a subscription whose first payment (or mandate)
	// hasn't gone through yet.
	StatusIncomplete = "incomplete"
	// StatusIncompleteExpired is a subscription whose first payment never
	// went through.
	StatusIncompleteExpired = "incomplete_expired"
	// StatusPaused is a paused subscription.
	StatusPaused = "paused"
	// StatusCanceled is a subscription that has ended.
	StatusCanceled = "canceled"
)

// Provider is a payment provider's API, as the package uses it. The package
// ships a Stripe and a Razorpay provider; get one with [Billing.Provider].
// Methods a provider doesn't support return an [*UnsupportedError].
type Provider interface {
	// Name returns the provider's name, such as ProviderStripe.
	Name() string
	// CreateCustomer creates a customer and returns its ID at the
	// provider.
	CreateCustomer(ctx context.Context, params CustomerParams) (string, error)
	// SubscriptionCheckout starts a hosted checkout for a subscription.
	// Razorpay creates the subscription at once and returns it in
	// [CheckoutSession.Subscription]; Stripe creates it when the customer
	// pays.
	SubscriptionCheckout(ctx context.Context, params SubscriptionCheckoutParams) (CheckoutSession, error)
	// PaymentCheckout starts a hosted checkout for a one-off payment.
	PaymentCheckout(ctx context.Context, params PaymentCheckoutParams) (CheckoutSession, error)
	// PortalURL returns the URL of the provider's customer portal.
	PortalURL(ctx context.Context, customerID, returnURL string) (string, error)
	// Subscription fetches a subscription.
	Subscription(ctx context.Context, id string) (RemoteSubscription, error)
	// CancelAtPeriodEnd cancels a subscription at the end of its billing
	// period.
	CancelAtPeriodEnd(ctx context.Context, id string) (RemoteSubscription, error)
	// CancelNow cancels a subscription at once.
	CancelNow(ctx context.Context, id string) (RemoteSubscription, error)
	// Resume undoes a cancellation at the end of the billing period.
	Resume(ctx context.Context, id string) (RemoteSubscription, error)
	// Swap moves a subscription to another plan or price.
	Swap(ctx context.Context, id, plan string, options SwapOptions) (RemoteSubscription, error)
	// VerifyWebhook checks a webhook's signature against its raw body.
	VerifyWebhook(ctx context.Context, header http.Header, body []byte) error
	// ParseWebhook reads a verified webhook's body.
	ParseWebhook(ctx context.Context, header http.Header, body []byte) (WebhookEvent, error)
}

// CustomerParams are the details of a new customer.
type CustomerParams struct {
	Email string
	Name  string
	// Metadata is stored with the customer (Stripe metadata, Razorpay
	// notes).
	Metadata map[string]string
}

// SubscriptionCheckoutParams describe a subscription checkout.
type SubscriptionCheckoutParams struct {
	// CustomerID is the provider's customer ID, if the billable has one.
	CustomerID string
	// Plan is a Stripe price ID (price_...) or a Razorpay plan ID
	// (plan_...).
	Plan     string
	Quantity int64
	// TrialDays starts the subscription with a trial of this many days.
	TrialDays int
	// TotalCount is how many cycles a Razorpay subscription runs for.
	TotalCount int
	SuccessURL string
	CancelURL  string
	// Metadata is stored with the subscription (Stripe metadata, Razorpay
	// notes). The package uses it to find the billable in webhooks.
	Metadata map[string]string
}

// PaymentCheckoutParams describe a one-off payment checkout.
type PaymentCheckoutParams struct {
	CustomerID string
	Email      string
	Name       string
	// Amount is in the currency's smallest unit (cents, paise).
	Amount int64
	// Currency is a lowercase ISO code.
	Currency    string
	Description string
	// Price is a Stripe price ID to charge instead of Amount.
	Price      string
	Quantity   int64
	SuccessURL string
	CancelURL  string
	Metadata   map[string]string
}

// SwapOptions change how a swap is made.
type SwapOptions struct {
	// NoProrate skips prorating the change (Stripe's
	// proration_behavior=none).
	NoProrate bool
}

// CheckoutSession is a hosted checkout to send the customer to.
type CheckoutSession struct {
	// ID is the provider's ID of the checkout (a Stripe Checkout Session,
	// Razorpay subscription, or Razorpay payment link).
	ID string
	// URL is where to redirect the customer.
	URL string
	// Subscription is the subscription that Razorpay created with the
	// checkout, or nil.
	Subscription *RemoteSubscription
}

// RemoteSubscription is a subscription as the provider reports it.
type RemoteSubscription struct {
	Provider   string
	ID         string
	CustomerID string
	// Plan is the Stripe price ID or Razorpay plan ID.
	Plan     string
	Quantity int64
	// Status is one of the Status constants.
	Status string
	// ProviderStatus is the status in the provider's own words.
	ProviderStatus string
	TrialEndsAt    *time.Time
	// EndsAt is when a cancelled subscription ends (or ended).
	EndsAt *time.Time
	// EndsAtUnknown reports that a nil EndsAt doesn't mean "not
	// cancelled", because the provider doesn't show a cancellation
	// scheduled for the end of the period (Razorpay). Syncing then keeps
	// the stored ends_at.
	EndsAtUnknown bool
	// ItemID is the Stripe subscription item that holds Plan.
	ItemID   string
	Metadata map[string]string
}

// Payment is a payment that a webhook reported.
type Payment struct {
	Provider       string
	ID             string
	CustomerID     string
	SubscriptionID string
	// Amount is in the currency's smallest unit.
	Amount   int64
	Currency string
	Metadata map[string]string
}

// WebhookEvent is a verified webhook, read into what the package acts on.
type WebhookEvent struct {
	Provider string
	// ID identifies the event, so a retried webhook is handled once.
	ID string
	// Type is the provider's event type, such as
	// customer.subscription.updated or subscription.charged.
	Type string
	// Subscription is the subscription the event carries, or nil.
	Subscription *RemoteSubscription
	// FetchSubscription names a subscription to fetch from the provider and
	// sync, such as the one a completed Stripe checkout created.
	FetchSubscription string
	// Payment is the payment the event reports, or nil.
	Payment *Payment
	// PaymentFailed reports whether Payment failed.
	PaymentFailed bool
	// Payload is the raw body.
	Payload []byte
}

func unixTime(seconds *int64) *time.Time {
	if seconds == nil || *seconds == 0 {
		return nil
	}
	t := time.Unix(*seconds, 0).UTC()

	return &t
}
