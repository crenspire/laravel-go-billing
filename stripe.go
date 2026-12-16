package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/httpclient"
)

// stripeProvider calls Stripe's REST API with form-encoded requests and a
// bearer secret key. See the README for which fields to check against
// Stripe's API reference.
type stripeProvider struct {
	cfg Config
}

func newStripe(cfg Config) *stripeProvider {
	return &stripeProvider{cfg: cfg}
}

// Name returns stripe.
func (s *stripeProvider) Name() string { return ProviderStripe }

func (s *stripeProvider) client() (*httpclient.Client, error) {
	if s.cfg.StripeSecret == "" {
		return nil, &NotConfiguredError{Provider: ProviderStripe, Setting: "STRIPE_SECRET"}
	}
	c := httpclient.BaseURL(s.cfg.StripeBaseURL).Token(s.cfg.StripeSecret).AcceptJSON()
	if s.cfg.StripeAPIVersion != "" {
		c = c.Header("Stripe-Version", s.cfg.StripeAPIVersion)
	}

	return c, nil
}

// stripeCall sends one request to Stripe and decodes its JSON answer. id
// fills the {id} placeholder of path, and form (if not nil) is the body.
func stripeCall[T any](ctx context.Context, s *stripeProvider, method, path, id string, form url.Values) (T, error) {
	var zero T
	c, err := s.client()
	if err != nil {
		return zero, err
	}
	if id != "" {
		c = c.URLParameters("id", id)
	}
	if form != nil {
		c = c.Form(form)
	}
	res, err := c.Send(ctx, method, path)
	if err != nil || !res.Successful() {
		return zero, providerError(ProviderStripe, res, err)
	}

	return res.JSON[T]()
}

// CreateCustomer creates a Stripe customer (POST /v1/customers).
func (s *stripeProvider) CreateCustomer(ctx context.Context, params CustomerParams) (string, error) {
	form := url.Values{}
	setIf(form, "email", params.Email)
	setIf(form, "name", params.Name)
	setMetadata(form, "metadata", params.Metadata)

	customer, err := stripeCall[struct {
		ID string `json:"id"`
	}](ctx, s, http.MethodPost, "/customers", "", form)

	return customer.ID, err
}

type stripeCheckoutSession struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// SubscriptionCheckout creates a Checkout Session in subscription mode
// (POST /v1/checkout/sessions).
func (s *stripeProvider) SubscriptionCheckout(ctx context.Context, params SubscriptionCheckoutParams) (CheckoutSession, error) {
	form := url.Values{
		"mode":                    {"subscription"},
		"line_items[0][price]":    {params.Plan},
		"line_items[0][quantity]": {strconv.FormatInt(max(params.Quantity, 1), 10)},
		"success_url":             {params.SuccessURL},
		"cancel_url":              {params.CancelURL},
	}
	setIf(form, "customer", params.CustomerID)
	if params.TrialDays > 0 {
		form.Set("subscription_data[trial_period_days]", strconv.Itoa(params.TrialDays))
	}
	setMetadata(form, "subscription_data[metadata]", params.Metadata)
	setMetadata(form, "metadata", params.Metadata)

	session, err := stripeCall[stripeCheckoutSession](ctx, s, http.MethodPost, "/checkout/sessions", "", form)
	if err != nil {
		return CheckoutSession{}, err
	}

	return CheckoutSession{ID: session.ID, URL: session.URL}, nil
}

// PaymentCheckout creates a Checkout Session in payment mode, for a price or
// for an amount with inline price_data.
func (s *stripeProvider) PaymentCheckout(ctx context.Context, params PaymentCheckoutParams) (CheckoutSession, error) {
	form := url.Values{
		"mode":                    {"payment"},
		"line_items[0][quantity]": {strconv.FormatInt(max(params.Quantity, 1), 10)},
		"success_url":             {params.SuccessURL},
		"cancel_url":              {params.CancelURL},
	}
	if params.Price != "" {
		form.Set("line_items[0][price]", params.Price)
	} else {
		form.Set("line_items[0][price_data][currency]", strings.ToLower(params.Currency))
		form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(params.Amount, 10))
		form.Set("line_items[0][price_data][product_data][name]", params.Description)
	}
	if params.CustomerID != "" {
		form.Set("customer", params.CustomerID)
	} else {
		setIf(form, "customer_email", params.Email)
	}
	setMetadata(form, "metadata", params.Metadata)
	setMetadata(form, "payment_intent_data[metadata]", params.Metadata)

	session, err := stripeCall[stripeCheckoutSession](ctx, s, http.MethodPost, "/checkout/sessions", "", form)
	if err != nil {
		return CheckoutSession{}, err
	}

	return CheckoutSession{ID: session.ID, URL: session.URL}, nil
}

// PortalURL creates a billing portal session (POST
// /v1/billing_portal/sessions) and returns its URL.
func (s *stripeProvider) PortalURL(ctx context.Context, customerID, returnURL string) (string, error) {
	form := url.Values{"customer": {customerID}}
	setIf(form, "return_url", returnURL)

	session, err := stripeCall[struct {
		URL string `json:"url"`
	}](ctx, s, http.MethodPost, "/billing_portal/sessions", "", form)

	return session.URL, err
}

