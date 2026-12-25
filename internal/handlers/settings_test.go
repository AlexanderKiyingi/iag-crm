package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/settings"

	"github.com/iag/crm/backend/internal/config"
)

// Every variable the service reads is either listed on IAG Admin's
// CRM page or deliberately hidden. A new variable in the config, the
// event bus or the handlers fails this test until it is declared in settings.go.
func TestEverySettingIsDeclaredOrHidden(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range SettingsRegistry(config.Config{}).Keys() {
		declared[k] = true
	}
	for _, k := range hiddenSettings {
		if declared[k] {
			t.Errorf("%s is both declared and hidden", k)
		}
		declared[k] = true
	}
	// Older names of CORS_ALLOWED_ORIGINS, declared there (platform corsenv).
	for _, k := range []string{"CORS_ALLOW_ORIGIN", "CORS_ORIGIN", "ALLOWED_ORIGINS", "CORS_ORIGINS"} {
		declared[k] = true
	}
	re := regexp.MustCompile(`(?:envOr|getenv|os\.Getenv|os\.LookupEnv|intEnv|parseDuration)\("([A-Z][A-Z0-9_]+)"`)
	for _, f := range []string{
		"../config/config.go", "../config/listen.go", "../events/bus.go", "../db/db.go",
		"../integrations/oauth.go", "../router/router.go", "../../main.go",
	} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllSubmatch(src, -1) {
			if !declared[string(m[1])] {
				t.Errorf("%s reads %s, which is neither declared in settings.go nor in hiddenSettings", f, m[1])
			}
		}
	}
}

func TestSettingsReportHidesSecrets(t *testing.T) {
	t.Setenv("SERVICE_CLIENT_SECRET", "very-secret-value-123")
	t.Setenv("INTEGRATION_TOKEN_SECRET", "very-secret-s3-key")
	t.Setenv("FINANCE_API_URL", "http://u:p@iag-finance.railway.internal:4000")
	c := config.Config{
		ServiceClientSecret: "very-secret-value-123", IntegrationTokenSecret: "very-secret-s3-key",
		FinanceAPIURL: os.Getenv("FINANCE_API_URL"), FinanceCreditHoldEnabled: true,
	}
	w := httptest.NewRecorder()
	SettingsRegistry(c).Handler()(w, httptest.NewRequest(http.MethodGet, "/v1/admin/settings", nil))
	var rep settings.Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`very-secret|u:p@`).MatchString(w.Body.String()) {
		t.Fatalf("report leaks a secret: %s", w.Body.String())
	}
	for _, v := range rep.Settings {
		if v.Key == "FINANCE_CREDIT_HOLD_ENABLED" && (v.Value != true || v.ConnectsTo != "finance" || !v.Critical) {
			t.Fatalf("FINANCE_CREDIT_HOLD_ENABLED: %+v", v)
		}
		if v.Key == "FINANCE_API_URL" && (v.Value != "http://iag-finance.railway.internal:4000" || v.Source != "deployment") {
			t.Fatalf("FINANCE_API_URL: %+v", v)
		}
	}
}
