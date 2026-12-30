package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/store/memory"
	"github.com/imohiyoko/billing/store/storetest"
)

func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T, c *storetest.Clock) billing.Store {
		s := memory.New()
		s.Now = c.Now
		return s
	})
}

// 決済サービスは同じ識別子の報告を黙って捨てるので、起動し直した後（空の Store）の報告も、前と違う識別子にする。
func TestMeterReportIDsDifferAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	report := func() string {
		s := memory.New()
		at := time.Now().Add(-time.Hour)
		if _, err := s.AddMeterEvents(ctx, []billing.MeterEvent{{OrgID: "org_1", EventID: "e1", SubscriptionID: "stripe:sub_1", Meter: "m",
			Operation: "op", Quantity: 1, Units: 1, OccurredAt: at}}); err != nil {
			t.Fatal(err)
		}
		if err := s.BuildMeterReports(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		got, err := s.ClaimMeterReports(ctx, time.Minute, 10)
		if err != nil || len(got) != 1 {
			t.Fatalf("reports = %+v %v", got, err)
		}
		return got[0].ID
	}
	if a, b := report(), report(); a == b {
		t.Fatalf("both reports are %q", a)
	}
}
