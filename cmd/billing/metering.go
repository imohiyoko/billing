package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/provider/stripe"
)

// meterReporters は従量の価格がある決済サービスに、使用量を送れるものを集める。送れなければ、使った分が請求されないまま
// 溜まるので、起動しない。
func meterReporters(catalog *billing.StaticCatalog, providers []billing.Provider) (map[string]billing.MeterReporter, error) {
	out := map[string]billing.MeterReporter{}
	for _, name := range catalog.UsageProviders() {
		for _, p := range providers {
			if s, ok := p.(*stripe.Provider); ok && name == stripe.Name {
				if s.SecretKey == "" {
					return nil, fmt.Errorf("catalog has usage prices for %s: STRIPE_SECRET_KEY is required", name)
				}
				out[name] = &stripe.Meters{Provider: s}
			}
		}
		if out[name] == nil {
			return nil, fmt.Errorf("catalog has usage prices for %s, which is not configured or cannot bill by usage", name)
		}
	}
	return out, nil
}

// meterLoop は使用量を決済サービスに送り続ける。送る量が多くても利用権の反映を待たせないように、別に回す。
func meterLoop(ctx context.Context, svc *billing.Service, meters map[string]billing.MeterReporter, logger *slog.Logger) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if _, err := svc.ReportMeters(ctx, meters); err != nil && ctx.Err() == nil {
			logger.Error("billing: report usage", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
