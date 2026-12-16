package billing

// SubscriptionCreated is dispatched when a subscription row is added, by a
// webhook or (for Razorpay, whose checkout creates the subscription) by
// [Checkout]. The subscription may still be incomplete: check
// Subscription.Valid before giving access.
type SubscriptionCreated struct {
	Subscription Subscription
}

// SubscriptionUpdated is dispatched when a subscription's status, plan,
// quantity, trial, or end changes, other than by being cancelled.
type SubscriptionUpdated struct {
	Subscription Subscription
	// Previous is the subscription before the change.
	Previous Subscription
}

// SubscriptionCancelled is dispatched when a subscription is cancelled,
// either at the end of its period (Subscription.OnGracePeriod is then true)
// or at once.
type SubscriptionCancelled struct {
	Subscription Subscription
}

// PaymentSucceeded is dispatched when a webhook reports a successful payment:
// a renewal, or a one-off charge from [Charge].
type PaymentSucceeded struct {
	Payment Payment
	// BillableType and BillableID name the billable model that paid, when
	// the package could tell; they are empty otherwise.
	BillableType string
	BillableID   string
}

// PaymentFailed is dispatched when a webhook reports a failed payment.
type PaymentFailed struct {
	Payment      Payment
	BillableType string
	BillableID   string
}

// WebhookHandled is dispatched for every verified webhook after the package
// handled it, including events the package doesn't act on, so your listeners
// may handle those. Event.Payload holds the raw body.
type WebhookHandled struct {
	Event WebhookEvent
}
