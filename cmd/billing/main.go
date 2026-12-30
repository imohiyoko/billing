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
	"strconv"
	"syscall"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/auth/introspection"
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
	meters, err := meterReporters(catalog, cfg.providers)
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
	svc := &billing.Service{Store: store, Catalog: catalog, Sink: cfg.sink, CRM: cfg.crm, Issuer: cfg.issuer, Logger: logger}
	go loop(ctx, svc, logger)
	if len(meters) > 0 {
		go meterLoop(ctx, svc, meters, logger)
	}
	if cfg.reconcileEvery > 0 {
		go reconcileLoop(ctx, svc, cfg, catalog, logger)
	}

	if cfg.apiKey == "" && len(cfg.auths) == 0 {
		logger.Warn("billing: neither BILLING_API_KEY nor BILLING_INTROSPECTION_URL is set; the checkout API is disabled")
	}
	u, err := startUsage(cfg.usage, logger)
	if err != nil {
		return err
	}
	defer u.stop()
	opts := httpapi.Options{APIKey: cfg.apiKey, Authenticators: cfg.auths, Logger: logger, Usage: u.Counter()}
	srv := &http.Server{Addr: cfg.addr, Handler: httpapi.Handler(svc, cfg.providers, opts),
		ReadHeaderTimeout: 10 * time.Second}
	shutdown := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdown <- srv.Shutdown(shut)
	}()
	logger.Info("billing: listening", "addr", cfg.addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// 処理中の呼び出しが終わるのを待ってから、最後のまとめを出す（defer u.stop）
	if err := <-shutdown; err != nil {
		logger.Warn("billing: some requests did not finish before shutdown", "err", err)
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

// reconcileLoop は決済サービスと反映先との突き合わせを定期的に流す。
func reconcileLoop(ctx context.Context, svc *billing.Service, cfg config, catalog *billing.StaticCatalog, logger *slog.Logger) {
	reader, _ := cfg.sink.(billing.SinkReader)
	if len(cfg.listers) == 0 && reader == nil {
		logger.Info("billing: nothing to reconcile (no provider secret key, and the sink cannot be read)")
		return
	}
	t := time.NewTicker(cfg.reconcileEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for _, l := range cfg.listers {
			rep, err := svc.ReconcileProvider(ctx, l)
			logReport(logger, "provider:"+l.Name(), rep, err)
			// 請求書は契約の記録から相手を決めるので、契約の後に見る
			if il, ok := l.(billing.InvoiceLister); ok {
				rep, err := svc.ReconcileInvoices(ctx, il)
				logReport(logger, "invoices:"+l.Name(), rep, err)
			}
			if cl, ok := l.(billing.CreditLister); ok && catalog.SellsCredits(l.Name()) {
				rep, err := svc.ReconcileCredits(ctx, cl)
				logReport(logger, "credits:"+l.Name(), rep, err)
			}
		}
		if reader != nil {
			rep, err := svc.ReconcileSink(ctx, reader)
			logReport(logger, "sink", rep, err)
		}
	}
}

func logReport(logger *slog.Logger, target string, rep billing.ReconcileReport, err error) {
	if err != nil {
		logger.Error("billing: reconcile failed", "target", target, "err", err)
		return
	}
	level := slog.LevelInfo
	if len(rep.Missing) > 0 || len(rep.Errors) > 0 {
		level = slog.LevelWarn
	}
	logger.Log(context.Background(), level, "billing: reconciled", "target", target, "checked", rep.Checked,
		"fixed", rep.Fixed, "missing", rep.Missing, "errors", rep.Errors)
}

type config struct {
	addr        string
	databaseURL string
	apiKey      string
	catalog     string
	providers   []billing.Provider
	sink        billing.Sink
	crm         billing.CRM
	issuer      *billing.Issuer

	auths          []httpapi.Authenticator
	listers        []billing.SubscriptionLister
	reconcileEvery time.Duration
	usage          usageConfig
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
		p := &stripe.Provider{WebhookSecret: s, SecretKey: env("STRIPE_SECRET_KEY"), Client: client}
		if err := loadStripeTax(env, p); err != nil {
			return c, err
		}
		c.providers = append(c.providers, p)
		if p.SecretKey != "" {
			c.listers = append(c.listers, p)
		}
	}
	if s := env("PAYJP_WEBHOOK_TOKEN"); s != "" {
		p := &payjp.Provider{WebhookToken: s, SecretKey: env("PAYJP_SECRET_KEY"), Client: client}
		c.providers = append(c.providers, p)
		if p.SecretKey != "" {
			c.listers = append(c.listers, p)
		}
	}
	if u := env("BILLING_INTROSPECTION_URL"); u != "" {
		a := &introspection.Authenticator{URL: u, ClientID: env("BILLING_INTROSPECTION_CLIENT_ID"),
			ClientSecret: env("BILLING_INTROSPECTION_CLIENT_SECRET"), Audience: env("BILLING_INTROSPECTION_AUDIENCE"), Client: client}
		if a.ClientID == "" || a.ClientSecret == "" || a.Audience == "" {
			return c, errors.New("BILLING_INTROSPECTION_URL needs BILLING_INTROSPECTION_CLIENT_ID, BILLING_INTROSPECTION_CLIENT_SECRET and BILLING_INTROSPECTION_AUDIENCE")
		}
		if v := env("BILLING_MIN_AAL"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 3 {
				return c, fmt.Errorf("BILLING_MIN_AAL must be 0 to 3 (got %q)", v)
			}
			a.MinAAL = n
		}
		c.auths = append(c.auths, a)
	} else if v := env("BILLING_MIN_AAL"); v != "" && v != "0" {
		return c, errors.New("BILLING_MIN_AAL needs BILLING_INTROSPECTION_URL")
	}
	issuer, err := loadIssuer(env)
	if err != nil {
		return c, err
	}
	c.issuer = issuer
	u, err := loadUsage(env)
	if err != nil {
		return c, err
	}
	c.usage = u
	c.reconcileEvery = time.Hour
	if v := env("BILLING_RECONCILE_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return c, fmt.Errorf("BILLING_RECONCILE_INTERVAL must be a duration such as 1h, or 0 to turn it off (got %q)", v)
		}
		c.reconcileEvery = d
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
