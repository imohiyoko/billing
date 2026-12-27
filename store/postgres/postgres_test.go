package postgres_test

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/postgres"
	"github.com/imohiyoko/billing/store/storetest"
)

var n atomic.Int64

// テストごとに別のスキーマを作り、そこに表を作る。BILLING_TEST_POSTGRES が無ければ飛ばす。
func TestContract(t *testing.T) {
	url := os.Getenv("BILLING_TEST_POSTGRES")
	if url == "" {
		t.Skip("BILLING_TEST_POSTGRES is not set")
	}
	storetest.Run(t, func(t *testing.T, c *storetest.Clock) billing.Store {
		ctx := context.Background()
		schema := fmt.Sprintf("billing_test_%d_%d", os.Getpid(), n.Add(1))
		admin, err := pgxpool.New(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
			t.Fatal(err)
		}
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			pool.Close()
			_, _ = admin.Exec(ctx, "drop schema "+schema+" cascade")
			admin.Close()
		})
		s := &postgres.Store{Pool: pool, Now: c.Now}
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil { // 2 回流しても壊れない
			t.Fatal(err)
		}
		return s
	})
}
