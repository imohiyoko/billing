// Package contract は、テストで本当にやり取りしたものが OpenAPI の定義どおりかを確かめる（VERSIONING.md）。
package contract

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const docURL = "contract:///openapi.json"

// Contract は定義。
type Contract struct {
	doc map[string]any
	c   *jsonschema.Compiler
}

// Load は定義を読む。
//
// 定義の約束では知らない項目を無視するが、テストでは知らない項目も落とす。定義に書き忘れた項目を見つけるため。
func Load(t testing.TB, openapi []byte) *Contract {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(openapi))
	if err != nil {
		t.Fatal(err)
	}
	closeObjects(v)
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.AssertContent()
	if err := c.AddResource(docURL, v); err != nil {
		t.Fatal(err)
	}
	return &Contract{v.(map[string]any), c}
}

func closeObjects(v any) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["properties"].(map[string]any); ok {
			v["additionalProperties"] = false
		}
		for _, x := range v {
			closeObjects(x)
		}
	case []any:
		for _, x := range v {
			closeObjects(x)
		}
	}
}

// Operations は "POST /v1/checkout" の形の一覧。
func (c *Contract) Operations() []string {
	var out []string
	for path, item := range c.doc["paths"].(map[string]any) {
		for method := range item.(map[string]any) {
			out = append(out, strings.ToUpper(method)+" "+path)
		}
	}
	slices.Sort(out)
	return out
}

// find は道に合うものの、定義の中の場所。
func (c *Contract) find(method, path string) (map[string]any, string) {
	method = strings.ToLower(method)
	for p, item := range c.doc["paths"].(map[string]any) {
		want, got := strings.Split(p, "/"), strings.Split(path, "/")
		if len(want) != len(got) {
			continue
		}
		ok := true
		for i := range want {
			ok = ok && (want[i] == got[i] || strings.HasPrefix(want[i], "{") && got[i] != "")
		}
		if op, has := item.(map[string]any)[method].(map[string]any); ok && has {
			return op, "/paths/" + strings.ReplaceAll(strings.ReplaceAll(p, "~", "~0"), "/", "~1") + "/" + method
		}
	}
	return nil, ""
}

// Check は 1 回のやり取りを確かめる。受け手が断った要求の形は問わない。
func (c *Contract) Check(method, path string, request []byte, status int, response []byte) error {
	op, at := c.find(method, path)
	if op == nil {
		return fmt.Errorf("%s %s は定義に無い", method, path)
	}
	if status < 300 {
		if _, ok := op["requestBody"]; ok {
			if err := c.validate(at+"/requestBody", request); err != nil {
				return fmt.Errorf("%s %s の要求: %w", method, path, err)
			}
		}
	}
	res, ok := op["responses"].(map[string]any)[fmt.Sprint(status)].(map[string]any)
	if !ok {
		return fmt.Errorf("%s %s の答え %d は定義に無い", method, path, status)
	}
	if _, ok := res["content"]; !ok {
		if len(response) != 0 {
			return fmt.Errorf("%s %s の答え %d に中身がある", method, path, status)
		}
		return nil
	}
	if err := c.validate(fmt.Sprintf("%s/responses/%d", at, status), response); err != nil {
		return fmt.Errorf("%s %s の答え %d: %w", method, path, status, err)
	}
	return nil
}

func (c *Contract) validate(at string, body []byte) error {
	s, err := c.c.Compile(docURL + "#" + at + "/content/application~1json/schema")
	if err != nil {
		return err
	}
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return err
	}
	return s.Validate(v)
}

// Wrap は h とのやり取りのうち、/v1/ の下をすべて確かめる。
func (c *Contract) Wrap(t testing.TB, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			h.ServeHTTP(w, r)
			return
		}
		in, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(in))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if err := c.Check(r.Method, r.URL.Path, in, rec.Code, rec.Body.Bytes()); err != nil {
			t.Errorf("定義と違う: %v", err)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}
