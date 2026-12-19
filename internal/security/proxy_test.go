package security

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestApplyOpenRouterPolicy(t *testing.T) {
	configStorage := [8]string{"example-cloud", "untouched"}
	for _, tc := range []struct {
		name, body string
		banned     []string
		want       []string
		wantOnly   []string
	}{
		{
			name:   "ExplicitEmpty",
			body:   `{}`,
			banned: []string{},
			want:   []string{"atlas-cloud", "gmicloud", "minimax", "novita", "phala", "streamlake", "together"},
		},
		{
			name:     "CustomAndClientExclusions",
			wantOnly: []string{"caller-choice"},
			body:     `{"provider":{"ignore":["client", "phala"],"only":["caller-choice"]}}`,
			banned:   configStorage[:1],
			want:     []string{"client", "phala", "example-cloud", "atlas-cloud", "gmicloud", "minimax", "novita", "streamlake", "together"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ApplyOpenRouterPolicy([]byte(tc.body), tc.banned)
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				Provider struct {
					Ignore         []string `json:"ignore"`
					Only           []string `json:"only"`
					ZDR            bool     `json:"zdr"`
					DataCollection string   `json:"data_collection"`
					AllowFallbacks *bool    `json:"allow_fallbacks"`
				} `json:"provider"`
			}
			if err := json.Unmarshal(out, &request); err != nil {
				t.Fatal(err)
			}
			p := request.Provider
			if !p.ZDR || p.DataCollection != "deny" || p.AllowFallbacks == nil || *p.AllowFallbacks {
				t.Errorf("unexpected provider policy: %s", out)
			}
			if got := p.Only; !slices.Equal(got, tc.wantOnly) {
				t.Errorf("only = %q, want %q", got, tc.wantOnly)
			}
			if got := p.Ignore; !slices.Equal(got, tc.want) {
				t.Errorf("ignore = %q, want %q", got, tc.want)
			}
		})
	}
	if got, want := configStorage, ([8]string{"example-cloud", "untouched"}); got != want {
		t.Errorf("ban config backing storage = %q, want %q", got, want)
	}
}

func TestApplyOpenRouterPolicyPreservesRawValues(t *testing.T) {
	const replay = `[{"format":"vendor","data":"\u0061\/\u003c","id":9007199254740993}]`
	out, err := ApplyOpenRouterPolicy([]byte(`{"seed":9007199254740993,"messages":[{"reasoning_details":`+replay+`}],"provider":{"order":["\u0061"]}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"seed":9007199254740993`, `"reasoning_details":` + replay, `"order":["\u0061"]`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("request = %s, want preserved %s", out, want)
		}
	}
}

func TestApplyOpenRouterPolicyRejectsAmbiguousDocuments(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
	}{
		{"DuplicateProvider", `{"provider":{},"provider":{}}`},
		{"DuplicateIgnore", `{"provider":{"ignore":[],"ignore":["client"]}}`},
		{"DuplicateNestedName", `{"messages":[{"role":"user","role":"assistant"}]}`},
		{"SecondDocument", `{} {}`},
		{"TrailingJunk", `{} junk`},
		{"InvalidUTF8", "{\"model\":\"\xff\"}"},
		{"NullRequest", `null`},
		{"NullProvider", `{"provider":null}`},
		{"InvalidIgnore", `{"provider":{"ignore":"client"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if out, err := ApplyOpenRouterPolicy([]byte(test.body), nil); err == nil {
				t.Errorf("ApplyOpenRouterPolicy = %s, want error", out)
			}
		})
	}
}

func TestResolveCredentialPathRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "key")); err != nil {
		t.Fatalf("create credential symlink: %v", err)
	}
	if _, err := ResolveCredentialPath(root, "key"); !errors.Is(err, ErrProxyConfig) {
		t.Errorf("ResolveCredentialPath error = %v, want %v", err, ErrProxyConfig)
	}
}
