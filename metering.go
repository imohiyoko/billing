package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// 使った量での課金（従量課金）。
//
// 連携先が API の呼び出しごとの使用量を報告し（RecordUsage）、billing が操作ごとの重みで単位数に直して記録する。
// 記録は 1 分ごとの報告（MeterReport）にまとめ、決済サービスのメーターに送る（ReportMeters）。単価・無料分・請求は
// 決済サービスの従量の価格に任せる。前払いのクレジットがあれば先に使い、足りない分だけを送る（credit.go）。

// Operation は使用量を数える操作。1 回につき Units 単位を、メーター Meter に足す。
type Operation struct {
	Name  string
	Meter string
	Units int64
}

// MeterCatalog は、従量の価格と操作の重みも引ける Catalog。
type MeterCatalog interface {
	// UsagePlan は決済サービス provider の価格 priceID が、どのプランの、どのメーターの従量の価格かを返す。
	UsagePlan(provider, priceID string) (planID, meter string, ok bool)
	// UsagePrice はプランの従量の価格とメーターを返す。無ければ ErrNoUsagePrice、1 つに決まらなければほかの誤り。
	UsagePrice(provider, planID string) (priceID, meter string, err error)
	// Operation は操作の重みを返す。
	Operation(name string) (Operation, bool)
}

// ErrNoUsagePrice はプランに従量の価格が無い。
var ErrNoUsagePrice = errors.New("billing: plan has no usage price")

// 使用量の報告を受ける範囲。
const (
	// MaxUsageAge より前に使った分は受けない（決済サービスが受け付ける 35 日より少し短くし、送る時間を残す）。
	MaxUsageAge = 34 * 24 * time.Hour
	// MaxUsageSkew より先の時刻は受けない。
	MaxUsageSkew = 5 * time.Minute
	// MaxUsageQuantity は 1 件の回数の上限、MaxOperationUnits は操作の重みの上限。
	MaxUsageQuantity  = 1_000_000
	MaxOperationUnits = 1_000_000
	// MaxUsageBatch は 1 回に受ける件数の上限。
	MaxUsageBatch = 100
	// maxUsageID は event_id の長さの上限。
	maxUsageID = 200
)

// UsageInput は連携先が報告する使用量 1 件。
type UsageInput struct {
	EventID    string // 連携先が付ける ID。同じ Org の同じ ID は 1 回だけ数える
	OrgID      string
	Operation  string
	Quantity   int64     // 回数。0 なら 1
	OccurredAt time.Time // 使った時刻。ゼロ値なら受け取った時刻
}

// UsageStatus は使用量 1 件の受け付けの結果。
type UsageStatus string

const (
	UsageRecorded  UsageStatus = "recorded"
	UsageDuplicate UsageStatus = "duplicate" // 同じ ID をもう数えてある
	UsageRejected  UsageStatus = "rejected"  // 数えていない（Reason）
)

// 使用量を数えなかった理由。
const (
	UsageUnknownOperation = "unknown_operation" // 操作の重みが設定に無い
	UsageNoSubscription   = "no_subscription"   // Org に、そのメーターの従量の価格を持つ契約も、クレジットも無い
	UsageTooOld           = "too_old"
	UsageInFuture         = "in_future"
)

// UsageResult は使用量 1 件の受け付けの結果。
type UsageResult struct {
	EventID string
	Status  UsageStatus
	Reason  string // UsageRejected のとき
	Units   int64  // UsageRecorded のとき、足した単位数
	// CreditUnits は Units のうちクレジットで払った分、UncoveredUnits はクレジットが足りず、後払いにもできなかった分（請求しない）。
	// 残りは後払い
	CreditUnits    int64
	UncoveredUnits int64
}

// MeterEvent は使用量の記録 1 件。単位数は受け取ったときの重みで決め、後で重みを変えても変わらない。
type MeterEvent struct {
	OrgID          string
	EventID        string
	SubscriptionID string // クレジットで足りない分を後払いにする契約（billing の契約 ID）。無ければ空
	Meter          string
	Operation      string
	Quantity       int64
	Units          int64
	OccurredAt     time.Time

	// CreditSubscriptions は、プランの無料分を充ててよい契約（使ったときに使えたもの）。記録はしない
	CreditSubscriptions []string
}

// MeterEventResult は使用量 1 件の記録の結果。
type MeterEventResult struct {
	Added       bool  // もう記録があれば false
	CreditUnits int64 // クレジットで払った単位数
}

