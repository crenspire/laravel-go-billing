package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/httpclient"
)

// razorpayProvider calls Razorpay's REST API with JSON bodies and HTTP basic
// authentication (key ID and key secret). See the README for which fields to
// check against Razorpay's API reference.
type razorpayProvider struct {
	cfg Config
}

func newRazorpay(cfg Config) *razorpayProvider {
	return &razorpayProvider{cfg: cfg}
}

// Name returns razorpay.
func (p *razorpayProvider) Name() string { return ProviderRazorpay }

func (p *razorpayProvider) client() (*httpclient.Client, error) {
	switch {
	case p.cfg.RazorpayKeyID == "":
		return nil, &NotConfiguredError{Provider: ProviderRazorpay, Setting: "RAZORPAY_KEY_ID"}
	case p.cfg.RazorpayKeySecret == "":
		return nil, &NotConfiguredError{Provider: ProviderRazorpay, Setting: "RAZORPAY_KEY_SECRET"}
	}

	return httpclient.BaseURL(p.cfg.RazorpayBaseURL).
		BasicAuth(p.cfg.RazorpayKeyID, p.cfg.RazorpayKeySecret).
		AcceptJSON(), nil
}

// razorpayCall sends one request to Razorpay and decodes its JSON answer. id
// fills the {id} placeholder of path, and body (if not nil) is sent as JSON.
func razorpayCall[T any](ctx context.Context, p *razorpayProvider, method, path, id string, body any) (T, error) {
	var zero T
	c, err := p.client()
	if err != nil {
		return zero, err
	}
	if id != "" {
		c = c.URLParameters("id", id)
	}
	if body != nil {
		c = c.JSON(body)
	}
	res, err := c.Send(ctx, method, path)
	if err != nil || !res.Successful() {
		return zero, providerError(ProviderRazorpay, res, err)
	}

	return res.JSON[T]()
}

// razorpayNotes are Razorpay's notes, which it sends as an empty array when
// there are none and as an object otherwise.
type razorpayNotes map[string]string

// UnmarshalJSON accepts an object of strings or an (empty) array.
func (n *razorpayNotes) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		*n = nil
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal(trimmed, &values); err != nil {
		return err
	}
	*n = make(razorpayNotes, len(values))
	for key, value := range values {
		if s, ok := value.(string); ok {
			(*n)[key] = s
		} else if value != nil {
			encoded, _ := json.Marshal(value)
			(*n)[key] = string(encoded)
		}
	}

	return nil
}

// CreateCustomer creates a Razorpay customer (POST /v1/customers). With
// fail_existing "0", Razorpay returns the existing customer that has the same
// email and contact instead of failing.
func (p *razorpayProvider) CreateCustomer(ctx context.Context, params CustomerParams) (string, error) {
	body := map[string]any{"fail_existing": "0"}
	if params.Name != "" {
		body["name"] = params.Name
	}
	if params.Email != "" {
		body["email"] = params.Email
	}
	if len(params.Metadata) > 0 {
		body["notes"] = params.Metadata
	}

	customer, err := razorpayCall[struct {
		ID string `json:"id"`
	}](ctx, p, http.MethodPost, "/customers", "", body)

	return customer.ID, err
}

// razorpaySubscription is the part of Razorpay's subscription entity the
// package reads.
type razorpaySubscription struct {
	ID         string        `json:"id"`
	PlanID     string        `json:"plan_id"`
	CustomerID *string       `json:"customer_id"`
	Status     string        `json:"status"`
	Quantity   int64         `json:"quantity"`
	StartAt    *int64        `json:"start_at"`
	CurrentEnd *int64        `json:"current_end"`
	EndedAt    *int64        `json:"ended_at"`
	EndAt      *int64        `json:"end_at"`
	ShortURL   string        `json:"short_url"`
	Notes      razorpayNotes `json:"notes"`
}

func (sub razorpaySubscription) remote(now time.Time) RemoteSubscription {
	r := RemoteSubscription{
		Provider:       ProviderRazorpay,
		ID:             sub.ID,
		CustomerID:     deref(sub.CustomerID, ""),
		Plan:           sub.PlanID,
		Quantity:       max(sub.Quantity, 1),
		ProviderStatus: sub.Status,
		Metadata:       sub.Notes,
	}

	switch sub.Status {
	case "created":
		r.Status = StatusIncomplete
	case "authenticated":
		// The mandate is in place and the first charge waits for start_at,
		// which is how the package starts a trial.
		r.Status = StatusIncomplete
		if start := unixTime(sub.StartAt); start != nil && start.After(now) {
			r.Status, r.TrialEndsAt = StatusTrialing, start
		}
	case "active":
		r.Status = StatusActive
	case "pending":
		r.Status = StatusPastDue
	case "halted":
		r.Status = StatusUnpaid
	case "paused":
		r.Status = StatusPaused
	case "cancelled", "completed":
		r.Status = StatusCanceled
		r.EndsAt = unixTime(sub.EndedAt)
		if r.EndsAt == nil {
			r.EndsAt = unixTime(sub.EndAt)
		}
	case "expired":
		r.Status = StatusIncompleteExpired
		r.EndsAt = unixTime(sub.EndedAt)
	default:
		r.Status = sub.Status
	}
	// A cancellation at the end of the cycle doesn't show in a running
	// subscription's entity, so syncing it keeps the stored ends_at.
	r.EndsAtUnknown = r.EndsAt == nil

	return r
}

