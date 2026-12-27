package contracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestSpecHashMatchesFrozenContract(t *testing.T) {
	if got, want := SpecHash, "dc322d18334ee750"; got != want {
		t.Fatalf("SpecHash = %s, want %s", got, want)
	}
	canonical := strings.TrimSuffix(string(OpenAPI), "\n")
	sum := sha256.Sum256([]byte(canonical))
	if got, want := hex.EncodeToString(sum[:])[:16], SpecHash; got != want {
		t.Fatalf("computed hash %s != SpecHash %s", got, want)
	}
}

func TestOpenAPIIsValidJSONAndContainsRemovedRoutesFromBaseline(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(OpenAPI, &doc); err != nil {
		t.Fatalf("openapi.json is not valid JSON: %v", err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatal("openapi.json has no paths")
	}
	for _, route := range RemovedRoutes {
		if _, ok := paths[route.Path]; !ok {
			t.Errorf("baseline spec missing removed route %s %s", route.Method, route.Path)
		}
	}
}

func TestRemovedRoutesAndEnvAreComplete(t *testing.T) {
	if len(RemovedRoutes) != 121 {
		t.Fatalf("RemovedRoutes = %d entries, want 121", len(RemovedRoutes))
	}
	seen := map[string]bool{}
	for _, r := range RemovedRoutes {
		key := r.Method + " " + r.Path
		if seen[key] {
			t.Errorf("duplicate removed route %s", key)
		}
		seen[key] = true
		if r.OperationID == "" {
			t.Errorf("removed route %s has no operation id", key)
		}
	}
	for _, env := range RemovedEnvVars {
		if !strings.HasPrefix(env, "MOVIECLAW_") && !strings.HasPrefix(env, "PLUGIN_") {
			t.Errorf("unexpected removed env name %q", env)
		}
	}
}

func TestWasmPluginSchemaExtension(t *testing.T) {
	if strings.Contains(WasmPluginSchema, "plugin_callback") || strings.Contains(WasmPluginSchema, "plugin_data") {
		t.Fatal("M5 wasm plugin schema must not reuse legacy plugin tables")
	}
	for _, table := range WasmPluginTables {
		if !strings.Contains(WasmPluginSchema, "CREATE TABLE IF NOT EXISTS "+table+" ") {
			t.Errorf("wasm plugin schema missing table %s", table)
		}
	}
}

func TestSchemaBaselineHeader(t *testing.T) {
	for _, want := range []string{
		"Alembic head: c4e8a1d7f293",
		"Domain tables: 82",
		"CREATE VIRTUAL TABLE library_search_fts USING fts5(name_tokens);",
		"INSERT INTO alembic_version (version_num) VALUES ('c4e8a1d7f293');",
	} {
		if !strings.Contains(SchemaBaseline, want) {
			t.Errorf("schema baseline missing %q", want)
		}
	}
}