// MeterReport は決済サービスのメーターに送る報告 1 件（同じ契約・メーター・1 分の使用量の合計）。
type MeterReport struct {
	ID             string // 決済サービスに渡す識別子。同じ報告は何度送っても 1 回だけ数えられる
	SubscriptionID string
	Meter          string
	Units          int64
	// OccurredAt はまとめた中で最も新しい使用の時刻。契約の始まりより前の時刻にならないように、分の頭にはしない
	OccurredAt time.Time
	// MaybeSentAt は、届いたかもしれない最初の送信の時刻。はっきり断られた送信しか無ければ nil
	MaybeSentAt *time.Time
}

// ReportState は報告の状態。
type ReportState string

const (
	ReportPending ReportState = "pending" // 送っていない。送り直す
	ReportSent    ReportState = "sent"
	ReportDead    ReportState = "dead" // 送り直さない。人が見る
)

// MeterSubscriptionFilter は従量の価格を持つ契約を探す条件。空の項目は問わない（Meter は要る）。
type MeterSubscriptionFilter struct {
	Meter      string
	OrgID      string
	Provider   string
	CustomerID string
}

// MeterTotalFilter は使用量の合計の条件。From 以後、To より前に使った分。
type MeterTotalFilter struct {
	OrgID    string
	From, To time.Time
}

// MeterTotal は操作ごとの使用量の合計。
type MeterTotal struct {
	Meter          string
	Operation      string
	Quantity       int64
	Units          int64
	CreditUnits    int64 // Units のうち、クレジットで払った分
	UncoveredUnits int64 // Units のうち、クレジットが足りず、後払いにもできなかった分
	SentUnits      int64 // Units のうち、決済サービスに送り終えた分
	DeadUnits      int64 // Units のうち、送れずに人が見る必要がある分
}

// MeterStore は使用量の記録と、決済サービスに送る報告を持つ。
type MeterStore interface {
	// MeterSubscriptions は従量の価格を持つ契約を ID の順に返す（終えた契約も含む。Refs は持たない）。
	MeterSubscriptions(ctx context.Context, f MeterSubscriptionFilter) ([]Subscription, error)
	// AddMeterEvents は使用量をまとめて 1 つのトランザクションで記録し、クレジットを AllocateCredits で充てる。
	// (OrgID, EventID) がもうあるものは記録も充当もしない。結果は evs と同じ順に返す。
	AddMeterEvents(ctx context.Context, evs []MeterEvent) ([]MeterEventResult, error)
	// BuildMeterReports は before より前に使った分で、まだ報告に入っていない使用量の後払いの分を、契約・メーター・分ごとの報告にまとめる。
	// 1 件の使用量は 1 つの報告にだけ入る。
	BuildMeterReports(ctx context.Context, before time.Time) error
	// ClaimMeterReports は送る報告を limit 件まで取り出す。取り出した報告は lease の間ほかから取り出せない。
	// 取り出すと同時に、届いたかもしれない時刻（MaybeSentAt）を、まだ無ければ今にする。返す値は取り出す前のもの。
	ClaimMeterReports(ctx context.Context, lease time.Duration, limit int) ([]MeterReport, error)
	// SettleMeterReport は送った結果を記録する。ReportPending なら Backoff だけ空けて送り直す。maybeSentAt は次に残す値。
	SettleMeterReport(ctx context.Context, id string, state ReportState, maybeSentAt *time.Time, cause string) error
	// MeterTotals は使用量の合計を、メーター・操作の順に返す。
	MeterTotals(ctx context.Context, f MeterTotalFilter) ([]MeterTotal, error)
}

// MeterReporter は従量の価格を持てる決済サービスへの送り口。
type MeterReporter interface {
	Name() string
	// ReportMeter は顧客 customerID の使用量を送る。同じ r.ID がもう届いていれば成功として扱う。
	// 届いていないと分かる失敗は ErrNotDelivered を、やり直しても直らない失敗は Permanent を包んで返す。それ以外の失敗は
	// 届いたかもしれないものとして扱う。
	ReportMeter(ctx context.Context, customerID string, r MeterReport) error
}

// ErrNotDelivered は使用量の報告が決済サービスに届いていない。
var ErrNotDelivered = errors.New("billing: usage report was not delivered")

// MeterResendWindow は、届いたかもしれない報告を送り直してよい長さ。決済サービスが識別子の重複を見分けるのは 24 時間以上
// なので、それより短くする。過ぎたら、二重に請求しないように送り直しを止める。
const MeterResendWindow = 23 * time.Hour

const (
	// meterLease は、取り出した meterBatch 件を送り終えるのに十分な長さ（1 件の待ちは 15 秒まで）
	meterLease = 6 * time.Minute
	meterBatch = 20
)

func (s Subscription) live() bool { return s.Status == StatusActive || s.Status == StatusSuspended }

