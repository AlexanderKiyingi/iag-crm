package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/corsenv"
)

type Config struct {
	ServiceName         string
	Addr                string
	Environment         string
	DatabaseURL         string
	JWTIssuer           string
	JWKSURL             string
	Audience            string
	ServiceClientID     string
	ServiceClientSecret string
	AuthTokenURL        string
	AuthServiceURL      string
	GatewayAPIPrefix    string
	CORSOrigin          string
	PublicAPIURL        string
	UsersAPIURL         string
	FinanceAPIURL       string
	// FinanceBaseCurrency is the currency finance's item prices are in
	// (finance's BASE_CURRENCY), so quote prices are compared like for like.
	FinanceBaseCurrency string
	ProcurementAPIURL   string
	DMSAPIURL           string
	ContractsAPIURL     string
	AIAPIURL            string
	AIAudience          string
	AutoMigrate         bool
	// ApprovalChainsFromDB serves approval chains (the quote discount desk,
	// commissions) from platform-go chainstore, editable and versioned, in
	// place of the rules in code. APPROVAL_CHAINS_FROM_DB, off by default.
	ApprovalChainsFromDB bool
	SeedOnEmpty          bool
	ReadTimeout          time.Duration
	WriteTimeout         time.Duration
	KafkaBrokers         []string
	EventBusEnabled      bool
	ConsumerEnabled      bool
	ConsumerGroupID      string
	ConsumerDLQTopic     string
	// FinanceCreditHoldEnabled (FINANCE_CREDIT_HOLD_ENABLED) turns on the
	// iag.finance consumer for customer credit holds and the refusal to sign a
	// quote or win a deal for a held customer. Off by default.
	FinanceCreditHoldEnabled bool
	// FinanceCreditCheckEnabled (FINANCE_CREDIT_CHECK_ENABLED) makes signing a
	// quote or winning a deal for an account held only for being over its
	// credit limit ask Finance's credit-check (needs FINANCE_API_URL), so a
	// per-order override can let it through. Off by default: it is refused as
	// before.
	FinanceCreditCheckEnabled bool
	FinanceConsumerGroupID    string
	JourneyRunnerInterval     time.Duration
	GoogleOAuthRedirectURL    string
	MicrosoftOAuthRedirectURL string
	IntegrationTokenSecret    string
}

