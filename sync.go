package billing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/model"
)

// Metadata keys the package stores with customers and subscriptions at the
// provider (Stripe metadata, Razorpay notes), to find the billable model in
// webhooks.
const (
	MetadataBillableType     = "billable_type"
	MetadataBillableID       = "billable_id"
	MetadataSubscriptionType = "subscription_type"
)

// errNoBillable is a subscription that the package can't tie to a billable
// model, such as one created in the provider's dashboard.
var errNoBillable = errors.New("billing: the subscription belongs to no known billable")

// billable is a reference to a billable model.
type billable struct {
	typ string
	// key is the model's key as the billable_id columns take it.
	key any
	// text is the key as text, as metadata and the models hold it.
	text string
}

func billableOf[M any](b *Billing, m *M) billable {
	key := model.Keys([]M{*m})[0]
	text := keyText(key)
	column := key
	if b.cfg.KeyType == KeyString {
		column = text
	}

	return billable{typ: model.MorphName[M](), key: column, text: text}
}

// billableFromText rebuilds a reference from text, as metadata and rows hold
// it.
func (b *Billing) billableFromText(typ, text string) (*billable, bool) {
	if typ == "" || text == "" {
		return nil, false
	}
	var key any = text
	if b.cfg.KeyType == KeyInt {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, false
		}
		key = n
	}

	return &billable{typ: typ, key: key, text: text}, true
}

func keyText(key any) string {
	switch key := key.(type) {
	case string:
		return key
	case fmt.Stringer:
		return key.String()
	}

	return fmt.Sprint(key)
}

// metadata returns extra with the billable's reference added.
func (o billable) metadata(extra map[string]string, subscriptionType string) map[string]string {
	m := maps.Clone(extra)
	if m == nil {
		m = map[string]string{}
	}
	m[MetadataBillableType] = o.typ
	m[MetadataBillableID] = o.text
	if subscriptionType != "" {
		m[MetadataSubscriptionType] = subscriptionType
	}

	return m
}

// ownerOf finds the billable model behind a provider's objects: from their
// metadata, then from the customer, then from the subscription.
func (b *Billing) ownerOf(ctx context.Context, provider string, metadata map[string]string, customerID, subscriptionID string) (*billable, error) {
	if owner, ok := b.billableFromText(metadata[MetadataBillableType], metadata[MetadataBillableID]); ok {
		return owner, nil
	}
	if customerID != "" {
		customer, err := model.Query[Customer]().
			WhereEq("provider", provider).
			WhereEq("provider_customer_id", customerID).
			First(ctx)
		switch {
		case err == nil:
			owner, _ := b.billableFromText(customer.BillableType, customer.BillableID)
			return owner, nil
		case !db.IsNotFound(err):
			return nil, err
		}
	}
	if subscriptionID != "" {
		sub, err := model.Query[Subscription]().
			WhereEq("provider", provider).
			WhereEq("provider_subscription_id", subscriptionID).
			First(ctx)
		switch {
		case err == nil:
			owner, _ := b.billableFromText(sub.BillableType, sub.BillableID)
			return owner, nil
		case !db.IsNotFound(err):
			return nil, err
		}
	}

	return nil, nil
}

// SyncSubscription fetches the subscription id from provider and stores it,
// as a webhook would. Use it after a checkout's success redirect if you
// don't want to wait for the webhook:
//
//	sub, err := billing.From(r).SyncSubscription(r, billing.ProviderStripe, "sub_123")
func (b *Billing) SyncSubscription(ctx context.Context, provider, id string) (Subscription, error) {
	p, err := b.Provider(provider)
	if err != nil {
		return Subscription{}, err
	}
	remote, err := p.Subscription(ctx, id)
	if err != nil {
		return Subscription{}, err
	}

	return b.sync(ctx, remote, nil, "")
}