// usableAt は at に使えた契約かを返す。終えた契約も、終わる直前に使った分が終わった後に届くので、終わるまでの分は含める。
func (s Subscription) usableAt(at time.Time) bool {
	return s.live() || s.Status == StatusEnded && !at.After(s.LastEventAt)
}

// meterSubscription は、at の使用量のうちクレジットで足りない分を後払いにする、メーター meter の従量の契約を選ぶ。
// 使える契約を先に、無ければ at より後に終えた契約を選ぶ。
func meterSubscription(subs []Subscription, meter string, at time.Time) (Subscription, bool) {
	if i := slices.IndexFunc(subs, func(s Subscription) bool { return s.Meter == meter && s.live() }); i >= 0 {
		return subs[i], true
	}
	i := slices.IndexFunc(subs, func(s Subscription) bool { return s.Meter == meter && s.usableAt(at) })
	if i < 0 {
		return Subscription{}, false
	}
	return subs[i], true
}

// RecordUsage は使用量を記録する。結果は in と同じ順に返す。形の誤り（ErrInvalid）があれば 1 件も記録しない。
func (s *Service) RecordUsage(ctx context.Context, in []UsageInput) ([]UsageResult, error) {
	cat, ok := s.Catalog.(MeterCatalog)
	if !ok {
		return nil, fmt.Errorf("%w: catalog has no operations", ErrUnsupported)
	}
	if len(in) == 0 || len(in) > MaxUsageBatch {
		return nil, fmt.Errorf("%w: send 1 to %d events", ErrInvalid, MaxUsageBatch)
	}
	for i, u := range in {
		if u.EventID == "" || len(u.EventID) > maxUsageID || u.OrgID == "" || u.Operation == "" {
			return nil, fmt.Errorf("%w: events[%d]: event_id (up to %d bytes), org_id and operation are required", ErrInvalid, i, maxUsageID)
		}
		if strings.ContainsRune(u.EventID+u.OrgID, 0) {
			return nil, fmt.Errorf("%w: events[%d]: NUL is not allowed", ErrInvalid, i)
		}
		if u.Quantity < 0 || u.Quantity > MaxUsageQuantity {
			return nil, fmt.Errorf("%w: events[%d]: quantity must be between 1 and %d", ErrInvalid, i, MaxUsageQuantity)
		}
	}
	now := s.now()
	out := make([]UsageResult, len(in))
	var evs []MeterEvent
	var at []int // evs の位置から in の位置
	subs := map[string][]Subscription{}
	granted := map[string]bool{}
	for i, u := range in {
		out[i] = UsageResult{EventID: u.EventID, Status: UsageRejected}
		if u.OccurredAt.IsZero() {
			u.OccurredAt = now
		}
		if u.Quantity == 0 {
			u.Quantity = 1
		}
		op, ok := cat.Operation(u.Operation)
		switch {
		case !ok:
			out[i].Reason = UsageUnknownOperation
			continue
		case u.OccurredAt.Before(now.Add(-MaxUsageAge)):
			out[i].Reason = UsageTooOld
			continue
		case u.OccurredAt.After(now.Add(MaxUsageSkew)):
			out[i].Reason = UsageInFuture
			continue
		}
		if _, ok := subs[u.OrgID]; !ok {
			found, err := s.Store.OrgSubscriptions(ctx, u.OrgID)
			if err != nil {
				return nil, err
			}
			subs[u.OrgID] = found
		}
		ev := MeterEvent{OrgID: u.OrgID, EventID: u.EventID, Meter: op.Meter, Operation: op.Name, Quantity: u.Quantity,
			Units: u.Quantity * op.Units, OccurredAt: u.OccurredAt.UTC()}
		for _, sub := range subs[u.OrgID] {
			if !sub.usableAt(u.OccurredAt) {
				continue
			}
			for _, lot := range s.planCredits(sub, op.Meter, u.OccurredAt) {
				if !granted[lot.ID] {
					if _, err := s.Store.GrantCredit(ctx, lot, nil); err != nil {
						return nil, err
					}
					granted[lot.ID] = true
				}
				ev.CreditSubscriptions = append(ev.CreditSubscriptions, sub.ID)
			}
		}
		if sub, ok := meterSubscription(subs[u.OrgID], op.Meter, u.OccurredAt); ok {
			ev.SubscriptionID = sub.ID
		} else if len(ev.CreditSubscriptions) == 0 {
			// クレジットを買ったことがあれば、使い切った後の使用量も記録に残す
			lots, err := s.Store.CreditLots(ctx, u.OrgID, time.Time{})
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(lots, func(l CreditLot) bool { return l.Meter == op.Meter }) {
				out[i].Reason = UsageNoSubscription
				continue
			}
		}
		evs = append(evs, ev)
		at = append(at, i)
	}
	if len(evs) == 0 {
		return out, nil
	}
	added, err := s.Store.AddMeterEvents(ctx, evs)
	if err != nil {
		return nil, err
	}
	for j, i := range at {
		out[i].Status = UsageDuplicate
		if added[j].Added {
			out[i].Status, out[i].Units, out[i].CreditUnits = UsageRecorded, evs[j].Units, added[j].CreditUnits
			if evs[j].SubscriptionID == "" {
				out[i].UncoveredUnits = evs[j].Units - added[j].CreditUnits
			}
		}
	}
	return out, nil
}

