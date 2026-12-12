package config

import "testing"

func TestValidateProductionRequiresJWKSAndSecret(t *testing.T) {
	cfg := Config{
		Environment: "production",
		DatabaseURL: "postgres://u:p@localhost/db",
		Audience:    "iag.crm",
		JWKSURL:     "https://auth.example.com/.well-known/jwks.json",
		CORSOrigin:  "https://app.example.com",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected SERVICE_CLIENT_SECRET requirement in production")
	}

	cfg.ServiceClientSecret = "short"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected SERVICE_CLIENT_SECRET min length in production")
	}

	cfg.ServiceClientSecret = "production-secret-min-16"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid production config: %v", err)
	}
}

func TestValidateRejectsWildcardCORSInProduction(t *testing.T) {
	cfg := Config{
		Environment:         "production",
		DatabaseURL:         "postgres://u:p@localhost/db",
		Audience:            "iag.crm",
		JWKSURL:             "https://auth.example.com/.well-known/jwks.json",
		CORSOrigin:          "*",
		ServiceClientSecret: "production-secret-min-16",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected wildcard CORS rejection in production")
	}
}

func TestValidateRequiresJWKSURL(t *testing.T) {
	cfg := Config{
		Environment: "development",
		DatabaseURL: "postgres://u:p@localhost/db",
		Audience:    "iag.crm",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected JWKS_URL requirement")
	}
}

// The gateway has no /api/v1/ai-platform route, so the AI URL must never be
// derived from PUBLIC_API_URL: explicit wins, production without one is
// disabled, anything else uses the local dev port.
func TestAIAPIURLIsNotDerivedFromTheGateway(t *testing.T) {
	const internal = "http://iag-ai-platform.railway.internal:3007"
	for _, c := range []struct{ env, explicit, want string }{
		{"production", internal + "/", internal},
		{"production", "", ""},
		{"prod", "  ", ""},
		{"development", "", "http://localhost:3007"},
	} {
		if got := aiAPIURL(c.env, c.explicit); got != c.want {
			t.Errorf("aiAPIURL(%q, %q) = %q, want %q", c.env, c.explicit, got, c.want)
		}
	}
}
