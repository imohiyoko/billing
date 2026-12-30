package main

import (
	"strings"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	base := map[string]string{"BILLING_CATALOG": "c.json", "STRIPE_WEBHOOK_SECRET": "whsec", "BILLING_SINK": "none"}

	c, err := load(env(base))
	if err != nil || c.addr != ":8080" || len(c.providers) != 1 || len(c.listers) != 0 || c.reconcileEvery != time.Hour {
		t.Fatalf("%+v %v", c, err)
	}
	withKeys := map[string]string{"STRIPE_SECRET_KEY": "rk", "PAYJP_WEBHOOK_TOKEN": "whook", "PAYJP_SECRET_KEY": "sk",
		"BILLING_RECONCILE_INTERVAL": "0", "BILLING_INTROSPECTION_URL": "https://iam/oauth2/introspect",
		"BILLING_INTROSPECTION_CLIENT_ID": "billing", "BILLING_INTROSPECTION_CLIENT_SECRET": "s",
		"BILLING_INTROSPECTION_AUDIENCE": "https://billing.example"}
	for k, v := range base {
		withKeys[k] = v
	}
	c, err = load(env(withKeys))
	if err != nil || len(c.listers) != 2 || c.reconcileEvery != 0 || len(c.auths) != 1 {
		t.Fatalf("with keys: %+v %v", c, err)
	}
	for name, change := range map[string][2]string{
		"no catalog":                   {"BILLING_CATALOG", ""},
		"no provider":                  {"STRIPE_WEBHOOK_SECRET", ""},
		"bad sink":                     {"BILLING_SINK", "nope"},
		"iam without key":              {"BILLING_SINK", "iam"},
		"webhook no setup":             {"BILLING_SINK", "webhook"},
		"crm no setup":                 {"BILLING_CRM", "webhook"},
		"bad crm":                      {"BILLING_CRM", "salesforce"},
		"bad interval":                 {"BILLING_RECONCILE_INTERVAL", "hourly"},
		"bad min aal":                  {"BILLING_MIN_AAL", "4"},
		"introspection without client": {"BILLING_INTROSPECTION_URL", "https://iam/oauth2/introspect"},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		m[change[0]] = change[1]
		if _, err := load(env(m)); err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.TrimSpace(err.Error()) == "" {
			t.Errorf("%s: empty error", name)
		}
	}
}
