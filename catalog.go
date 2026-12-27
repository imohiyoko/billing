package billing

import (
	"encoding/json"
	"fmt"
	"io"
)

// StaticCatalog は設定ファイルから読む価格とプランの対応。
//
//	{"prices": [{"provider": "stripe", "price": "price_123", "plan": "pln_docs_pro"}]}
//
// plan は反映先のプランの ID で、billing はただの文字列として扱う。
type StaticCatalog struct {
	m   map[[2]string]string
	rev map[[2]string]string // (provider, plan) -> price。同じプランに価格が 2 つ以上あれば空（決められない）
}

type catalogFile struct {
	Prices []struct {
		Provider string `json:"provider"`
		Price    string `json:"price"`
		Plan     string `json:"plan"`
	} `json:"prices"`
}

// LoadCatalog は r から StaticCatalog を読む。
func LoadCatalog(r io.Reader) (*StaticCatalog, error) {
	var f catalogFile
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("billing: catalog: %w", err)
	}
	c := &StaticCatalog{m: map[[2]string]string{}, rev: map[[2]string]string{}}
	for i, p := range f.Prices {
		if p.Provider == "" || p.Price == "" || p.Plan == "" {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: provider, price and plan are required", i)
		}
		k := [2]string{p.Provider, p.Price}
		if _, dup := c.m[k]; dup {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: duplicate %s %s", i, p.Provider, p.Price)
		}
		c.m[k] = p.Plan
		r := [2]string{p.Provider, p.Plan}
		if _, seen := c.rev[r]; seen {
			c.rev[r] = ""
		} else {
			c.rev[r] = p.Price
		}
	}
	return c, nil
}

// Plan は Catalog を満たす。
func (c *StaticCatalog) Plan(provider, priceID string) (string, bool) {
	p, ok := c.m[[2]string{provider, priceID}]
	return p, ok
}

// Price は PriceCatalog を満たす。同じプランに価格が 2 つ以上あるときは false を返す。
func (c *StaticCatalog) Price(provider, planID string) (string, bool) {
	p := c.rev[[2]string{provider, planID}]
	return p, p != ""
}
