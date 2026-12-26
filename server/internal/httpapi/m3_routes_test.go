package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/contracts"
)

// TestM3RoutesRegistered ensures every OpenAPI operation in the M3 tag scope is
// actually mounted on the chi router.
func TestM3RoutesRegistered(t *testing.T) {
	app := newAcceptanceTestApp(t)
	mounted := map[string]bool{}
	err := chi.Walk(app.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		mounted[method+" "+route] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m3tags := map[string]bool{
		"sites": true, "downloaders": true, "rule-sets": true, "subscriptions": true,
		"search": true, "extension": true, "push": true,
	}
	removed := map[string]bool{}
	for _, r := range contracts.RemovedRoutes {
		removed[r.Method+" "+r.Path] = true
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(contracts.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for path, item := range spec.Paths {
		for method, raw := range item {
			upper := map[string]string{"get": "GET", "post": "POST", "put": "PUT", "patch": "PATCH", "delete": "DELETE"}[method]
			if upper == "" {
				continue
			}
			var op struct {
				Tags []string `json:"tags"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			inScope := false
			for _, tag := range op.Tags {
				if m3tags[tag] {
					inScope = true
					break
				}
			}
			if !inScope {
				continue
			}
			if removed[upper+" "+path] {
				continue
			}
			checked++
			if !mounted[upper+" "+path] {
				t.Errorf("M3 route not mounted: %s %s", upper, path)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no M3 operations found")
	}
}
