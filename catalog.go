package billing

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
)

// 価格の役割。
const (
	// RoleBase はプランそのものの価格（既定）。数量はシート数。
	RoleBase = "base"
	// RoleMachineSeats はプランに足すサービスアカウントの枠の価格。数量は買い足した枠の数（iam の machine_seats）。
	// 無料枠は iam のプランが持つので、ここでは買い足した分だけを売る。
	RoleMachineSeats = "machine_seats"
	// RoleUsage はプランに足す従量の価格。使った単位数（操作の重みの合計）で請求する。meter が要る。
	RoleUsage = "usage"
)

// StaticCatalog は設定ファイルから読む価格とプランの対応。
//
//	{"prices": [
//	  {"provider": "stripe", "price": "price_123", "plan": "pln_docs_pro"},
//	  {"provider": "stripe", "price": "price_456", "plan": "pln_docs_pro", "role": "machine_seats"},
//	  {"provider": "stripe", "price": "price_789", "plan": "pln_docs_pro", "role": "usage", "meter": "docs_units"}
//	], "operations": [{"operation": "docs.agent.run", "meter": "docs_units", "units": 50}],
//	"plans": [{"plan": "pln_docs_pro", "name": "Docs Pro"}]}
//
// plans は請求書に書くプランの名前で、省ける。plan は反映先のプランの ID で、billing はただの文字列として扱う。role を省いた価格はプランそのもの（base）。
// operations は従量課金で数える操作の重み（1 回あたりの単位数）、meter は決済サービスのメーターの名前（Stripe なら event_name）。
type StaticCatalog struct {
	m     map[[2]string]catalogEntry
	rev   map[[3]string]string // (provider, role, plan) -> price。同じ役割で同じプランに価格が 2 つ以上あれば空（決められない）
	names map[string]string    // plan -> 名前
	ops   map[string]Operation // 操作の名前 -> 重み
}

type catalogEntry struct{ plan, role, meter string }

type catalogFile struct {
	Prices []struct {
		Provider string `json:"provider"`
		Price    string `json:"price"`
		Plan     string `json:"plan"`
		Role     string `json:"role"`
		Meter    string `json:"meter"`
	} `json:"prices"`
	Operations []struct {
		Operation string `json:"operation"`
		Meter     string `json:"meter"`
		Units     int64  `json:"units"`
	} `json:"operations"`
	Plans []struct {
		Plan string `json:"plan"`
		Name string `json:"name"`
	} `json:"plans"`
}

// LoadCatalog は r から StaticCatalog を読む。
func LoadCatalog(r io.Reader) (*StaticCatalog, error) {
	var f catalogFile
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("billing: catalog: %w", err)
	}
	c := &StaticCatalog{m: map[[2]string]catalogEntry{}, rev: map[[3]string]string{}, names: map[string]string{},
		ops: map[string]Operation{}}
	meters := map[string]bool{}
	for i, p := range f.Prices {
		if p.Provider == "" || p.Price == "" || p.Plan == "" {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: provider, price and plan are required", i)
		}
		role := p.Role
		if role == "" {
			role = RoleBase
		}
		if role != RoleBase && role != RoleMachineSeats && role != RoleUsage {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: unknown role %q", i, p.Role)
		}
		if (role == RoleUsage) != (p.Meter != "") {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: meter is required for role %q and only for it", i, RoleUsage)
		}
		if p.Meter != "" {
			meters[p.Meter] = true
		}
		k := [2]string{p.Provider, p.Price}
		if _, dup := c.m[k]; dup {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: duplicate %s %s", i, p.Provider, p.Price)
		}
		c.m[k] = catalogEntry{plan: p.Plan, role: role, meter: p.Meter}
		r := [3]string{p.Provider, role, p.Plan}
		if _, seen := c.rev[r]; seen {
			c.rev[r] = ""
		} else {
			c.rev[r] = p.Price
		}
	}
	for i, o := range f.Operations {
		if o.Operation == "" || o.Units < 1 || o.Units > MaxOperationUnits {
			return nil, fmt.Errorf("billing: catalog: operations[%d]: operation and units (1 to %d) are required", i, MaxOperationUnits)
		}
		if !meters[o.Meter] {
			return nil, fmt.Errorf("billing: catalog: operations[%d]: no usage price has meter %q", i, o.Meter)
		}
		if _, dup := c.ops[o.Operation]; dup {
			return nil, fmt.Errorf("billing: catalog: operations[%d]: duplicate %s", i, o.Operation)
		}
		c.ops[o.Operation] = Operation{Name: o.Operation, Meter: o.Meter, Units: o.Units}
	}
	for i, p := range f.Plans {
		if p.Plan == "" || p.Name == "" {
			return nil, fmt.Errorf("billing: catalog: plans[%d]: plan and name are required", i)
		}
		if _, dup := c.names[p.Plan]; dup {
			return nil, fmt.Errorf("billing: catalog: plans[%d]: duplicate %s", i, p.Plan)
		}
		c.names[p.Plan] = p.Name
	}
	return c, nil
}