// sync stores remote in billing_subscriptions and dispatches
// SubscriptionCreated, SubscriptionUpdated, or SubscriptionCancelled. A new
// row belongs to owner, or to the billable that remote's metadata or customer
// names, with the type subscriptionType or the one in remote's metadata.
func (b *Billing) sync(ctx context.Context, remote RemoteSubscription, owner *billable, subscriptionType string) (Subscription, error) {
	existing, err := model.Query[Subscription]().
		WhereEq("provider", remote.Provider).
		WhereEq("provider_subscription_id", remote.ID).
		First(ctx)
	found := err == nil
	if err != nil && !db.IsNotFound(err) {
		return Subscription{}, err
	}

	endsAt, trialEndsAt := remote.EndsAt, remote.TrialEndsAt
	if found && endsAt == nil && remote.EndsAtUnknown {
		endsAt = existing.EndsAt
	}
	if remote.Status == StatusCanceled && endsAt == nil {
		endsAt = existing.EndsAt
		if endsAt == nil {
			now := date.Now(ctx)
			endsAt = &now
		}
	}
	if found && trialEndsAt == nil && remote.Provider == ProviderRazorpay {
		// Razorpay's entity only shows the trial while it's waiting to
		// start, so keep it once the subscription is active.
		trialEndsAt = existing.TrialEndsAt
	}
	plan := remote.Plan
	if plan == "" {
		plan = existing.ProviderPlanID
	}
	values := db.Values{
		"provider_plan_id": plan,
		"status":           remote.Status,
		"quantity":         max(remote.Quantity, 1),
		"trial_ends_at":    nullable(trialEndsAt),
		"ends_at":          nullable(endsAt),
	}

	if found {
		previous := existing
		if err := model.Update(ctx, &existing, values); err != nil {
			return Subscription{}, err
		}
		if known, ok := b.billableFromText(existing.BillableType, existing.BillableID); ok {
			if err := b.rememberCustomer(ctx, *known, remote.Provider, remote.CustomerID); err != nil {
				return Subscription{}, err
			}
		}
		if !changed(previous, existing) {
			return existing, nil
		}
		if !previous.Canceled() && existing.Canceled() {
			return existing, event.Dispatch(ctx, SubscriptionCancelled{Subscription: existing})
		}

		return existing, event.Dispatch(ctx, SubscriptionUpdated{Subscription: existing, Previous: previous})
	}

	if owner == nil {
		if owner, err = b.ownerOf(ctx, remote.Provider, remote.Metadata, remote.CustomerID, ""); err != nil {
			return Subscription{}, err
		}
		if owner == nil {
			return Subscription{}, errNoBillable
		}
	}
	if subscriptionType == "" {
		subscriptionType = remote.Metadata[MetadataSubscriptionType]
	}
	if subscriptionType == "" {
		subscriptionType = DefaultType
	}

	now := date.Now(ctx)
	values["billable_type"] = owner.typ
	values["billable_id"] = owner.key
	values["provider"] = remote.Provider
	values["type"] = subscriptionType
	values["provider_subscription_id"] = remote.ID
	values["created_at"] = now
	values["updated_at"] = now
	// In a transaction (as webhooks run), the insert gets a savepoint of its
	// own, so a unique violation leaves the transaction usable.
	id, err := db.TransactionValue(ctx, func(ctx context.Context) (int64, error) {
		return db.Table("billing_subscriptions").InsertGetID(ctx, values)
	})
	if db.IsUniqueViolation(err) {
		// A webhook for the same subscription stored it first.
		return b.sync(ctx, remote, owner, subscriptionType)
	}
	if err != nil {
		return Subscription{}, err
	}
	if err := b.rememberCustomer(ctx, *owner, remote.Provider, remote.CustomerID); err != nil {
		return Subscription{}, err
	}
	sub, err := model.Find[Subscription](ctx, id)
	if err != nil {
		return Subscription{}, err
	}

	return sub, event.Dispatch(ctx, SubscriptionCreated{Subscription: sub})
}

// rememberCustomer stores the provider's customer of owner, unless owner
// already has one there.
func (b *Billing) rememberCustomer(ctx context.Context, owner billable, provider, customerID string) error {
	if customerID == "" {
		return nil
	}
	now := date.Now(ctx)
	_, err := db.Table("billing_customers").InsertOrIgnore(ctx, db.Values{
		"billable_type":        owner.typ,
		"billable_id":          owner.key,
		"provider":             provider,
		"provider_customer_id": customerID,
		"email":                nil,
		"created_at":           now,
		"updated_at":           now,
	})

	return err
}

func nullable(t *time.Time) any {
	if t == nil {
		return nil
	}

	return t.UTC()
}

func changed(a, b Subscription) bool {
	return a.Status != b.Status ||
		a.ProviderPlanID != b.ProviderPlanID ||
		a.Quantity != b.Quantity ||
		!sameTime(a.TrialEndsAt, b.TrialEndsAt) ||
		!sameTime(a.EndsAt, b.EndsAt)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}

	return a.Equal(*b)
}
