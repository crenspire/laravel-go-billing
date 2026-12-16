package billing

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.laravel.com/httpclient"
)

// UnknownProviderError is a provider name that isn't stripe or razorpay.
type UnknownProviderError struct {
	Provider string
}

// Error describes the error.
func (e *UnknownProviderError) Error() string {
	return fmt.Sprintf("billing: there's no provider named %q", e.Provider)
}

// StatusCode returns 500, because the name comes from the application.
func (e *UnknownProviderError) StatusCode() int { return http.StatusInternalServerError }

// UnsupportedError is an operation that a provider doesn't offer, such as the
// customer portal on Razorpay.
type UnsupportedError struct {
	Provider  string
	Operation string
}

// Error describes the error.
func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("billing: %s doesn't support %s", e.Provider, e.Operation)
}

// StatusCode returns 501.
func (e *UnsupportedError) StatusCode() int { return http.StatusNotImplemented }

// NotConfiguredError is a provider used without the setting it needs, such as
// STRIPE_SECRET.
type NotConfiguredError struct {
	Provider string
	Setting  string
}

// Error describes the error.
func (e *NotConfiguredError) Error() string {
	return fmt.Sprintf("billing: %s is not set, so %s can't be used", e.Setting, e.Provider)
}

// StatusCode returns 500.
func (e *NotConfiguredError) StatusCode() int { return http.StatusInternalServerError }

// ProviderError is an API call that the provider answered with an error.
type ProviderError struct {
	Provider string
	// Status is the HTTP status the provider answered with.
	Status int
	// Code is the provider's error code, such as resource_missing or
	// BAD_REQUEST_ERROR, if it gave one.
	Code string
	// Message is the provider's description of the error.
	Message string
}

// Error describes the error.
func (e *ProviderError) Error() string {
	msg := fmt.Sprintf("billing: %s answered %d", e.Provider, e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}

	return msg
}

// StatusCode returns 502, because the request to the provider failed.
func (e *ProviderError) StatusCode() int { return http.StatusBadGateway }

// NoCustomerError is a billable that has no customer at the provider yet.
type NoCustomerError struct {
	Provider string
}

// Error describes the error.
func (e *NoCustomerError) Error() string {
	return fmt.Sprintf("billing: the billable isn't a %s customer yet: create one with billing.CreateCustomer", e.Provider)
}

// StatusCode returns 404.
func (e *NoCustomerError) StatusCode() int { return http.StatusNotFound }

// NoSubscriptionError is a billable without a subscription of the type asked
// for.
type NoSubscriptionError struct {
	Type string
}

// Error describes the error.
func (e *NoSubscriptionError) Error() string {
	return fmt.Sprintf("billing: the billable has no %q subscription", e.Type)
}

// StatusCode returns 404.
func (e *NoSubscriptionError) StatusCode() int { return http.StatusNotFound }

// ErrNotOnGracePeriod is returned by [Resume] for a subscription that isn't
// cancelled, or whose grace period is over.
var ErrNotOnGracePeriod error = notOnGracePeriod{}

type notOnGracePeriod struct{}

func (notOnGracePeriod) Error() string {
	return "billing: only a subscription on its grace period can be resumed"
}

func (notOnGracePeriod) StatusCode() int { return http.StatusConflict }

// ErrSubscriptionRequired is the error of [RequireSubscription] for a user
// without a valid subscription. It renders as 402 Payment Required.
var ErrSubscriptionRequired error = subscriptionRequired{}

type subscriptionRequired struct{}

func (subscriptionRequired) Error() string   { return "A subscription is required." }
func (subscriptionRequired) StatusCode() int { return http.StatusPaymentRequired }

// ErrInvalidSignature is a webhook whose signature doesn't match its body,
// or whose timestamp is too old. It renders as 400.
var ErrInvalidSignature error = invalidSignature{}

type invalidSignature struct{}

func (invalidSignature) Error() string   { return "billing: the webhook's signature is invalid" }
func (invalidSignature) StatusCode() int { return http.StatusBadRequest }

// ErrInvalidPayload is a verified webhook whose body the package can't read.
// It renders as 400.
var ErrInvalidPayload error = invalidPayload{}

type invalidPayload struct{}

func (invalidPayload) Error() string {
	return "billing: the webhook's body isn't an event the package can read"
}
func (invalidPayload) StatusCode() int { return http.StatusBadRequest }

// providerError turns a failed API call into a *ProviderError, reading the
// provider's error body when there is one. Connection errors are returned as
// they are.
func providerError(provider string, res *httpclient.Response, err error) error {
	if err != nil {
		var status *httpclient.StatusError
		if !errors.As(err, &status) {
			return fmt.Errorf("billing: calling %s: %w", provider, err)
		}
		res = status.Response
	}

	// Stripe answers {"error": {"type", "code", "message"}} and Razorpay
	// {"error": {"code", "description"}}.
	type body struct {
		Error struct {
			Type        string `json:"type"`
			Code        string `json:"code"`
			Message     string `json:"message"`
			Description string `json:"description"`
		} `json:"error"`
	}
	e := &ProviderError{Provider: provider, Status: res.Status}
	if parsed, decodeErr := res.JSON[body](); decodeErr == nil {
		e.Code = strings.TrimSpace(parsed.Error.Code + " " + parsed.Error.Type)
		e.Message = parsed.Error.Message
		if e.Message == "" {
			e.Message = parsed.Error.Description
		}
	}

	return e
}
