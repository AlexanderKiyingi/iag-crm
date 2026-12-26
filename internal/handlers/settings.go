package handlers

import (
	"github.com/alvor-technologies/iag-platform-go/settings"

	"github.com/iag/crm/backend/internal/config"
	"github.com/iag/crm/backend/internal/events"
)

// hiddenSettings are variables this service reads that IAG Admin does not
// list: secrets it must never show and platform plumbing (ports, audiences,
// topics, migrations, seed data) nobody should change from a settings page.
// settings_test.go fails when the code reads a variable that is in neither list.
var hiddenSettings = []string{
	"ENVIRONMENT", "APP_ENV", "SERVICE_NAME", "RAILWAY_PUBLIC_DOMAIN", "PORT", "HTTP_PORT", "ADDR", "LOG_LEVEL", "LOG_FORMAT",
	"DATABASE_URL", "AUTO_MIGRATE", "SEED_ON_EMPTY",
	"JWT_ISSUER", "JWKS_URL", "AUDIENCE", "AUTH_TOKEN_URL", "GATEWAY_API_PREFIX",
	"SERVICE_CLIENT_ID", "SERVICE_CLIENT_SECRET", "INTEGRATION_TOKEN_SECRET", "AI_AUDIENCE",
	"CONSUMER_GROUP_ID", "CONSUMER_DLQ_TOPIC", "FINANCE_CONSUMER_GROUP_ID",
	"GOOGLE_OAUTH_CLIENT_ID", "GOOGLE_OAUTH_CLIENT_SECRET",
	"MICROSOFT_OAUTH_CLIENT_ID", "MICROSOFT_OAUTH_CLIENT_SECRET",
}

