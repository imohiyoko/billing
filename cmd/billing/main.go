// Command billing は決済サービスの Webhook を受け取り、利用権の反映先に送るサーバー。
//
// 設定は環境変数で渡す（README の「設定」）。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/imohiyoko/billing"
	crmwebhook "github.com/imohiyoko/billing/crm/webhook"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/provider/payjp"
	"github.com/imohiyoko/billing/provider/stripe"
	"github.com/imohiyoko/billing/sink/iam"
	"github.com/imohiyoko/billing/sink/webhook"
	"github.com/imohiyoko/billing/store/memory"
	"github.com/imohiyoko/billing/store/postgres"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("billing: exit", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := load(os.Getenv)
	if err != nil {
		return err
	}
	f, err := os.Open(cfg.catalog)
	if err != nil {
		return fmt.Errorf("catalog: %w", err)
	}
	catalog, err := billing.LoadCatalog(f)
	f.Close()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var store billing.Store
	if cfg.databaseURL != "" {
		pg, err := postgres.Open(ctx, cfg.databaseURL)
		if err != nil {
			return err
		}
		defer pg.Close()
		store = pg
	} else {
		logger.Warn("billing: BILLING_DATABASE_URL is not set; using the in-memory store, state is lost on restart")
		store = memory.New()
	}
	svc := &billing.Service{Store: store, Catalog: catalog, Sink: cfg.sink, CRM: cfg.crm, Logger: logger}
	go loop(ctx, svc, logger)

	if cfg.apiKey == "" {
		logger.Warn("billing: BILLING_API_KEY is not set; the checkout API is disabled")
	}
	srv := &http.Server{Addr: cfg.addr, Handler: httpapi.Handler(svc, cfg.providers, httpapi.Options{APIKey: cfg.apiKey, Logger: logger}),
		ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
	}()
	logger.Info("billing: listening", "addr", cfg.addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// loop は解約の期限の処理と、反映先への送信を繰り返す。
func loop(ctx context.Context, svc *billing.Service, logger *slog.Logger) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		if err := svc.Tick(ctx); err != nil {
			logger.Error("billing: tick", "err", err)
		}
		if _, err := svc.Dispatch(ctx); err != nil {
			logger.Error("billing: dispatch", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type config struct {
	addr        string
	databaseURL string
	apiKey      string
	catalog     string
	providers   []billing.Provider
	sink        billing.Sink
	crm         billing.CRM
}

func load(env func(string) string) (config, error) {
	c := config{addr: env("BILLING_ADDR"), catalog: env("BILLING_CATALOG"), databaseURL: env("BILLING_DATABASE_URL"),
		apiKey: env("BILLING_API_KEY")}
	if c.addr == "" {
		c.addr = ":8080"
	}
	if c.catalog == "" {
		return c, errors.New("BILLING_CATALOG is required")
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if s := env("STRIPE_WEBHOOK_SECRET"); s != "" {
		c.providers = append(c.providers, &stripe.Provider{WebhookSecret: s, SecretKey: env("STRIPE_SECRET_KEY"), Client: client})
	}
	if s := env("PAYJP_WEBHOOK_TOKEN"); s != "" {
		c.providers = append(c.providers, &payjp.Provider{WebhookToken: s})
	}
	if len(c.providers) == 0 {
		return c, errors.New("no payment provider: set STRIPE_WEBHOOK_SECRET or PAYJP_WEBHOOK_TOKEN")
	}
	switch kind := env("BILLING_SINK"); kind {
	case "iam":
		base, key := env("IAM_BASE_URL"), env("IAM_API_KEY")
		if base == "" || key == "" {
			return c, errors.New("BILLING_SINK=iam needs IAM_BASE_URL and IAM_API_KEY")
		}
		c.sink = &iam.Sink{BaseURL: base, APIKey: key, Client: client}
	case "webhook":
		u, secret := env("SINK_WEBHOOK_URL"), env("SINK_WEBHOOK_SECRET")
		if u == "" || secret == "" {
			return c, errors.New("BILLING_SINK=webhook needs SINK_WEBHOOK_URL and SINK_WEBHOOK_SECRET")
		}
		c.sink = &webhook.Sink{URL: u, Secret: secret, Client: client}
	case "none":
		c.sink = billing.NopSink{}
	default:
		return c, fmt.Errorf("BILLING_SINK must be iam, webhook or none (got %q)", kind)
	}
	switch kind := env("BILLING_CRM"); kind {
	case "", "none":
	case "webhook":
		u, secret := env("CRM_WEBHOOK_URL"), env("CRM_WEBHOOK_SECRET")
		if u == "" || secret == "" {
			return c, errors.New("BILLING_CRM=webhook needs CRM_WEBHOOK_URL and CRM_WEBHOOK_SECRET")
		}
		c.crm = &crmwebhook.CRM{URL: u, Secret: secret, Client: client}
	default:
		return c, fmt.Errorf("BILLING_CRM must be webhook or none (got %q)", kind)
	}
	return c, nil
}