// SubscriptionCheckout creates a subscription (POST /v1/subscriptions) and
// returns its short_url, the hosted page where the customer authorizes it.
func (p *razorpayProvider) SubscriptionCheckout(ctx context.Context, params SubscriptionCheckoutParams) (CheckoutSession, error) {
	totalCount := params.TotalCount
	if totalCount <= 0 {
		totalCount = p.cfg.RazorpayTotalCount
	}
	body := map[string]any{
		"plan_id":         params.Plan,
		"total_count":     totalCount,
		"quantity":        max(params.Quantity, 1),
		"customer_notify": 1,
	}
	now := date.Now(ctx)
	if params.TrialDays > 0 {
		body["start_at"] = now.AddDate(0, 0, params.TrialDays).Unix()
	}
	if len(params.Metadata) > 0 {
		body["notes"] = params.Metadata
	}

	sub, err := razorpayCall[razorpaySubscription](ctx, p, http.MethodPost, "/subscriptions", "", body)
	if err != nil {
		return CheckoutSession{}, err
	}
	remote := sub.remote(now)
	if params.TrialDays > 0 && remote.TrialEndsAt == nil {
		remote.TrialEndsAt = unixTime(sub.StartAt)
	}

	return CheckoutSession{ID: sub.ID, URL: sub.ShortURL, Subscription: &remote}, nil
}

// PaymentCheckout creates a payment link (POST /v1/payment_links) for
// Amount and returns its short_url.
func (p *razorpayProvider) PaymentCheckout(ctx context.Context, params PaymentCheckoutParams) (CheckoutSession, error) {
	if params.Price != "" {
		return CheckoutSession{}, &UnsupportedError{Provider: ProviderRazorpay, Operation: "charging a price ID: give an Amount instead"}
	}
	body := map[string]any{
		"amount":      params.Amount * max(params.Quantity, 1),
		"currency":    strings.ToUpper(params.Currency),
		"description": params.Description,
	}
	customer := map[string]string{}
	if params.Name != "" {
		customer["name"] = params.Name
	}
	if params.Email != "" {
		customer["email"] = params.Email
	}
	if len(customer) > 0 {
		body["customer"] = customer
	}
	if params.SuccessURL != "" {
		body["callback_url"] = params.SuccessURL
		body["callback_method"] = "get"
	}
	if len(params.Metadata) > 0 {
		body["notes"] = params.Metadata
	}

	link, err := razorpayCall[struct {
		ID       string `json:"id"`
		ShortURL string `json:"short_url"`
	}](ctx, p, http.MethodPost, "/payment_links", "", body)
	if err != nil {
		return CheckoutSession{}, err
	}

	return CheckoutSession{ID: link.ID, URL: link.ShortURL}, nil
}

// PortalURL isn't offered by Razorpay.
func (p *razorpayProvider) PortalURL(context.Context, string, string) (string, error) {
	return "", &UnsupportedError{Provider: ProviderRazorpay, Operation: "a customer portal"}
}

// Subscription fetches a subscription (GET /v1/subscriptions/{id}).
func (p *razorpayProvider) Subscription(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := razorpayCall[razorpaySubscription](ctx, p, http.MethodGet, "/subscriptions/{id}", id, nil)

	return sub.remote(date.Now(ctx)), err
}

// CancelAtPeriodEnd cancels a subscription at the end of its billing cycle
// (POST /v1/subscriptions/{id}/cancel with cancel_at_cycle_end 1). The
// subscription stays active, so its current_end becomes its end.
func (p *razorpayProvider) CancelAtPeriodEnd(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := razorpayCall[razorpaySubscription](ctx, p, http.MethodPost, "/subscriptions/{id}/cancel", id, map[string]any{
		"cancel_at_cycle_end": 1,
	})
	if err != nil {
		return RemoteSubscription{}, err
	}
	remote := sub.remote(date.Now(ctx))
	if remote.EndsAt == nil {
		remote.EndsAt = unixTime(sub.CurrentEnd)
	}

	return remote, nil
}

// CancelNow cancels a subscription at once (POST
// /v1/subscriptions/{id}/cancel with cancel_at_cycle_end 0).
func (p *razorpayProvider) CancelNow(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := razorpayCall[razorpaySubscription](ctx, p, http.MethodPost, "/subscriptions/{id}/cancel", id, map[string]any{
		"cancel_at_cycle_end": 0,
	})

	return sub.remote(date.Now(ctx)), err
}