// PlanName はプランの名前を返す（設定に無ければ false）。
func (c *StaticCatalog) PlanName(planID string) (string, bool) {
	n, ok := c.names[planID]
	return n, ok
}

// Plan は Catalog を満たす。プランそのものの価格（base）だけを引く。
func (c *StaticCatalog) Plan(provider, priceID string) (string, bool) {
	e, ok := c.m[[2]string{provider, priceID}]
	return e.plan, ok && e.role == RoleBase
}

// MachinePlan は MachineCatalog を満たす。サービスアカウントの枠の価格（machine_seats）だけを引く。
func (c *StaticCatalog) MachinePlan(provider, priceID string) (string, bool) {
	e, ok := c.m[[2]string{provider, priceID}]
	return e.plan, ok && e.role == RoleMachineSeats
}

// Price は PriceCatalog を満たす。同じプランに価格が 2 つ以上あるときは false を返す。
func (c *StaticCatalog) Price(provider, planID string) (string, bool) {
	p := c.rev[[3]string{provider, RoleBase, planID}]
	return p, p != ""
}

// MachinePrice は MachinePriceCatalog を満たす。プランのサービスアカウントの枠の価格を返す（無いか 2 つ以上あれば false）。
func (c *StaticCatalog) MachinePrice(provider, planID string) (string, bool) {
	p := c.rev[[3]string{provider, RoleMachineSeats, planID}]
	return p, p != ""
}

// UsagePlan は MeterCatalog を満たす。従量の価格（usage）だけを引く。
func (c *StaticCatalog) UsagePlan(provider, priceID string) (planID, meter string, ok bool) {
	e, ok := c.m[[2]string{provider, priceID}]
	if !ok || e.role != RoleUsage {
		return "", "", false
	}
	return e.plan, e.meter, true
}

// UsagePrice は MeterCatalog を満たす。
func (c *StaticCatalog) UsagePrice(provider, planID string) (priceID, meter string, err error) {
	p, ok := c.rev[[3]string{provider, RoleUsage, planID}]
	switch {
	case !ok:
		return "", "", ErrNoUsagePrice
	case p == "":
		return "", "", fmt.Errorf("billing: plan %q has two or more usage prices for %s", planID, provider)
	}
	return p, c.m[[2]string{provider, p}].meter, nil
}

// Operation は MeterCatalog を満たす。
func (c *StaticCatalog) Operation(name string) (Operation, bool) {
	o, ok := c.ops[name]
	return o, ok
}

// UsageProviders は従量の価格がある決済サービスの名前を返す（並びは名前の順）。
func (c *StaticCatalog) UsageProviders() []string {
	var out []string
	for k, e := range c.m {
		if e.role == RoleUsage && !slices.Contains(out, k[0]) {
			out = append(out, k[0])
		}
	}
	slices.Sort(out)
	return out
}