// Load reads configuration from env. Hard cutover: every request must carry a
// verifiable Bearer token with aud=iag.crm.
func Load() (Config, error) {
	env := strings.ToLower(strings.TrimSpace(envOr("ENVIRONMENT", envOr("APP_ENV", "development"))))
	issuer := envOr("JWT_ISSUER", "http://localhost:3001")
	authTokenURL := envOr("AUTH_TOKEN_URL", strings.TrimRight(issuer, "/")+"/oauth/token")
	authServiceURL := strings.TrimSpace(os.Getenv("AUTH_SERVICE_URL"))
	if authServiceURL == "" {
		authServiceURL = authServiceBaseFromTokenURL(authTokenURL)
	}
	if authServiceURL == "" {
		authServiceURL = strings.TrimRight(issuer, "/")
	}
	origins := corsenv.Allowlist(corsenv.DefaultDevOrigins)
	publicAPI := strings.TrimRight(strings.TrimSpace(envOr("PUBLIC_API_URL", "http://localhost:8080")), "/")

	cfg := Config{
		ServiceName:               envOr("SERVICE_NAME", "crm"),
		Addr:                      ListenAddr(),
		Environment:               env,
		DatabaseURL:               strings.TrimSpace(os.Getenv("DATABASE_URL")),
		JWTIssuer:                 issuer,
		JWKSURL:                   envOr("JWKS_URL", strings.TrimRight(issuer, "/")+"/.well-known/jwks.json"),
		Audience:                  envOr("AUDIENCE", "iag.crm"),
		ServiceClientID:           envOr("SERVICE_CLIENT_ID", "iag-crm"),
		ServiceClientSecret:       strings.TrimSpace(os.Getenv("SERVICE_CLIENT_SECRET")),
		AuthTokenURL:              authTokenURL,
		AuthServiceURL:            authServiceURL,
		GatewayAPIPrefix:          strings.TrimSpace(envOr("GATEWAY_API_PREFIX", "/api/v1/crm")),
		CORSOrigin:                origins,
		PublicAPIURL:              publicAPI,
		UsersAPIURL:               usersAPIURL(publicAPI, envOr("USERS_API_URL", "")),
		FinanceAPIURL:             financeAPIURL(publicAPI, envOr("FINANCE_API_URL", "")),
		FinanceBaseCurrency:       strings.ToUpper(strings.TrimSpace(envOr("FINANCE_BASE_CURRENCY", "UGX"))),
		ProcurementAPIURL:         procurementAPIURL(publicAPI, envOr("PROCUREMENT_API_URL", "")),
		DMSAPIURL:                 dmsAPIURL(publicAPI, envOr("DMS_API_URL", "")),
		ContractsAPIURL:           contractsAPIURL(publicAPI, envOr("CONTRACTS_API_URL", "")),
		AIAPIURL:                  aiAPIURL(env, envOr("AI_API_URL", "")),
		AIAudience:                envOr("AI_AUDIENCE", "iag.ai-platform"),
		AutoMigrate:               envOr("AUTO_MIGRATE", "true") != "false",
		ApprovalChainsFromDB:      strings.EqualFold(os.Getenv("APPROVAL_CHAINS_FROM_DB"), "true"),
		SeedOnEmpty:               seedOnEmpty(env),
		ReadTimeout:               30 * time.Second,
		WriteTimeout:              30 * time.Second,
		EventBusEnabled:           strings.EqualFold(os.Getenv("EVENT_BUS_ENABLED"), "true"),
		ConsumerEnabled:           strings.EqualFold(os.Getenv("CONSUMER_ENABLED"), "true"),
		ConsumerGroupID:           envOr("CONSUMER_GROUP_ID", "iag.crm.commercial"),
		ConsumerDLQTopic:          envOr("CONSUMER_DLQ_TOPIC", "iag.dlq.crm"),
		FinanceCreditCheckEnabled: strings.EqualFold(os.Getenv("FINANCE_CREDIT_CHECK_ENABLED"), "true"),
		FinanceCreditHoldEnabled:  strings.EqualFold(os.Getenv("FINANCE_CREDIT_HOLD_ENABLED"), "true"),
		FinanceConsumerGroupID:    envOr("FINANCE_CONSUMER_GROUP_ID", "iag.crm.finance"),
		JourneyRunnerInterval:     parseDuration("JOURNEY_RUNNER_INTERVAL", 30*time.Second),
		GoogleOAuthRedirectURL:    oauthRedirectURL(publicAPI, envOr("GOOGLE_OAUTH_REDIRECT_URL", ""), "google"),
		MicrosoftOAuthRedirectURL: oauthRedirectURL(publicAPI, envOr("MICROSOFT_OAUTH_REDIRECT_URL", ""), "microsoft"),
		IntegrationTokenSecret:    integrationTokenSecret(),
	}
	if brokers := strings.TrimSpace(os.Getenv("KAFKA_BROKERS")); brokers != "" {
		cfg.KafkaBrokers = ParseBrokers(brokers)
	}
	if cfg.EventBusEnabled && len(cfg.KafkaBrokers) == 0 {
		cfg.KafkaBrokers = []string{"127.0.0.1:19092"}
	}
	return cfg, cfg.Validate()
}

// seedOnEmpty reports whether CRM demo data may be written at boot. Production
// never seeds: the demo accounts, contacts and deals were purged and must not
// come back, so the environment check wins over SEED_ON_EMPTY rather than
// merely defaulting it. Elsewhere the flag still applies, defaulting on.
func seedOnEmpty(env string) bool {
	if env == "production" || env == "prod" {
		return false
	}
	return envOr("SEED_ON_EMPTY", "true") != "false"
}

func (c Config) Validate() error {
	if c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.Audience == "" {
		return fmt.Errorf("AUDIENCE is required (e.g. iag.crm)")
	}
	if c.JWKSURL == "" {
		return fmt.Errorf("JWKS_URL is required")
	}
	if c.IsProduction() && c.CORSOrigin == "*" {
		return fmt.Errorf("set ALLOWED_ORIGINS in production (not *)")
	}
	if c.IsProduction() && strings.TrimSpace(c.ServiceClientSecret) == "" {
		return fmt.Errorf("SERVICE_CLIENT_SECRET is required in production")
	}
	if c.IsProduction() && len(strings.TrimSpace(c.ServiceClientSecret)) < 16 {
		return fmt.Errorf("SERVICE_CLIENT_SECRET must be at least 16 characters in production")
	}
	return nil
}

