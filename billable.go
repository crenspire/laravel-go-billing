package billing

import (
	"context"
	"errors"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

// Optional methods of a billable model that the package calls to fill in a
// new customer's details when the options don't give them:
//
//	func (u User) BillingEmail() string { return u.Email }
//	func (u User) BillingName() string  { return u.Name }
type (
	// BillingEmailer gives a billable's email address.
	BillingEmailer interface{ BillingEmail() string }
	// BillingNamer gives a billable's name.
	BillingNamer interface{ BillingName() string }
)

// CustomerOptions change how [CreateCustomer] creates a customer.
type CustomerOptions struct {
	// Provider is the provider to create the customer at. It is the
	// configured provider unless set.
	Provider string
	// Email and Name default to the billable's BillingEmail and
	// BillingName methods.
	Email string
	Name  string
	// Metadata is stored with the customer, beside the package's own
	// billable_type and billable_id.
	Metadata map[string]string
}

// CheckoutOptions change a subscription checkout.
type CheckoutOptions struct {
	// Type names the subscription, such as default or swimming. It is
	// DefaultType unless set.
	Type string
	// Quantity is the number of seats. It is 1 unless set.
	Quantity int64
	// TrialDays starts the subscription with a trial. Stripe takes it as
	// trial_period_days; Razorpay starts charging after it (start_at).
	TrialDays int
	// TotalCount is how many billing cycles a Razorpay subscription runs
	// for. It is RAZORPAY_TOTAL_COUNT unless set. Stripe ignores it.
	TotalCount int
	// SuccessURL is where Stripe sends the customer after paying.
	// Razorpay's subscription page doesn't redirect, so it ignores it.
	SuccessURL string
	// CancelURL is where Stripe sends a customer who goes back.
	CancelURL string
	// Email and Name fill in a new Stripe customer, as in
	// CustomerOptions.
	Email string
	Name  string
	// Metadata is stored with the subscription, beside the package's own.
	Metadata map[string]string
	// Provider overrides the configured provider.
	Provider string
}

// ChargeOptions describe a one-off payment.
type ChargeOptions struct {
	// Amount is in the currency's smallest unit (cents, paise).
	Amount int64
	// Currency is a lowercase ISO code. It is BILLING_CURRENCY unless set.
	Currency string
	// Description names what is bought; Stripe shows it as the product
	// name.
	Description string
	// Price charges a Stripe price ID instead of Amount.
	Price string
	// Quantity multiplies Amount or Price. It is 1 unless set.
	Quantity int64
	// SuccessURL is where the customer goes after paying (Razorpay's
	// callback_url).
	SuccessURL string
	// CancelURL is where Stripe sends a customer who goes back.
	CancelURL string
	Email     string
	Name      string
	Metadata  map[string]string
	Provider  string
}

// CustomerOf returns m's customer at the configured provider, or a
// [*NoCustomerError] if m has none yet.
func CustomerOf[M any](ctx context.Context, m *M) (Customer, error) {
	b := From(ctx)

	return b.customer(ctx, billableOf(b, m), b.cfg.Provider)
}

func (b *Billing) customer(ctx context.Context, owner billable, provider string) (Customer, error) {
	customer, err := model.Query[Customer]().
		WhereEq("billable_type", owner.typ).
		WhereEq("billable_id", owner.key).
		WhereEq("provider", provider).
		First(ctx)
	if db.IsNotFound(err) {
		return Customer{}, &NoCustomerError{Provider: provider}
	}

	return customer, err
}

// CreateCustomer returns m's customer at the provider, creating it there
// first if m has none:
//
//	customer, err := billing.CreateCustomer(ctx, &user, billing.CustomerOptions{})
func CreateCustomer[M any](ctx context.Context, m *M, options CustomerOptions) (Customer, error) {
	b := From(ctx)

	return b.createCustomer(ctx, m, billableOf(b, m), options)
}

func (b *Billing) createCustomer(ctx context.Context, m any, owner billable, options CustomerOptions) (Customer, error) {
	p, err := b.Provider(options.Provider)
	if err != nil {
		return Customer{}, err
	}
	customer, err := b.customer(ctx, owner, p.Name())
	if _, missing := errors.AsType[*NoCustomerError](err); !missing {
		return customer, err
	}

	email, name := details(m, options.Email, options.Name)
	id, err := p.CreateCustomer(ctx, CustomerParams{
		Email:    email,
		Name:     name,
		Metadata: owner.metadata(options.Metadata, ""),
	})
	if err != nil {
		return Customer{}, err
	}

	now := date.Now(ctx)
	values := db.Values{
		"billable_type":        owner.typ,
		"billable_id":          owner.key,
		"provider":             p.Name(),
		"provider_customer_id": id,
		"email":                nil,
		"created_at":           now,
		"updated_at":           now,
	}
	if email != "" {
		values["email"] = email
	}
	// Another request may have created one at the same time; the first
	// stored wins.
	if _, err := db.Table("billing_customers").InsertOrIgnore(ctx, values); err != nil {
		return Customer{}, err
	}

	return b.customer(ctx, owner, p.Name())
}

func details(m any, email, name string) (string, string) {
	if e, ok := m.(BillingEmailer); ok && email == "" {
		email = e.BillingEmail()
	}
	if n, ok := m.(BillingNamer); ok && name == "" {
		name = n.BillingName()
	}

	return email, name
}

// Checkout starts a hosted checkout that subscribes m to plan (a Stripe price
// ID or a Razorpay plan ID). Redirect the customer to the session's URL:
//
//	checkout, err := billing.Checkout(r, &user, "price_monthly", billing.CheckoutOptions{
//		SuccessURL: urls.To(r, "/billing/done"),
//		CancelURL:  urls.To(r, "/pricing"),
//	})
//	if err != nil {
//		return web.Fail(err)
//	}
//
//	return web.Redirect(checkout.URL)
//
// With Stripe the subscription is stored when its webhook arrives. Razorpay
// creates the subscription at once, so it is stored now, as incomplete until
// the customer authorizes it.
func Checkout[M any](ctx context.Context, m *M, plan string, options CheckoutOptions) (CheckoutSession, error) {
	b := From(ctx)
	owner := billableOf(b, m)
	p, err := b.Provider(options.Provider)
	if err != nil {
		return CheckoutSession{}, err
	}
	subscriptionType := options.Type
	if subscriptionType == "" {
		subscriptionType = DefaultType
	}

	params := SubscriptionCheckoutParams{
		Plan:       plan,
		Quantity:   max(options.Quantity, 1),
		TrialDays:  options.TrialDays,
		TotalCount: options.TotalCount,
		SuccessURL: options.SuccessURL,
		CancelURL:  options.CancelURL,
		Metadata:   owner.metadata(options.Metadata, subscriptionType),
	}
	if p.Name() == ProviderStripe {
		customer, err := b.createCustomer(ctx, m, owner, CustomerOptions{Provider: p.Name(), Email: options.Email, Name: options.Name})
		if err != nil {
			return CheckoutSession{}, err
		}
		params.CustomerID = customer.ProviderCustomerID
	}

	session, err := p.SubscriptionCheckout(ctx, params)
	if err != nil {
		return CheckoutSession{}, err
	}
	if session.Subscription != nil {
		if _, err := b.sync(ctx, *session.Subscription, &owner, subscriptionType); err != nil {
			return session, err
		}
	}

	return session, nil
}

// Charge starts a hosted checkout for a one-off payment: a Stripe Checkout
// Session in payment mode, or a Razorpay payment link. The webhook dispatches
// [PaymentSucceeded] once the customer pays:
//
//	checkout, err := billing.Charge(r, &user, billing.ChargeOptions{
//		Amount:      49900,
//		Description: "Panel design review",
//		SuccessURL:  urls.To(r, "/thanks"),
//		CancelURL:   urls.To(r, "/cart"),
//	})
func Charge[M any](ctx context.Context, m *M, options ChargeOptions) (CheckoutSession, error) {
	b := From(ctx)
	owner := billableOf(b, m)
	p, err := b.Provider(options.Provider)
	if err != nil {
		return CheckoutSession{}, err
	}
	currency := options.Currency
	if currency == "" {
		currency = b.cfg.Currency
	}
	email, name := details(m, options.Email, options.Name)

	params := PaymentCheckoutParams{
		Email:       email,
		Name:        name,
		Amount:      options.Amount,
		Currency:    currency,
		Description: options.Description,
		Price:       options.Price,
		Quantity:    max(options.Quantity, 1),
		SuccessURL:  options.SuccessURL,
		CancelURL:   options.CancelURL,
		Metadata:    owner.metadata(options.Metadata, ""),
	}
	if p.Name() == ProviderStripe {
		customer, err := b.createCustomer(ctx, m, owner, CustomerOptions{Provider: p.Name(), Email: options.Email, Name: options.Name})
		if err != nil {
			return CheckoutSession{}, err
		}
		params.CustomerID = customer.ProviderCustomerID
	}

	return p.PaymentCheckout(ctx, params)
}

// PortalURL returns the URL of the provider's customer portal, where m
// manages its payment methods, invoices, and subscriptions, and from which it
// returns to returnURL. Only Stripe has one; Razorpay returns an
// [*UnsupportedError]. m must be a customer already.
func PortalURL[M any](ctx context.Context, m *M, returnURL string) (string, error) {
	b := From(ctx)
	p, err := b.Provider("")
	if err != nil {
		return "", err
	}
	if p.Name() != ProviderStripe {
		return p.PortalURL(ctx, "", returnURL)
	}
	customer, err := b.customer(ctx, billableOf(b, m), p.Name())
	if err != nil {
		return "", err
	}

	return p.PortalURL(ctx, customer.ProviderCustomerID, returnURL)
}

// Subscriptions returns all of m's subscriptions, newest first.
func Subscriptions[M any](ctx context.Context, m *M) ([]Subscription, error) {
	b := From(ctx)
	owner := billableOf(b, m)

	return model.Query[Subscription]().
		WhereEq("billable_type", owner.typ).
		WhereEq("billable_id", owner.key).
		OrderByDesc("id").
		Get(ctx)
}

// FindSubscription returns m's newest subscription of subscriptionType
// (DefaultType when empty), or a [*NoSubscriptionError].
func FindSubscription[M any](ctx context.Context, m *M, subscriptionType string) (Subscription, error) {
	b := From(ctx)
	owner := billableOf(b, m)
	if subscriptionType == "" {
		subscriptionType = DefaultType
	}

	sub, err := model.Query[Subscription]().
		WhereEq("billable_type", owner.typ).
		WhereEq("billable_id", owner.key).
		WhereEq("type", subscriptionType).
		OrderByDesc("id").
		First(ctx)
	if db.IsNotFound(err) {
		return Subscription{}, &NoSubscriptionError{Type: subscriptionType}
	}

	return sub, err
}

// Subscribed reports whether m has a valid subscription of subscriptionType
// (active, on its trial, or on its grace period), and, when plans are given,
// whether it is on one of them:
//
//	subscribed, err := billing.Subscribed(r, &user, "default")
//	pro, err := billing.Subscribed(r, &user, "default", "price_pro_monthly", "price_pro_yearly")
func Subscribed[M any](ctx context.Context, m *M, subscriptionType string, plans ...string) (bool, error) {
	sub, err := FindSubscription(ctx, m, subscriptionType)
	if _, missing := errors.AsType[*NoSubscriptionError](err); missing {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return sub.Valid(ctx) && (len(plans) == 0 || sub.HasPlan(plans...)), nil
}

// OnTrial reports whether m's subscription of subscriptionType is on its
// trial.
func OnTrial[M any](ctx context.Context, m *M, subscriptionType string) (bool, error) {
	sub, err := FindSubscription(ctx, m, subscriptionType)
	if _, missing := errors.AsType[*NoSubscriptionError](err); missing {
		return false, nil
	}

	return err == nil && sub.OnTrial(ctx), err
}

// OnGracePeriod reports whether m's subscription of subscriptionType was
// cancelled but hasn't ended yet.
func OnGracePeriod[M any](ctx context.Context, m *M, subscriptionType string) (bool, error) {
	sub, err := FindSubscription(ctx, m, subscriptionType)
	if _, missing := errors.AsType[*NoSubscriptionError](err); missing {
		return false, nil
	}

	return err == nil && sub.OnGracePeriod(ctx), err
}

// Cancel cancels m's subscription of subscriptionType at the end of its
// billing period (or its trial). Until then it is on its grace period and
// still valid.
func Cancel[M any](ctx context.Context, m *M, subscriptionType string) (Subscription, error) {
	return change(ctx, m, subscriptionType, func(ctx context.Context, p Provider, sub Subscription) (RemoteSubscription, error) {
		remote, err := p.CancelAtPeriodEnd(ctx, sub.ProviderSubscriptionID)
		if err == nil && remote.EndsAt == nil && sub.OnTrial(ctx) {
			remote.EndsAt = sub.TrialEndsAt
		}

		return remote, err
	})
}

// CancelNow cancels m's subscription of subscriptionType at once.
func CancelNow[M any](ctx context.Context, m *M, subscriptionType string) (Subscription, error) {
	return change(ctx, m, subscriptionType, func(ctx context.Context, p Provider, sub Subscription) (RemoteSubscription, error) {
		remote, err := p.CancelNow(ctx, sub.ProviderSubscriptionID)
		if err == nil && remote.EndsAt == nil {
			now := date.Now(ctx)
			remote.EndsAt = &now
		}
		if err == nil {
			remote.Status = StatusCanceled
		}

		return remote, err
	})
}

// Resume undoes [Cancel] while the subscription is on its grace period, or
// returns [ErrNotOnGracePeriod]. Only Stripe supports it; Razorpay returns
// an [*UnsupportedError].
func Resume[M any](ctx context.Context, m *M, subscriptionType string) (Subscription, error) {
	return change(ctx, m, subscriptionType, func(ctx context.Context, p Provider, sub Subscription) (RemoteSubscription, error) {
		if !sub.OnGracePeriod(ctx) {
			return RemoteSubscription{}, ErrNotOnGracePeriod
		}
		remote, err := p.Resume(ctx, sub.ProviderSubscriptionID)
		remote.EndsAtUnknown = false

		return remote, err
	})
}

// Swap moves m's subscription of subscriptionType to plan, prorating unless
// options say not to. Only Stripe supports it; Razorpay returns an
// [*UnsupportedError].
func Swap[M any](ctx context.Context, m *M, subscriptionType, plan string, options SwapOptions) (Subscription, error) {
	return change(ctx, m, subscriptionType, func(ctx context.Context, p Provider, sub Subscription) (RemoteSubscription, error) {
		return p.Swap(ctx, sub.ProviderSubscriptionID, plan, options)
	})
}

// change applies an API call to m's subscription and stores the result.
func change[M any](ctx context.Context, m *M, subscriptionType string, call func(ctx context.Context, p Provider, sub Subscription) (RemoteSubscription, error)) (Subscription, error) {
	b := From(ctx)
	sub, err := FindSubscription(ctx, m, subscriptionType)
	if err != nil {
		return Subscription{}, err
	}
	p, err := b.Provider(sub.Provider)
	if err != nil {
		return Subscription{}, err
	}
	remote, err := call(ctx, p, sub)
	if err != nil {
		return Subscription{}, err
	}

	return b.sync(ctx, remote, nil, "")
}
