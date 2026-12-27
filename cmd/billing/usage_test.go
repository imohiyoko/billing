package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imohiyoko/imohiyoko-go/audit"
	"github.com/imohiyoko/imohiyoko-go/usage"
	"github.com/imohiyoko/imohiyoko-go/usage/baseline"
)

func TestLoadUsage(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if u, err := loadUsage(env(nil)); err != nil || u.format != "" {
		t.Fatalf("default must be off: %+v %v", u, err)
	}
	if u, err := loadUsage(env(map[string]string{"BILLING_USAGE": "off"})); err != nil || u.format != "" {
		t.Fatalf("off: %+v %v", u, err)
	}
	full := map[string]string{"BILLING_USAGE": "ocsf", "BILLING_USAGE_PREFIX_KEY": "/k", "BILLING_USAGE_DETECTOR_DIR": "/d",
		"BILLING_USAGE_DETECTOR_KEY": "/dk"}
	if u, err := loadUsage(env(full)); err != nil || u.format != "ocsf" || u.detectorDir != "/d" {
		t.Fatalf("full: %+v %v", u, err)
	}
	for name, m := range map[string]map[string]string{
		"bad format":           {"BILLING_USAGE": "csv", "BILLING_USAGE_PREFIX_KEY": "/k"},
		"no prefix key":        {"BILLING_USAGE": "json"},
		"detector without key": {"BILLING_USAGE": "json", "BILLING_USAGE_PREFIX_KEY": "/k", "BILLING_USAGE_DETECTOR_DIR": "/d"},
		"detector while off":   {"BILLING_USAGE_DETECTOR_DIR": "/d", "BILLING_USAGE_DETECTOR_KEY": "/dk"},
	} {
		if _, err := loadUsage(env(m)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// まとめは OCSF で出力先に書かれ、検知はいつもの値を呼び出し元ごとに残す。
func TestStartUsageWritesRollupsAndBaseline(t *testing.T) {
	dir := t.TempDir()
	cfg := usageConfig{format: "ocsf", file: filepath.Join(dir, "usage.jsonl"), prefixKey: filepath.Join(dir, "prefix.key"),
		detectorDir: filepath.Join(dir, "baseline"), detectorKey: filepath.Join(dir, "baseline.key")}
	u, err := startUsage(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx := audit.WithSubject(context.Background(), audit.Subject{Actor: audit.Actor{Type: audit.ActorServiceAccount, ID: "sa_crm"}})
	u.Counter().Add(ctx, usage.Call{Operation: "POST /v1/checkout"})
	u.stop()

	b, err := os.ReadFile(cfg.file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "POST /v1/checkout") || !strings.Contains(string(b), "sa_crm") {
		t.Fatalf("usage output: %s", b)
	}
	// 呼び出し元のいつもの値が残っている（次の枠で比べる相手）
	b, err = baseline.DirStore{Dir: cfg.detectorDir}.Load(context.Background(), "a:service_account:sa_crm")
	if err != nil || len(b) == 0 {
		t.Fatalf("baseline of sa_crm: %d bytes, %v", len(b), err)
	}

	var off *usageRun // 無効なら nil のまま呼べる
	off.stop()
	if off.Counter() != nil {
		t.Fatal("nil run must have no counter")
	}
}
