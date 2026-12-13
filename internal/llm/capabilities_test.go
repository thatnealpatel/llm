package llm

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func testCatalog(t *testing.T, h http.Handler) (*Catalog, *httptest.Server) {
	t.Helper()
	ts := httptest.NewTestServer(t, h)
	return NewCatalog(ts.Client()), ts
}

func TestLoadCatalogFailsResolution(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	client := server.Client()
	registry, err := NewRegistry(server.URL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if catalog, err := LoadCatalog(t.Context(), registry, client); err == nil || catalog != nil {
		t.Errorf("LoadCatalog = (%v, %v), want (nil, error)", catalog, err)
	}
}

func TestLoadCatalogHonorsContextDeadline(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.MarshalWrite(w, map[string]any{"data": []map[string]any{{"id": "vendor/model"}}})
	}))
	client := server.Client()
	registry, err := NewRegistry(server.URL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	catalog, err := LoadCatalog(ctx, registry, client)
	if catalog != nil {
		t.Errorf("catalog = %v, want nil", catalog)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, context.DeadlineExceeded) = false, want true")
	}
}

func TestCatalogRejectsInvalidDocument(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{"TrailingValue", `{"data":[]} {}`},
		{"Truncated", `{"data":[`},
		{"DuplicateMember", `{"data":[],"data":[]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			catalog, server := testCatalog(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tt.body)
			}))
			if _, err := catalog.catalogFor(t.Context(), server.URL); err == nil {
				t.Errorf("catalogFor error = nil, want invalid document error")
			}
		})
	}
}

func TestLoadCatalogRejectsMissingOpenRouterModel(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.MarshalWrite(w, map[string]any{"data": []map[string]any{}})
	}))
	client := server.Client()
	model := *ORDeepSeekV4Pro0813
	model.URI = server.URL
	caps, err := NewCatalog(client).Capabilities(t.Context(), &model)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(caps.Supported) != 0 {
		t.Errorf("Supported = %v, want empty", caps.Supported)
	}
	registry, err := NewRegistry(server.URL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	catalog, err := LoadCatalog(t.Context(), registry, client)
	if catalog != nil {
		t.Errorf("catalog = %v, want nil", catalog)
	}
	if !errors.Is(err, ErrUnknownModel) {
		t.Errorf("errors.Is(err, ErrUnknownModel) = false, want true")
	}
}

func TestLoadCatalogFetchesSharedEndpointOnce(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		data := make([]map[string]any, 0, len(Models))
		for _, model := range Models {
			if model.Backend == OpenRouter {
				data = append(data, map[string]any{"id": model.ModelID})
			}
		}
		if err := json.MarshalWrite(w, map[string]any{"data": data}); err != nil {
			t.Errorf("encode catalog: %v", err)
		}
	}))
	client := server.Client()
	registry, err := NewRegistry(server.URL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if _, err := LoadCatalog(t.Context(), registry, client); err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	if got, want := requests.Load(), int32(1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

func TestLoadCatalogReturnsImmutableMemoryLookup(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		data := make([]map[string]any, 0, len(Models))
		for _, model := range Models {
			if model.Backend == OpenRouter {
				data = append(data, map[string]any{"id": model.ModelID, "reasoning": map[string]any{"supported_efforts": []string{"medium", "low"}}})
			}
		}
		if err := json.MarshalWrite(w, map[string]any{"data": data}); err != nil {
			t.Errorf("encode catalog: %v", err)
		}
	}))
	client := server.Client()
	model := *ORDeepSeekV4Pro0813
	model.URI = server.URL
	registry, err := NewRegistry(server.URL)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	catalog, err := LoadCatalog(t.Context(), registry, client)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	first, err := catalog.Capabilities(t.Context(), &model)
	if err != nil {
		t.Fatalf("first Capabilities: %v", err)
	}
	first.Supported[0] = EffortMax
	second, err := catalog.Capabilities(t.Context(), &model)
	if err != nil {
		t.Fatalf("second Capabilities: %v", err)
	}
	if want := []Effort{EffortMedium, EffortLow}; !slices.Equal(second.Supported, want) {
		t.Errorf("Supported = %v, want %v", second.Supported, want)
	}
	if got, want := requests.Load(), int32(1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

func TestCatalogOpenRouterCacheHit(t *testing.T) {
	var reqCount atomic.Int32
	cat, ts := testCatalog(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		json.MarshalWrite(w, map[string]any{
			"data": []map[string]any{
				{
					"id": "vendor/model-a",
					"reasoning": map[string]any{
						"supported_efforts": []string{"high"},
					},
				},
				{
					"id": "vendor/model-b",
					"reasoning": map[string]any{
						"supported_efforts": []string{"low"},
					},
				},
			},
		})
	}))

	mA := &Model{
		URI:     ts.URL,
		Backend: OpenRouter,
		ModelID: "vendor/model-a",
	}
	if _, err := cat.Capabilities(t.Context(), mA); err != nil {
		t.Fatalf("first call: %v", err)
	}

	mB := &Model{
		URI:     ts.URL,
		Backend: OpenRouter,
		ModelID: "vendor/model-b",
	}
	caps, err := cat.Capabilities(t.Context(), mB)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if want := []Effort{EffortLow}; !slices.Equal(caps.Supported, want) {
		t.Errorf("Supported = %v, want %v", caps.Supported, want)
	}
	if got := reqCount.Load(); got != 1 {
		t.Errorf("server received %d requests, want 1", got)
	}
}

func TestRegisteredStaticCapabilities(t *testing.T) {
	for _, tt := range []struct {
		name    string
		backend Backend
	}{
		{name: "Codex", backend: Codex},
		{name: "OpenCode", backend: OpenCode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertRegisteredCaps(t, tt.backend)
		})
	}
}

// assertRegisteredCaps asserts every registered model on
// backend resolves a non-empty curated capability set,
// guarding the table keys against drift.
func assertRegisteredCaps(t *testing.T, backend Backend) {
	t.Helper()
	cat := NewCatalog(nil)
	for _, m := range Models {
		if m.Backend != backend {
			continue
		}
		caps, err := cat.Capabilities(t.Context(), m)
		if err != nil {
			t.Fatalf("Capabilities(%s): %v", m.ModelID, err)
		}
		if len(caps.Supported) == 0 {
			t.Errorf("%s has no supported efforts", m.ModelID)
		}
	}
}

func TestCatalogOpenRouter(t *testing.T) {
	tests := []struct {
		name       string
		modelID    string
		responseID string
		reasoning  any
		want       Caps
	}{
		{
			name:       "NamedLevels",
			modelID:    "vendor/named-levels",
			responseID: "vendor/named-levels",
			reasoning: map[string]any{
				"supported_efforts":   []string{"max", "high", "low"},
				"mandatory":           true,
				"supports_max_tokens": true,
			},
			want: Caps{
				Supported:      []Effort{EffortMax, EffortHigh, EffortLow},
				Mandatory:      true,
				SupportsBudget: true,
			},
		},
		{
			name:       "Binary",
			modelID:    "vendor/binary",
			responseID: "vendor/binary",
			reasoning:  map[string]any{},
			want:       Caps{Supported: allEfforts},
		},
		{
			name:       "NoReasoning",
			modelID:    "vendor/plain",
			responseID: "vendor/plain",
			want:       Caps{Supported: []Effort{EffortNone}},
		},
		{
			name:       "IDMiss",
			modelID:    "vendor/missing",
			responseID: "vendor/other",
			want:       Caps{},
		},
		{
			name:       "UnknownLevelDropped",
			modelID:    "vendor/model",
			responseID: "vendor/model",
			reasoning:  map[string]any{"supported_efforts": []string{"high", "bogus_level", "low"}},
			want:       Caps{Supported: []Effort{EffortHigh, EffortLow}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat, server := testCatalog(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/v1/models"; got != want {
					t.Errorf("request path = %q, want %q", got, want)
				}
				entry := map[string]any{"id": tt.responseID}
				if tt.reasoning != nil {
					entry["reasoning"] = tt.reasoning
				}
				if err := json.MarshalWrite(w, map[string]any{"data": []map[string]any{entry}}); err != nil {
					t.Errorf("encode response: %v", err)
				}
			}))
			got, err := cat.Capabilities(t.Context(), &Model{
				URI:     server.URL,
				Backend: OpenRouter,
				ModelID: tt.modelID,
			})
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Capabilities = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCatalogUnknownBackend(t *testing.T) {
	cat := NewCatalog(nil)
	m := &Model{Backend: "bogus", ModelID: "any-model"}
	_, err := cat.Capabilities(t.Context(), m)
	if err == nil {
		t.Fatal("Capabilities(bogus) = nil, want error")
	}
}

func TestClamp(t *testing.T) {
	graded := Caps{Supported: []Effort{EffortHigh, EffortMedium, EffortLow}}
	mandatory := Caps{Supported: []Effort{EffortHigh, EffortMedium, EffortLow}, Mandatory: true}

	cases := []struct {
		name      string
		requested Effort
		caps      Caps
		want      Effort
	}{
		{"AboveClampsDown", EffortMax, graded, EffortHigh},
		{"ExactPasses", EffortMedium, graded, EffortMedium},
		{"LowestSupportedPasses", EffortLow, graded, EffortLow},
		{"BetweenClampsDown", EffortXHigh, graded, EffortHigh},
		{"BelowSupportPassesThrough", EffortNone, graded, EffortNone},
		{"MandatoryBlocksNone", EffortNone, mandatory, EffortLow},
		{"CodexAstra63None", EffortNone, codexCaps["gpt-6.3-astra"], EffortLow},
		{"CodexTerraMinimal", EffortMinimal, codexCaps["gpt-6.1-terra"], EffortNone},
		{"CodexSolNone", EffortNone, codexCaps["gpt-6.1-sol"], EffortLow},
		{"CodexSolMinimal", EffortMinimal, codexCaps["gpt-6.1-sol"], EffortLow},
		{"CodexLunaMinimal", EffortMinimal, codexCaps["gpt-5.6-luna"], EffortNone},
		{"UnknownCapsPassThrough", EffortMax, Caps{}, EffortMax},
		{"UnsetNeverClamped", "", graded, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Clamp(c.requested, c.caps); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestOpenCodeChatCapabilities(t *testing.T) {
	for _, tc := range []struct {
		id        string
		supported []Effort
		medium    Effort
		xhigh     Effort
	}{
		{"opencode/glm-5.4", []Effort{EffortLow, EffortHigh, EffortMax}, EffortLow, EffortHigh},
		{"opencode/minimax-m4", []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}, EffortMedium, EffortXHigh},
	} {
		t.Run(tc.id, func(t *testing.T) {
			caps, err := NewCatalog(nil).Capabilities(t.Context(), &Model{Backend: OpenCode, ModelID: tc.id})
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
			if !slices.Equal(caps.Supported, tc.supported) {
				t.Errorf("supported = %v, want %v", caps.Supported, tc.supported)
			}
			if !caps.Mandatory || caps.SupportsBudget {
				t.Errorf("caps = %+v, want mandatory reasoning without budget", caps)
			}
			for _, c := range []struct{ requested, want Effort }{
				{"", ""}, {EffortNone, EffortLow}, {EffortMinimal, EffortLow},
				{EffortMedium, tc.medium}, {EffortXHigh, tc.xhigh}, {EffortMax, EffortMax},
			} {
				if got := Clamp(c.requested, caps); got != c.want {
					t.Errorf("Clamp(%q) = %q, want %q", c.requested, got, c.want)
				}
			}
		})
	}
}