// UpstreamsAtOwnAddress names the upstream settings whose address is this
// service's own public domain. That happens when PUBLIC_API_URL is this
// service rather than the gateway and the setting itself is unset.
func (c Config) UpstreamsAtOwnAddress() []string {
	own := strings.ToLower(strings.TrimSpace(os.Getenv("RAILWAY_PUBLIC_DOMAIN")))
	if own == "" {
		return nil
	}
	var out []string
	for _, s := range []struct{ name, addr string }{
		{"FINANCE_API_URL", c.FinanceAPIURL}, {"USERS_API_URL", c.UsersAPIURL},
		{"PROCUREMENT_API_URL", c.ProcurementAPIURL}, {"DMS_API_URL", c.DMSAPIURL},
		{"CONTRACTS_API_URL", c.ContractsAPIURL},
		{"GOOGLE_OAUTH_REDIRECT_URL", c.GoogleOAuthRedirectURL}, {"MICROSOFT_OAUTH_REDIRECT_URL", c.MicrosoftOAuthRedirectURL},
	} {
		if u, err := url.Parse(s.addr); err == nil && strings.EqualFold(u.Hostname(), own) {
			out = append(out, s.name)
		}
	}
	return out
}

func (c Config) IsProduction() bool {
	return c.Environment == "production" || c.Environment == "prod"
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func authServiceBaseFromTokenURL(tokenURL string) string {
	tokenURL = strings.TrimSpace(tokenURL)
	if tokenURL == "" {
		return ""
	}
	if u, err := url.Parse(tokenURL); err == nil && u.Scheme != "" && u.Host != "" {
		u.Path = ""
		u.RawQuery = ""
		u.Fragment = ""
		return strings.TrimRight(u.String(), "/")
	}
	if i := strings.LastIndex(tokenURL, "/oauth/token"); i > 0 {
		return strings.TrimRight(tokenURL[:i], "/")
	}
	return strings.TrimRight(tokenURL, "/")
}

func ParseBrokers(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func serviceAPIURL(publicAPI, explicit, localDefault, suffix string) string {
	if e := strings.TrimRight(strings.TrimSpace(explicit), "/"); e != "" {
		return e
	}
	if p := strings.TrimRight(strings.TrimSpace(publicAPI), "/"); p != "" {
		return p + suffix
	}
	return localDefault
}

func usersAPIURL(publicAPI, explicit string) string {
	return serviceAPIURL(publicAPI, explicit, "http://localhost:8080/api/v1/users", "/api/v1/users")
}

func financeAPIURL(publicAPI, explicit string) string {
	return serviceAPIURL(publicAPI, explicit, "http://localhost:8080/api/v1/finance", "/api/v1/finance")
}

func procurementAPIURL(publicAPI, explicit string) string {
	return serviceAPIURL(publicAPI, explicit, "http://localhost:8080/api/v1/procurement", "/api/v1/procurement")
}

func dmsAPIURL(publicAPI, explicit string) string {
	return serviceAPIURL(publicAPI, explicit, "http://localhost:8080/api/v1/dms", "/api/v1/dms")
}

func contractsAPIURL(publicAPI, explicit string) string {
	return serviceAPIURL(publicAPI, explicit, "http://localhost:8080/api/v1/contract-management", "/api/v1/contract-management")
}

// aiAPIURL resolves the shared iag-ai-platform base URL.
//
// It is NOT derived from PUBLIC_API_URL like the other upstreams: the gateway
// has no /api/v1/ai-platform route, so the derived URL 404'd on every call and
// the copilot never once reached the model in production. The service is
// reached directly on Railway's private network instead:
//
//	AI_API_URL=http://iag-ai-platform.railway.internal:3007
//
// Unset, production gets "" (the copilot reports itself unavailable and the
// boot log says why) and every other environment the service's local dev port.
func aiAPIURL(env, explicit string) string {
	if e := strings.TrimRight(strings.TrimSpace(explicit), "/"); e != "" {
		return e
	}
	if env == "production" || env == "prod" {
		return ""
	}
	return "http://localhost:3007"
}

func parseDuration(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fallback
	}
	return d
}

func integrationTokenSecret() string {
	if v := strings.TrimSpace(os.Getenv("INTEGRATION_TOKEN_SECRET")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("SERVICE_CLIENT_SECRET"))
}

func oauthRedirectURL(publicAPI, explicit, provider string) string {
	if e := strings.TrimRight(strings.TrimSpace(explicit), "/"); e != "" {
		return e
	}
	base := strings.TrimRight(strings.TrimSpace(publicAPI), "/")
	if base == "" {
		base = "http://localhost:8080"
	}
	return base + "/api/v1/crm/v1/integrations/oauth/" + provider + "/callback"
}
