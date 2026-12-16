package billing

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/web"
)

// webhookHandler answers a provider's webhooks: it verifies the signature
// against the raw body, then hands the event to HandleWebhook. A failure
// answers with an error status, so the provider retries the webhook later.
func (b *Billing) webhookHandler(provider string) web.Handler {
	return func(r *web.Request) *web.Response {
		p, err := b.Provider(provider)
		if err != nil {
			return web.Fail(err)
		}
		// The framework buffers the body when it parses the input, so the
		// raw bytes are still there to verify.
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}
		if err := p.VerifyWebhook(r, r.Header, body); err != nil {
			return web.Fail(err)
		}
		evt, err := p.ParseWebhook(r, r.Header, body)
		if err != nil {
			return web.Fail(err)
		}
		if err := b.HandleWebhook(r, evt); err != nil {
			return web.Fail(err)
		}

		return web.JSON(map[string]bool{"received": true})
	}
}

// HandleWebhook acts on a verified webhook once: it records the event's ID in
// billing_webhook_events, syncs the subscription the event carries or names,
// dispatches [PaymentSucceeded] or [PaymentFailed] for a payment, and then
// dispatches [WebhookHandled]. A webhook whose ID was handled before is
// skipped. Everything runs in one transaction, so a failure leaves the event
// to be handled again when the provider retries it.
func (b *Billing) HandleWebhook(ctx context.Context, evt WebhookEvent) error {
	p, err := b.Provider(evt.Provider)
	if err != nil {
		return err
	}

	return db.Transaction(ctx, func(ctx context.Context) error {
		inserted, err := db.Table("billing_webhook_events").InsertOrIgnore(ctx, db.Values{
			"provider":   evt.Provider,
			"event_id":   evt.ID,
			"type":       evt.Type,
			"created_at": date.Now(ctx),
		})
		if err != nil {
			return err
		}
		if inserted == 0 {
			return nil
		}

		if evt.FetchSubscription != "" {
			remote, err := p.Subscription(ctx, evt.FetchSubscription)
			if err != nil {
				return err
			}
			evt.Subscription = &remote
		}
		if evt.Subscription != nil {
			_, err := b.sync(ctx, *evt.Subscription, nil, "")
			if errors.Is(err, errNoBillable) {
				slog.InfoContext(ctx, "billing: skipped a webhook's subscription that belongs to no known billable",
					"provider", evt.Provider, "event", evt.Type, "subscription", evt.Subscription.ID)
			} else if err != nil {
				return err
			}
		}

		if evt.Payment != nil {
			owner, err := b.ownerOf(ctx, evt.Provider, evt.Payment.Metadata, evt.Payment.CustomerID, evt.Payment.SubscriptionID)
			if err != nil {
				return err
			}
			var typ, id string
			if owner != nil {
				typ, id = owner.typ, owner.text
			}
			if evt.PaymentFailed {
				err = event.Dispatch(ctx, PaymentFailed{Payment: *evt.Payment, BillableType: typ, BillableID: id})
			} else {
				err = event.Dispatch(ctx, PaymentSucceeded{Payment: *evt.Payment, BillableType: typ, BillableID: id})
			}
			if err != nil {
				return err
			}
		}

		return event.Dispatch(ctx, WebhookHandled{Event: evt})
	})
}
