// Package migrations creates the tables that store billing customers,
// subscriptions, and handled webhooks.
package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// For returns the package's migrations, with the billable_id columns created
// as keyType ("int", "uuid", or "string").
func For(keyType string) []db.Migration {
	return []db.Migration{
		{Name: "2026_12_15_000001_create_billing_tables", Run: createBillingTables(keyType)},
	}
}

func createBillingTables(keyType string) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		err := schema.Create(ctx, "billing_customers", func(table *schema.Blueprint) {
			table.ID()
			table.String("billable_type")
			billableKey(table, keyType)
			table.String("provider")
			table.String("provider_customer_id")
			table.String("email").Nullable()
			table.Timestamps()
			table.Unique("billable_type", "billable_id", "provider")
			table.Unique("provider", "provider_customer_id")
		})
		if err != nil {
			return err
		}

		err = schema.Create(ctx, "billing_subscriptions", func(table *schema.Blueprint) {
			table.ID()
			table.String("billable_type")
			billableKey(table, keyType)
			table.String("provider")
			table.String("type")
			table.String("provider_subscription_id")
			table.String("provider_plan_id")
			table.String("status")
			table.BigInteger("quantity").Default(1)
			table.Timestamp("trial_ends_at").Nullable()
			table.Timestamp("ends_at").Nullable()
			table.Timestamps()
			table.Unique("provider", "provider_subscription_id")
			table.Index("billable_id", "billable_type", "type")
		})
		if err != nil {
			return err
		}

		return schema.Create(ctx, "billing_webhook_events", func(table *schema.Blueprint) {
			table.ID()
			table.String("provider")
			table.String("event_id")
			table.String("type")
			table.Timestamp("created_at").Nullable()
			table.Unique("provider", "event_id")
		})
	}
}

func billableKey(table *schema.Blueprint, keyType string) {
	switch keyType {
	case "uuid":
		table.UUID("billable_id")
	case "string":
		table.String("billable_id")
	default:
		table.BigInteger("billable_id")
	}
}