// Resume isn't offered: Razorpay can't undo a cancellation at the end of the
// cycle through the endpoints this package uses.
func (p *razorpayProvider) Resume(context.Context, string) (RemoteSubscription, error) {
	return RemoteSubscription{}, &UnsupportedError{Provider: ProviderRazorpay, Operation: "resuming a cancelled subscription"}
}

// Swap isn't offered yet: see the README's roadmap.
func (p *razorpayProvider) Swap(context.Context, string, string, SwapOptions) (RemoteSubscription, error) {
	return RemoteSubscription{}, &UnsupportedError{Provider: ProviderRazorpay, Operation: "swapping plans"}
}

// VerifyWebhook checks the X-Razorpay-Signature header: the hex HMAC-SHA256
// of the raw body with the webhook secret.
func (p *razorpayProvider) VerifyWebhook(_ context.Context, header http.Header, body []byte) error {
	if p.cfg.RazorpayWebhookSecret == "" {
		return &NotConfiguredError{Provider: ProviderRazorpay, Setting: "RAZORPAY_WEBHOOK_SECRET"}
	}
	signature := header.Get("X-Razorpay-Signature")
	if signature == "" || !hmac.Equal([]byte(signature), []byte(RazorpaySignature(p.cfg.RazorpayWebhookSecret, body))) {
		return ErrInvalidSignature
	}

	return nil
}

// RazorpaySignature returns the X-Razorpay-Signature Razorpay sends for body,
// for tests that post webhooks.
func RazorpaySignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	return hex.EncodeToString(mac.Sum(nil))
}

type razorpayPayment struct {
	ID         string        `json:"id"`
	Amount     int64         `json:"amount"`
	Currency   string        `json:"currency"`
	CustomerID *string       `json:"customer_id"`
	Notes      razorpayNotes `json:"notes"`
}

// ParseWebhook reads a Razorpay event: subscription.* events carry a
// subscription (and subscription.charged a payment), payment_link.paid
// reports a one-off payment, and payment.failed a failed one. The event's ID
// is the X-Razorpay-Event-Id header, or a hash of the body without one.
func (p *razorpayProvider) ParseWebhook(ctx context.Context, header http.Header, body []byte) (WebhookEvent, error) {
	var payload struct {
		Event   string `json:"event"`
		Payload struct {
			Subscription *struct {
				Entity razorpaySubscription `json:"entity"`
			} `json:"subscription"`
			Payment *struct {
				Entity razorpayPayment `json:"entity"`
			} `json:"payment"`
			PaymentLink *struct {
				Entity struct {
					ID         string        `json:"id"`
					AmountPaid int64         `json:"amount_paid"`
					Currency   string        `json:"currency"`
					Notes      razorpayNotes `json:"notes"`
				} `json:"entity"`
			} `json:"payment_link"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Event == "" {
		return WebhookEvent{}, ErrInvalidPayload
	}

	id := header.Get("X-Razorpay-Event-Id")
	if id == "" {
		sum := sha256.Sum256(body)
		id = "sha256:" + hex.EncodeToString(sum[:])
	}
	evt := WebhookEvent{Provider: ProviderRazorpay, ID: id, Type: payload.Event, Payload: body}

	var subscriptionID string
	if strings.HasPrefix(payload.Event, "subscription.") && payload.Payload.Subscription != nil {
		remote := payload.Payload.Subscription.Entity.remote(date.Now(ctx))
		evt.Subscription = &remote
		subscriptionID = remote.ID
	}

	payment := func(e razorpayPayment, notes razorpayNotes) *Payment {
		if len(notes) == 0 {
			notes = e.Notes
		}

		return &Payment{
			Provider:       ProviderRazorpay,
			ID:             e.ID,
			CustomerID:     deref(e.CustomerID, ""),
			SubscriptionID: subscriptionID,
			Amount:         e.Amount,
			Currency:       strings.ToLower(e.Currency),
			Metadata:       notes,
		}
	}

	switch payload.Event {
	case "subscription.charged":
		if payload.Payload.Payment != nil {
			evt.Payment = payment(payload.Payload.Payment.Entity, nil)
		}
	case "payment_link.paid":
		var notes razorpayNotes
		if link := payload.Payload.PaymentLink; link != nil {
			notes = link.Entity.Notes
			if payload.Payload.Payment == nil {
				evt.Payment = &Payment{
					Provider: ProviderRazorpay,
					ID:       link.Entity.ID,
					Amount:   link.Entity.AmountPaid,
					Currency: strings.ToLower(link.Entity.Currency),
					Metadata: notes,
				}
			}
		}
		if payload.Payload.Payment != nil {
			evt.Payment = payment(payload.Payload.Payment.Entity, notes)
		}
	case "payment.failed":
		if payload.Payload.Payment != nil {
			evt.Payment = payment(payload.Payload.Payment.Entity, nil)
			evt.PaymentFailed = true
		}
	}

	return evt, nil
}
