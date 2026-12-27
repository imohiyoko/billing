package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/imohiyoko-go/usage"
	"github.com/imohiyoko/imohiyoko-go/usage/baseline"
)

// usageConfig は購入の入り口の API の呼び出しのまとめと、使い方の変化の検知の設定。既定はどちらもオフ。
type usageConfig struct {
	format      string // ocsf か json。空ならオフ
	file        string // 空なら標準出力
	prefixKey   string
	detectorDir string // 空なら検知しない
	detectorKey string
}

func loadUsage(env func(string) string) (usageConfig, error) {
	u := usageConfig{format: env("BILLING_USAGE"), file: env("BILLING_USAGE_FILE"), prefixKey: env("BILLING_USAGE_PREFIX_KEY"),
		detectorDir: env("BILLING_USAGE_DETECTOR_DIR"), detectorKey: env("BILLING_USAGE_DETECTOR_KEY")}
	switch u.format {
	case "", "off":
		if u.detectorDir != "" {
			return u, errors.New("BILLING_USAGE_DETECTOR_DIR needs BILLING_USAGE=ocsf or json")
		}
		u.format = ""
		return u, nil
	case "ocsf", "json":
	default:
		return u, fmt.Errorf("BILLING_USAGE must be ocsf, json or off (got %q)", u.format)
	}
	if u.prefixKey == "" {
		return u, errors.New("BILLING_USAGE needs BILLING_USAGE_PREFIX_KEY (a key file, created on the first start)")
	}
	if u.detectorDir != "" && u.detectorKey == "" {
		return u, errors.New("BILLING_USAGE_DETECTOR_DIR needs BILLING_USAGE_DETECTOR_KEY (a key file, created on the first start)")
	}
	return u, nil
}

// usageRun は呼び出しのまとめ。stop で最後の枠を出して止める。
type usageRun struct {
	counter *usage.Counter
	cancel  context.CancelFunc
	done    chan struct{}
	file    io.Closer
	logger  *slog.Logger
}

// startUsage は設定が有効なら、まとめを数え始める。無効なら nil（stop と Counter は nil でも呼べる）。
func startUsage(cfg usageConfig, logger *slog.Logger) (u *usageRun, err error) {
	if cfg.format == "" {
		return nil, nil
	}
	key, err := usage.LoadOrCreateKey(cfg.prefixKey)
	if err != nil {
		return nil, fmt.Errorf("BILLING_USAGE_PREFIX_KEY: %w", err)
	}
	var w io.Writer = os.Stdout
	var file io.Closer
	if cfg.file != "" {
		f, err := os.OpenFile(cfg.file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
		if err != nil {
			return nil, fmt.Errorf("BILLING_USAGE_FILE: %w", err)
		}
		w, file = f, f
		defer func() {
			if err != nil {
				f.Close()
			}
		}()
	}
	var sink usage.Sink = usage.NewOCSFWriter(w)
	if cfg.format == "json" {
		sink = usage.NewWriter(w)
	}
	if cfg.detectorDir != "" {
		dkey, err := usage.LoadOrCreateKey(cfg.detectorKey)
		if err != nil {
			return nil, fmt.Errorf("BILLING_USAGE_DETECTOR_KEY: %w", err)
		}
		d, err := baseline.New(baseline.DirStore{Dir: cfg.detectorDir}, dkey, baseline.Config{Sensitivity: httpapi.SensitivityCatalog().Lookup})
		if err != nil {
			return nil, err
		}
		sink = usage.Tee(sink, baseline.Sink{Detector: d, OnFinding: findingWriter(w, logger)})
	}
	c, err := usage.New(httpapi.UsageService, sink, usage.Options{PrefixKey: key})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	u = &usageRun{counter: c, cancel: cancel, done: make(chan struct{}), file: file, logger: logger}
	go func() {
		defer close(u.done)
		c.Run(ctx, func(err error) { logger.Warn("billing: usage", "err", err) })
	}()
	return u, nil
}

// stopTimeout は、止めるときに最後の枠を書き終えるのを待つ時間。
var stopTimeout = 15 * time.Second

// stop は最後の枠を出し、ファイルを閉じる。書き終わらなければ stopTimeout で諦める（その枠は失う）。
func (u *usageRun) stop() {
	if u == nil {
		return
	}
	u.cancel()
	select {
	case <-u.done:
	case <-time.After(stopTimeout):
		u.logger.Warn("billing: usage: stopping before the last rollup was written", "timeout", stopTimeout)
	}
	if u.file != nil {
		u.file.Close()
	}
}

// Counter は httpapi に渡すもの（無効なら nil）。
func (u *usageRun) Counter() *usage.Counter {
	if u == nil {
		return nil
	}
	return u.counter
}

// findingWriter は見つけた変化を、ログと、まとめと同じ出力（OCSF の Detection Finding を 1 行）に出す。
// 呼び出し元はサービスアカウントや連携先なので、IAM には知らせない（答える本人がいない）。
func findingWriter(w io.Writer, logger *slog.Logger) func(context.Context, baseline.Finding) error {
	var mu sync.Mutex
	return func(_ context.Context, f baseline.Finding) error {
		logger.Warn("billing: a caller is using the API differently than usual",
			"actor_type", f.Actor.Type, "actor", f.Actor.ID, "org", f.OrgID,
			"level", f.Level.String(), "previous", f.Previous.String(),
			"reasons", f.Reasons, "new", f.New, "calls", f.Calls, "cold_start", f.ColdStart)
		b, err := json.Marshal(baseline.OCSF(f))
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		_, err = w.Write(append(b, '\n'))
		return err
	}
}