// ReportMeters は記録した使用量をまとめ、決済サービスに送る。送る報告が無くなるまで続け、送り終えた数を返す。
func (s *Service) ReportMeters(ctx context.Context, reporters map[string]MeterReporter) (int, error) {
	// 今の分はまだ増えるので、終わった分だけをまとめる
	if err := s.Store.BuildMeterReports(ctx, s.now().Truncate(time.Minute)); err != nil {
		return 0, err
	}
	sent := 0
	for ctx.Err() == nil {
		reports, err := s.Store.ClaimMeterReports(ctx, meterLease, meterBatch)
		if err != nil || len(reports) == 0 {
			return sent, err
		}
		for _, r := range reports {
			ok, err := s.reportMeter(ctx, reporters, r)
			if err != nil {
				return sent, err
			}
			if ok {
				sent++
			}
		}
	}
	return sent, ctx.Err()
}

func (s *Service) reportMeter(ctx context.Context, reporters map[string]MeterReporter, r MeterReport) (bool, error) {
	claimed := s.now()
	err := s.sendMeter(ctx, reporters, r)
	state, maybe, cause := ReportSent, r.MaybeSentAt, ""
	var perm *PermanentError
	switch {
	case err == nil:
	case errors.As(err, &perm):
		state = ReportDead
	case errors.Is(err, ErrNotDelivered):
		state = ReportPending // 前の送信が届いたかもしれないなら、その時刻は残す
	default:
		state = ReportPending
		if maybe == nil {
			maybe = &claimed
		}
	}
	if err != nil {
		cause = err.Error()
		log := s.log().Warn
		if state == ReportDead || errors.Is(err, errMeterShared) {
			log = s.log().Error
		}
		log("billing: usage report was not sent", "state", state, "report", r.ID, "subscription", r.SubscriptionID,
			"meter", r.Meter, "units", r.Units, "err", err)
	}
	return state == ReportSent, s.Store.SettleMeterReport(ctx, r.ID, state, maybe, cause)
}

// errMeterShared は、1 人の顧客に同じメーターの契約が 2 つ以上ある。メーターは顧客ごとに数えるので、送るとどの契約にも
// 請求される。契約を 1 つにするまで送らない。
var errMeterShared = fmt.Errorf("%w: the customer has two or more subscriptions on the same meter", ErrNotDelivered)

func (s *Service) sendMeter(ctx context.Context, reporters map[string]MeterReporter, r MeterReport) error {
	if r.MaybeSentAt != nil && s.now().Sub(*r.MaybeSentAt) > MeterResendWindow {
		return Permanent(fmt.Errorf("billing: usage report may have been delivered at %s; check the meter by hand",
			r.MaybeSentAt.UTC().Format(time.RFC3339)))
	}
	sub, ok, err := s.Store.Subscription(ctx, r.SubscriptionID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotDelivered, err)
	}
	if !ok || sub.CustomerID == "" {
		return Permanent(fmt.Errorf("billing: %s has no customer", r.SubscriptionID))
	}
	rep, ok := reporters[sub.Provider]
	if !ok {
		return fmt.Errorf("%w: %s cannot receive usage", ErrNotDelivered, sub.Provider)
	}
	n, err := s.liveOnMeter(ctx, sub.Provider, sub.CustomerID, r.Meter)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotDelivered, err)
	}
	if n > 1 {
		return errMeterShared
	}
	return rep.ReportMeter(ctx, sub.CustomerID, r)
}

// liveOnMeter は決済サービスの顧客が持つ、メーターの従量の価格が付いた使える契約の数を返す。
func (s *Service) liveOnMeter(ctx context.Context, provider, customerID, meter string) (int, error) {
	subs, err := s.Store.MeterSubscriptions(ctx, MeterSubscriptionFilter{Meter: meter, Provider: provider, CustomerID: customerID})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sub := range subs {
		if sub.live() {
			n++
		}
	}
	return n, nil
}