// SettingsRegistry describes CRM's settings for IAG Admin
// (GET /v1/admin/settings).
func SettingsRegistry(c config.Config) *settings.Registry {
	return settings.New("iag-crm",
		// Approvals
		settings.Setting{
			Key: "APPROVAL_CHAINS_FROM_DB", Group: "Approvals", Kind: settings.Bool, Default: "false",
			Label:       "Use the approval chains set in IAG Admin",
			Description: "Approvals follow the chains admins edit in IAG Admin (who approves, in what order, above which amounts), each record keeping the chain version it started on. Off: the built-in rules apply. Turn on one service at a time after a rehearsal.",
			Critical:    true,
			Current:     func() any { return c.ApprovalChainsFromDB },
		},

		// Customer credit
		settings.Setting{
			Key: "FINANCE_CREDIT_HOLD_ENABLED", Group: "Customer credit", Kind: settings.Bool, Default: "false",
			Label:       "Refuse quotes and deals for customers Finance has put on hold",
			Description: "Follows Finance's credit holds and refuses to sign a quote or win a deal for a held customer. Off: holds are ignored.",
			Critical:    true,
			ConnectsTo:  "finance",
			Needs: []settings.Need{
				{Tool: "finance", Key: "CREDIT_LIMITS_ENABLED", Value: "true", Why: "Finance only holds customers when credit limits are on"},
			},
			Current: func() any { return c.FinanceCreditHoldEnabled },
		},
		settings.Setting{
			Key: "FINANCE_CREDIT_CHECK_ENABLED", Group: "Customer credit", Kind: settings.Bool, Default: "false",
			Label:       "Ask Finance before refusing an over-limit customer",
			Description: "A customer held only for being over the credit limit is checked with Finance, which can let a single order through. Off: such quotes and deals are refused. Needs Finance's address.",
			Critical:    true,
			ConnectsTo:  "finance",
			Needs: []settings.Need{
				{Tool: "finance", Key: "CREDIT_LIMITS_ENABLED", Value: "true", Why: "Finance's credit check only answers when credit limits are on"},
			},
			Current: func() any { return c.FinanceCreditCheckEnabled },
		},
		settings.Setting{
			Key: "FINANCE_BASE_CURRENCY", Group: "Customer credit", Kind: settings.Text, Default: "UGX",
			Label:       "Finance's base currency",
			Description: "The currency Finance's item prices are in, so quote prices are compared like for like.",
			ConnectsTo:  "finance",
			Current:     func() any { return c.FinanceBaseCurrency },
		},

		// Events
		settings.Setting{
			Key: "EVENT_BUS_ENABLED", Group: "Events", Kind: settings.Bool, Default: "false",
			Label:       "Publish events",
			Description: "Announce accounts, deals and alerts on the event bus for other tools to follow. Off: other tools are not told.",
			Current:     func() any { return c.EventBusEnabled },
		},
		settings.Setting{
			Key: "CONSUMER_ENABLED", Group: "Events", Kind: settings.Bool, Default: "false",
			Label:       "Follow events from other tools",
			Description: "Listen to the commercial event stream (for example outlets from Distribution). Off: those events are ignored.",
			Current:     func() any { return c.ConsumerEnabled },
		},

		// Automation and alerts
		settings.Setting{
			Key: "JOURNEY_RUNNER_INTERVAL", Group: "Automation", Kind: settings.Duration, Default: "30s",
			Label:       "Check customer journeys every",
			Description: "How often automated customer journeys look for steps that are due.",
			Current:     func() any { return c.JourneyRunnerInterval },
		},
		settings.Setting{
			Key: "NOTIFY_CHANNEL", Group: "Alerts", Kind: settings.Text, Default: "email",
			Label:   "Send CRM alerts by",
			Current: func() any { return events.NotifyChannel() },
		},
		settings.Setting{
			Key: "NOTIFY_DEFAULT_RECIPIENT", Group: "Alerts", Kind: settings.Text,
			Label:       "Send CRM alerts to",
			Description: "The sales/support desk that gets alerts with no one specific to address. Unset: those alerts are not sent.",
			Current:     func() any { return events.DefaultNotifyRecipient() },
		},

		// Connections
		settings.Setting{Key: "FINANCE_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "finance",
			Label: "Finance address", Description: "Credit checks and credit limits. Unset: derived from this service's public address.",
			Current: func() any { return c.FinanceAPIURL }},
		settings.Setting{Key: "DMS_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "distribution",
			Label: "Distribution address", Description: "Outlets are linked to Distribution here. Unset: derived from this service's public address.",
			Current: func() any { return c.DMSAPIURL }},
		settings.Setting{Key: "PROCUREMENT_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "procurement",
			Label: "Procurement address", Description: "Unset: derived from this service's public address.",
			Current: func() any { return c.ProcurementAPIURL }},
		settings.Setting{Key: "CONTRACTS_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "contracts",
			Label: "Contracts address", Description: "Unset: derived from this service's public address.",
			Current: func() any { return c.ContractsAPIURL }},
		settings.Setting{Key: "USERS_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Users address", Description: "Unset: derived from this service's public address.",
			Current: func() any { return c.UsersAPIURL }},
		settings.Setting{Key: "AUTH_SERVICE_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Sign-in service address", Description: "Unset: worked out from the sign-in token address.",
			Current: func() any { return c.AuthServiceURL }},
		settings.Setting{Key: "AI_API_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "ai",
			Label: "AI platform address", Description: "Unset in production: the CRM assistant reports itself unavailable.",
			Current: func() any { return c.AIAPIURL }},
		settings.Setting{Key: "GOOGLE_OAUTH_REDIRECT_URL", Group: "Connections", Kind: settings.Address,
			Label: "Google sign-in return address", Description: "Where Google sends users back after they connect their mail and calendar.",
			Current: func() any { return c.GoogleOAuthRedirectURL }},
		settings.Setting{Key: "MICROSOFT_OAUTH_REDIRECT_URL", Group: "Connections", Kind: settings.Address,
			Label: "Microsoft sign-in return address", Description: "Where Microsoft sends users back after they connect their mail and calendar.",
			Current: func() any { return c.MicrosoftOAuthRedirectURL }},
		settings.Setting{Key: "KAFKA_BROKERS", Group: "Connections", Kind: settings.Address,
			Label: "Event bus", Current: func() any { return c.KafkaBrokers }},
		settings.Setting{Key: "PUBLIC_API_URL", Group: "Connections", Kind: settings.Address,
			Label: "This service's public address", Current: func() any { return c.PublicAPIURL }},
		settings.Setting{Key: "CORS_ALLOWED_ORIGINS", Group: "Connections", Kind: settings.List,
			Label:       "Web apps allowed to call CRM",
			Description: "Older names CORS_ALLOW_ORIGIN, CORS_ORIGIN, ALLOWED_ORIGINS and CORS_ORIGINS are read too.",
			Current:     func() any { return c.CORSOrigin }},
	)
}
