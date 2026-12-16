package billing

import (
	"context"
	"slices"
	"time"

	"go.laravel.com/date"
)

// Customer is a billable model's customer at a provider, stored in the
// billing_customers table.
type Customer struct {
	ID int64 `json:"id"`
	// BillableType is the morph name of the billable model, such as user.
	BillableType string `json:"billable_type"`
	// BillableID is the billable model's key, as text.
	BillableID string `json:"billable_id"`
	// Provider is ProviderStripe or ProviderRazorpay.
	Provider string `json:"provider"`
	// ProviderCustomerID is the provider's ID, such as cus_... or cust_....
	ProviderCustomerID string    `json:"provider_customer_id"`
	Email              *string   `json:"email"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// TableName returns billing_customers.
func (Customer) TableName() string { return "billing_customers" }

// Subscription is a billable model's subscription, stored in the
// billing_subscriptions table and kept in step with the provider by its
// webhooks.
type Subscription struct {
	ID int64 `json:"id"`
	// BillableType is the morph name of the billable model, such as user.
	BillableType string `json:"billable_type"`
	// BillableID is the billable model's key, as text.
	BillableID string `json:"billable_id"`
	// Provider is ProviderStripe or ProviderRazorpay.
	Provider string `json:"provider"`
	// Type names the subscription among the billable's subscriptions, such
	// as default or swimming.
	Type string `json:"type"`
	// ProviderSubscriptionID is the provider's ID, such as sub_....
	ProviderSubscriptionID string `json:"provider_subscription_id"`
	// ProviderPlanID is the Stripe price ID or Razorpay plan ID.
	ProviderPlanID string `json:"provider_plan_id"`
	// Status is one of the Status constants.
	Status   string `json:"status"`
	Quantity int64  `json:"quantity"`
	// TrialEndsAt is when the trial ends, or nil without a trial.
	TrialEndsAt *time.Time `json:"trial_ends_at"`
	// EndsAt is when a cancelled subscription ends, or nil when it isn't
	// cancelled.
	EndsAt    *time.Time `json:"ends_at"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// TableName returns billing_subscriptions.
func (Subscription) TableName() string { return "billing_subscriptions" }

// inactive are the statuses in which a subscription doesn't count as active,
// as in Cashier (which also treats past_due as inactive by default).
var inactive = []string{StatusIncomplete, StatusIncompleteExpired, StatusPastDue, StatusUnpaid, StatusPaused, StatusCanceled}

// Valid reports whether the subscription gives access: it is active, on its
// trial, or cancelled but on its grace period.
func (s Subscription) Valid(ctx context.Context) bool {
	return s.Active(ctx) || s.OnTrial(ctx) || s.OnGracePeriod(ctx)
}

// Active reports whether the subscription is paid up and not ended. A
// cancelled subscription is active until its grace period ends.
func (s Subscription) Active(ctx context.Context) bool {
	return (s.EndsAt == nil || s.OnGracePeriod(ctx)) && !slices.Contains(inactive, s.Status)
}

// OnTrial reports whether the subscription's trial hasn't ended.
func (s Subscription) OnTrial(ctx context.Context) bool {
	return s.TrialEndsAt != nil && date.Now(ctx).Before(*s.TrialEndsAt)
}

// HasExpiredTrial reports whether the subscription had a trial that has
// ended.
func (s Subscription) HasExpiredTrial(ctx context.Context) bool {
	return s.TrialEndsAt != nil && !date.Now(ctx).Before(*s.TrialEndsAt)
}

// OnGracePeriod reports whether the subscription was cancelled but hasn't
// ended yet.
func (s Subscription) OnGracePeriod(ctx context.Context) bool {
	return s.EndsAt != nil && date.Now(ctx).Before(*s.EndsAt)
}

// Canceled reports whether the subscription was cancelled, whether or not
// it has ended.
func (s Subscription) Canceled() bool {
	return s.EndsAt != nil || s.Status == StatusCanceled
}

// Ended reports whether the subscription was cancelled and its grace period
// is over.
func (s Subscription) Ended(ctx context.Context) bool {
	return s.Canceled() && !s.OnGracePeriod(ctx)
}

// Recurring reports whether the subscription is neither on its trial nor
// cancelled.
func (s Subscription) Recurring(ctx context.Context) bool {
	return !s.OnTrial(ctx) && !s.Canceled()
}

// PastDue reports whether the subscription's latest payment failed.
func (s Subscription) PastDue() bool {
	return s.Status == StatusPastDue
}

// Incomplete reports whether the subscription's first payment hasn't gone
// through.
func (s Subscription) Incomplete() bool {
	return s.Status == StatusIncomplete
}

// HasPlan reports whether the subscription is on one of plans.
func (s Subscription) HasPlan(plans ...string) bool {
	return slices.Contains(plans, s.ProviderPlanID)
}