// stripeSubscription is the part of Stripe's subscription object the package
// reads. current_period_end moved from the subscription to its items in API
// version 2025-03-31.basil, so both are read.
type stripeSubscription struct {
	ID                string            `json:"id"`
	Customer          string            `json:"customer"`
	Status            string            `json:"status"`
	CancelAtPeriodEnd bool              `json:"cancel_at_period_end"`
	CancelAt          *int64            `json:"cancel_at"`
	CanceledAt        *int64            `json:"canceled_at"`
	EndedAt           *int64            `json:"ended_at"`
	CurrentPeriodEnd  *int64            `json:"current_period_end"`
	TrialEnd          *int64            `json:"trial_end"`
	Metadata          map[string]string `json:"metadata"`
	Items             struct {
		Data []struct {
			ID               string `json:"id"`
			Quantity         int64  `json:"quantity"`
			CurrentPeriodEnd *int64 `json:"current_period_end"`
			Price            struct {
				ID string `json:"id"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

func (sub stripeSubscription) remote() RemoteSubscription {
	r := RemoteSubscription{
		Provider:       ProviderStripe,
		ID:             sub.ID,
		CustomerID:     sub.Customer,
		Status:         sub.Status,
		ProviderStatus: sub.Status,
		Quantity:       1,
		TrialEndsAt:    unixTime(sub.TrialEnd),
		Metadata:       sub.Metadata,
	}
	periodEnd := sub.CurrentPeriodEnd
	if len(sub.Items.Data) > 0 {
		item := sub.Items.Data[0]
		r.ItemID, r.Plan = item.ID, item.Price.ID
		r.Quantity = max(item.Quantity, 1)
		if periodEnd == nil {
			periodEnd = item.CurrentPeriodEnd
		}
	}

	switch {
	case sub.Status == StatusCanceled || sub.Status == StatusIncompleteExpired:
		r.EndsAt = unixTime(sub.EndedAt)
		if r.EndsAt == nil {
			r.EndsAt = unixTime(sub.CanceledAt)
		}
	case sub.CancelAtPeriodEnd:
		r.EndsAt = unixTime(periodEnd)
	case sub.CancelAt != nil:
		r.EndsAt = unixTime(sub.CancelAt)
	}

	return r
}

// Subscription retrieves a subscription (GET /v1/subscriptions/{id}).
func (s *stripeProvider) Subscription(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := stripeCall[stripeSubscription](ctx, s, http.MethodGet, "/subscriptions/{id}", id, nil)

	return sub.remote(), err
}

// CancelAtPeriodEnd sets cancel_at_period_end (POST /v1/subscriptions/{id}).
func (s *stripeProvider) CancelAtPeriodEnd(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := stripeCall[stripeSubscription](ctx, s, http.MethodPost, "/subscriptions/{id}", id, url.Values{
		"cancel_at_period_end": {"true"},
	})

	return sub.remote(), err
}

// CancelNow cancels a subscription at once (DELETE /v1/subscriptions/{id}).
func (s *stripeProvider) CancelNow(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := stripeCall[stripeSubscription](ctx, s, http.MethodDelete, "/subscriptions/{id}", id, nil)

	return sub.remote(), err
}

// Resume clears cancel_at_period_end (POST /v1/subscriptions/{id}).
func (s *stripeProvider) Resume(ctx context.Context, id string) (RemoteSubscription, error) {
	sub, err := stripeCall[stripeSubscription](ctx, s, http.MethodPost, "/subscriptions/{id}", id, url.Values{
		"cancel_at_period_end": {"false"},
	})

	return sub.remote(), err
}

// Swap replaces the price of the subscription's first item (POST
// /v1/subscriptions/{id} with items[0][id] and items[0][price]).
func (s *stripeProvider) Swap(ctx context.Context, id, plan string, options SwapOptions) (RemoteSubscription, error) {
	current, err := s.Subscription(ctx, id)
	if err != nil {
		return RemoteSubscription{}, err
	}
	behavior := "create_prorations"
	if options.NoProrate {
		behavior = "none"
	}
	form := url.Values{
		"items[0][price]":    {plan},
		"items[0][quantity]": {strconv.FormatInt(max(current.Quantity, 1), 10)},
		"proration_behavior": {behavior},
	}
	setIf(form, "items[0][id]", current.ItemID)

	sub, err := stripeCall[stripeSubscription](ctx, s, http.MethodPost, "/subscriptions/{id}", id, form)

	return sub.remote(), err
}

// VerifyWebhook checks the Stripe-Signature header: an HMAC-SHA256 of
// "{t}.{body}" with the endpoint's signing secret, in any v1 entry, and a
// timestamp t within StripeWebhookTolerance of now.
func (s *stripeProvider) VerifyWebhook(ctx context.Context, header http.Header, body []byte) error {
	if s.cfg.StripeWebhookSecret == "" {
		return &NotConfiguredError{Provider: ProviderStripe, Setting: "STRIPE_WEBHOOK_SECRET"}
	}

	var timestamp string
	var signatures []string
	for part := range strings.SplitSeq(header.Get("Stripe-Signature"), ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch key {
		case "t":
			timestamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || len(signatures) == 0 {
		return ErrInvalidSignature
	}
	age := date.Now(ctx).Sub(time.Unix(seconds, 0))
	if age > s.cfg.StripeWebhookTolerance || age < -s.cfg.StripeWebhookTolerance {
		return ErrInvalidSignature
	}

	expected := StripeSignature(s.cfg.StripeWebhookSecret, seconds, body)
	for _, signature := range signatures {
		if hmac.Equal([]byte(signature), []byte(expected)) {
			return nil
		}
	}

	return ErrInvalidSignature
}

// StripeSignature returns the v1 signature Stripe sends for body at
// timestamp, for tests that post webhooks:
//
//	header := fmt.Sprintf("t=%d,v1=%s", t, billing.StripeSignature(secret, t, body))
func StripeSignature(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)

	return hex.EncodeToString(mac.Sum(nil))
}

// ParseWebhook reads a Stripe event: customer.subscription.* events carry a
// subscription, checkout.session.completed names the subscription to fetch
// or reports a one-off payment, and invoice.payment_succeeded and
// invoice.payment_failed report payments.
func (s *stripeProvider) ParseWebhook(_ context.Context, _ http.Header, body []byte) (WebhookEvent, error) {
	var payload struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.ID == "" {
		return WebhookEvent{}, ErrInvalidPayload
	}
	evt := WebhookEvent{Provider: ProviderStripe, ID: payload.ID, Type: payload.Type, Payload: body}

	switch {
	case strings.HasPrefix(payload.Type, "customer.subscription."):
		var sub stripeSubscription
		if err := json.Unmarshal(payload.Data.Object, &sub); err != nil {
			return evt, ErrInvalidPayload
		}
		remote := sub.remote()
		evt.Subscription = &remote

	case payload.Type == "checkout.session.completed",
		payload.Type == "checkout.session.async_payment_succeeded",
		payload.Type == "checkout.session.async_payment_failed":
		var session struct {
			ID            string            `json:"id"`
			Mode          string            `json:"mode"`
			Customer      *string           `json:"customer"`
			Subscription  *string           `json:"subscription"`
			PaymentIntent *string           `json:"payment_intent"`
			PaymentStatus string            `json:"payment_status"`
			AmountTotal   int64             `json:"amount_total"`
			Currency      string            `json:"currency"`
			Metadata      map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(payload.Data.Object, &session); err != nil {
			return evt, ErrInvalidPayload
		}
		if session.Mode == "subscription" && session.Subscription != nil {
			evt.FetchSubscription = *session.Subscription
			break
		}
		if session.Mode != "payment" {
			break
		}
		failed := payload.Type == "checkout.session.async_payment_failed"
		if !failed && session.PaymentStatus != "paid" {
			// An asynchronous payment method; async_payment_succeeded
			// follows.
			break
		}
		evt.Payment = &Payment{
			Provider:   ProviderStripe,
			ID:         deref(session.PaymentIntent, session.ID),
			CustomerID: deref(session.Customer, ""),
			Amount:     session.AmountTotal,
			Currency:   strings.ToLower(session.Currency),
			Metadata:   session.Metadata,
		}
		evt.PaymentFailed = failed

	case payload.Type == "invoice.payment_succeeded", payload.Type == "invoice.payment_failed":
		var invoice struct {
			ID           string  `json:"id"`
			Customer     *string `json:"customer"`
			Subscription *string `json:"subscription"`
			Parent       *struct {
				SubscriptionDetails *struct {
					Subscription *string `json:"subscription"`
				} `json:"subscription_details"`
			} `json:"parent"`
			AmountPaid int64             `json:"amount_paid"`
			AmountDue  int64             `json:"amount_due"`
			Currency   string            `json:"currency"`
			Metadata   map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(payload.Data.Object, &invoice); err != nil {
			return evt, ErrInvalidPayload
		}
		subscription := invoice.Subscription
		if subscription == nil && invoice.Parent != nil && invoice.Parent.SubscriptionDetails != nil {
			subscription = invoice.Parent.SubscriptionDetails.Subscription
		}
		evt.PaymentFailed = payload.Type == "invoice.payment_failed"
		amount := invoice.AmountPaid
		if evt.PaymentFailed {
			amount = invoice.AmountDue
		}
		evt.Payment = &Payment{
			Provider:       ProviderStripe,
			ID:             invoice.ID,
			CustomerID:     deref(invoice.Customer, ""),
			SubscriptionID: deref(subscription, ""),
			Amount:         amount,
			Currency:       strings.ToLower(invoice.Currency),
			Metadata:       invoice.Metadata,
		}
	}

	return evt, nil
}

func setIf(form url.Values, key, value string) {
	if value != "" {
		form.Set(key, value)
	}
}

func setMetadata(form url.Values, prefix string, metadata map[string]string) {
	for key, value := range metadata {
		form.Set(prefix+"["+key+"]", value)
	}
}

func deref(s *string, fallback string) string {
	if s == nil || *s == "" {
		return fallback
	}

	return *s
}
