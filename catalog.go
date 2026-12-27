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
	m map[[2]string]string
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
	c := &StaticCatalog{m: map[[2]string]string{}}
	for i, p := range f.Prices {
		if p.Provider == "" || p.Price == "" || p.Plan == "" {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: provider, price and plan are required", i)
		}
		k := [2]string{p.Provider, p.Price}
		if _, dup := c.m[k]; dup {
			return nil, fmt.Errorf("billing: catalog: prices[%d]: duplicate %s %s", i, p.Provider, p.Price)
		}
		c.m[k] = p.Plan
	}
	return c, nil
}

// Plan は Catalog を満たす。
func (c *StaticCatalog) Plan(provider, priceID string) (string, bool) {
	p, ok := c.m[[2]string{provider, priceID}]
	return p, ok
}
