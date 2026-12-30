package httpapi_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/imohiyoko/billing"
	"github.com/imohiyoko/billing/httpapi"
	"github.com/imohiyoko/billing/internal/contract"
)

// handler は httpapi.Handler の、やり取りをすべて api/openapi.json と照らすもの。
func handler(t *testing.T, svc *billing.Service, providers []billing.Provider, opts httpapi.Options) http.Handler {
	t.Helper()
	return load(t).Wrap(t, httpapi.Handler(svc, providers, opts))
}

func load(t *testing.T) *contract.Contract {
	t.Helper()
	b, err := os.ReadFile("../api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	return contract.Load(t, b)
}

// 定義と、実際に受ける口が同じ。口の一覧は、重要度の表（TestSensitivityCoversRoutes が漏れを見つける）から取る。
func TestContractCoversRoutes(t *testing.T) {
	var routes []string
	for op := range httpapi.Sensitivity {
		routes = append(routes, op)
	}
	slices.Sort(routes)
	if got := load(t).Operations(); !slices.Equal(got, routes) {
		t.Errorf("定義 = %q\n口 = %q", got, routes)
	}
	h := httpapi.Handler(&billing.Service{}, nil, httpapi.Options{APIKey: "key"})
	for _, op := range load(t).Operations() {
		method, path, _ := strings.Cut(op, " ")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, strings.ReplaceAll(path, "{id}", "x"), nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d", op, w.Code)
		}
	}
}
