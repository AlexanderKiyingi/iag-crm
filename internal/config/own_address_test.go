package config

import (
	"slices"
	"testing"
)

func TestUpstreamsAtOwnAddress(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("PUBLIC_API_URL", "https://iag-crm-production.up.railway.app")
	t.Setenv("DMS_API_URL", "http://iag-dms.railway.internal:4010")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := c.UpstreamsAtOwnAddress(); got != nil {
		t.Errorf("off Railway: %v", got)
	}
	t.Setenv("RAILWAY_PUBLIC_DOMAIN", "iag-crm-production.up.railway.app")
	got := c.UpstreamsAtOwnAddress()
	if !slices.Contains(got, "FINANCE_API_URL") || slices.Contains(got, "DMS_API_URL") {
		t.Errorf("got %v, want FINANCE_API_URL and not DMS_API_URL", got)
	}
}
