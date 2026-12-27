package billing

import (
	"context"
	"time"
)

// CRMEventType は営業側に送る契約の出来事の種類。
type CRMEventType string

const (
	CRMStarted   CRMEventType = "subscription.started"
	CRMChanged   CRMEventType = "subscription.changed" // シート数かプランが変わった
	CRMSuspended CRMEventType = "subscription.suspended"
	CRMResumed   CRMEventType = "subscription.resumed"
	CRMEnded     CRMEventType = "subscription.ended"
)

// CRMEvent は営業側に送る契約の出来事。営業側の取引先・商談を特定できるように、外部の ID を添える。
type CRMEvent struct {
	ID               string // 冪等にするためのキー
	Type             CRMEventType
	OccurredAt       time.Time
	Subscription     string // billing の契約 ID
	OrgID            string
	PayerOrgID       string
	PlanID           string
	Seats            int
	MachineSeats     int           // 買い足したサービスアカウントの枠の数
	CustomerRefs     []ExternalRef // 送るときの顧客の外部の ID
	SubscriptionRefs []ExternalRef // 送るときの契約の外部の ID
}

// CRM は営業側（Salesforce や自前の CRM）のアダプタ。Notify は同じ ID を何度受けても結果が同じになるようにする。
// やり直しても直らない失敗は Permanent で包んで返す。
type CRM interface {
	Notify(ctx context.Context, ev CRMEvent) error
}

// crmOps は利用権の操作から、営業側に送る出来事を作る。プランの付け替え（付ける + 終える）は 1 つの変更にまとめる。
func crmOps(ops []Op) []Op {
	var grant, end bool
	for _, op := range ops {
		grant = grant || op.Kind == OpGrant
		end = end || op.Kind == OpEnd
	}
	var out []Op
	add := func(src Op, t CRMEventType) {
		src.Dest, src.Kind = DestCRM, OpKind(t)
		out = append(out, src)
	}
	for _, op := range ops {
		switch op.Kind {
		case OpGrant:
			if end {
				add(op, CRMChanged)
			} else {
				add(op, CRMStarted)
			}
		case OpEnd:
			if !grant {
				add(op, CRMEnded)
			}
		case OpSetSeats:
			add(op, CRMChanged)
		case OpSuspend:
			add(op, CRMSuspended)
		case OpResume:
			add(op, CRMResumed)
		}
	}
	return out
}

// notifyCRM は営業側への操作 op を、送るときの外部の ID を添えて送る。
func (s *Service) notifyCRM(ctx context.Context, op Op) error {
	ev := CRMEvent{ID: op.Key, Type: CRMEventType(op.Kind), OccurredAt: op.CreatedAt, Subscription: op.SourceRef,
		OrgID: op.OrgID, PayerOrgID: op.PayerOrgID, PlanID: op.PlanID, Seats: op.Seats,
		MachineSeats: op.MachineSeats}
	if sub, ok, err := s.Store.Subscription(ctx, op.SourceRef); err != nil {
		return err
	} else if ok {
		ev.SubscriptionRefs = sub.Refs
		if ev.PayerOrgID == "" {
			ev.PayerOrgID = sub.PayerOrgID
		}
	}
	if ev.PayerOrgID != "" {
		c, _, err := s.Store.Customer(ctx, ev.PayerOrgID)
		if err != nil {
			return err
		}
		ev.CustomerRefs = c.Refs
	}
	return s.CRM.Notify(ctx, ev)
}
