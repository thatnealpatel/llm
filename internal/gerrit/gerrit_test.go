package gerrit

import (
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const testAdministratorsID = "global:Administrators"

func TestEnsureImportAccessAddsIdentityPreservingPushForHeads(t *testing.T) {
	handler := &importAccessHandler{
		t:       t,
		project: "mono",
		access: map[string]any{"local": map[string]any{
			"refs/heads/*": accessSection("create", map[string]any{"action": "ALLOW"}),
			"refs/tags/*":  accessSection("create", map[string]any{"action": "ALLOW"}),
		}},
	}
	server := httptest.NewTestServer(t, handler)
	client := NewClient(server.Client(), server.URL)

	for range 2 {
		if err := client.ensureImportAccess(t.Context(), "mono"); err != nil {
			t.Fatalf("ensure import access: %v", err)
		}
	}

	want := []map[string]any{{"add": map[string]any{
		"refs/heads/*": importAccessSection(),
	}}}
	if got := handler.updates; !reflect.DeepEqual(got, want) {
		t.Errorf("access updates = %#v, want %#v", got, want)
	}
	for _, ref := range []string{"refs/heads/*"} {
		if _, exists := accessRule(handler.access, ref, "create", testAdministratorsID); !exists {
			t.Errorf("Administrators create rule for %s exists = false, want true", ref)
		}
	}
}

func TestEnsureImportAccessRejectsConflictingRules(t *testing.T) {
	tests := []struct {
		name       string
		ref        string
		permission string
	}{
		{
			name:       "HeadsPush",
			ref:        "refs/heads/*",
			permission: "push",
		},
		{
			name:       "HeadsForgeAuthor",
			ref:        "refs/heads/*",
			permission: "forgeAuthor",
		},
		{
			name:       "HeadsForgeCommitter",
			ref:        "refs/heads/*",
			permission: "forgeCommitter",
		},
		{
			name:       "HeadsForgeServerAsCommitter",
			ref:        "refs/heads/*",
			permission: "forgeServerAsCommitter",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &importAccessHandler{
				t:       t,
				project: "mono",
				access: map[string]any{"local": map[string]any{
					tt.ref: accessSection(tt.permission, map[string]any{"action": "DENY"}),
				}},
			}
			server := httptest.NewTestServer(t, handler)
			client := NewClient(server.Client(), server.URL)

			if err := client.ensureImportAccess(t.Context(), "mono"); !errors.Is(err, ErrOperation) {
				t.Errorf("ensure import access error = %v, want %v", err, ErrOperation)
			}
			if got, want := len(handler.updates), 0; got != want {
				t.Errorf("access update count = %d, want %d", got, want)
			}
		})
	}
}

type importAccessHandler struct {
	t       *testing.T
	project string
	access  map[string]any
	updates []map[string]any
}

func (h *importAccessHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/accounts/self" && r.Method == http.MethodGet:
		writeJSON(h.t, w, map[string]any{"username": "Human"})
	case r.URL.Path == "/accounts/self/capabilities" && r.Method == http.MethodGet:
		writeJSON(h.t, w, map[string]any{"administrateServer": true})
	case r.URL.Path == "/groups/Administrators" && r.Method == http.MethodGet:
		writeJSON(h.t, w, map[string]any{"id": testAdministratorsID})
	case r.URL.Path == "/projects/"+h.project+"/access" && r.Method == http.MethodGet:
		writeJSON(h.t, w, h.access)
	case r.URL.Path == "/projects/"+h.project+"/access" && r.Method == http.MethodPost:
		var input map[string]any
		if err := json.UnmarshalRead(r.Body, &input); err != nil {
			h.t.Errorf("decode access input: %v", err)
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		h.updates = append(h.updates, input)
		mergeAccess(h.access, input)
		writeJSON(h.t, w, map[string]any{})
	default:
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}
}

func accessSection(permission string, rule map[string]any) map[string]any {
	return map[string]any{"permissions": map[string]any{
		permission: map[string]any{"rules": map[string]any{testAdministratorsID: rule}},
	}}
}

func importAccessSection() map[string]any {
	return map[string]any{"permissions": map[string]any{
		"push":                   map[string]any{"rules": map[string]any{testAdministratorsID: map[string]any{"action": "ALLOW", "force": true}}},
		"forgeAuthor":            map[string]any{"rules": map[string]any{testAdministratorsID: map[string]any{"action": "ALLOW"}}},
		"forgeCommitter":         map[string]any{"rules": map[string]any{testAdministratorsID: map[string]any{"action": "ALLOW"}}},
		"forgeServerAsCommitter": map[string]any{"rules": map[string]any{testAdministratorsID: map[string]any{"action": "ALLOW"}}},
	}}
}

func mergeAccess(access, input map[string]any) {
	local, _ := access["local"].(map[string]any)
	add, _ := input["add"].(map[string]any)
	for ref, added := range add {
		section, ok := local[ref].(map[string]any)
		if !ok {
			section = map[string]any{}
			local[ref] = section
		}
		permissions, ok := section["permissions"].(map[string]any)
		if !ok {
			permissions = map[string]any{}
			section["permissions"] = permissions
		}
		addedSection, _ := added.(map[string]any)
		addedPermissions, _ := addedSection["permissions"].(map[string]any)
		for permission, info := range addedPermissions {
			permissions[permission] = info
		}
	}
	remove, _ := input["remove"].(map[string]any)
	for ref, removed := range remove {
		section, _ := local[ref].(map[string]any)
		permissions, _ := section["permissions"].(map[string]any)
		removedSection, _ := removed.(map[string]any)
		removedPermissions, _ := removedSection["permissions"].(map[string]any)
		for permission := range removedPermissions {
			delete(permissions, permission)
		}
	}
}

func TestEnsureGoImportAccess(t *testing.T) {
	const master, release = "refs/heads/master", "refs/heads/release/stable"
	allow := map[string]any{"action": "ALLOW"}
	deny := map[string]any{"action": "DENY"}
	local := map[string]any{
		release:                     accessSection("forgeAuthor", allow),
		"refs/heads/private":        accessSection("push", deny),
		"refs/for/refs/heads/local": accessSection("pushMerge", deny),
		"refs/tags/*":               accessSection("create", allow),
		"refs/meta/config":          accessSection("push", deny),
	}
	handler := &importAccessHandler{
		t:       t,
		project: "build",
		access:  map[string]any{"local": local},
	}
	server := httptest.NewTestServer(t, handler)
	client := NewClient(server.Client(), server.URL)

	for range 2 {
		for _, ref := range []string{master, release} {
			if err := client.EnsureGoImportAccess(t.Context(), "build", ref); err != nil {
				t.Fatalf("ensure import access for %s: %v", ref, err)
			}
		}
	}
	server.Close()

	masterRules := map[string]any{
		"push":                   map[string]any{"rules": map[string]any{testAdministratorsID: allow}},
		"forgeAuthor":            map[string]any{"rules": map[string]any{testAdministratorsID: allow}},
		"forgeCommitter":         map[string]any{"rules": map[string]any{testAdministratorsID: allow}},
		"forgeServerAsCommitter": map[string]any{"rules": map[string]any{testAdministratorsID: allow}},
	}
	releaseAdd := maps.Clone(masterRules)
	delete(releaseAdd, "forgeAuthor")
	wantUpdates := []map[string]any{
		{"add": map[string]any{
			master:               map[string]any{"permissions": masterRules},
			"refs/for/" + master: accessSection("pushMerge", allow),
		}},
		{"add": map[string]any{
			release:               map[string]any{"permissions": releaseAdd},
			"refs/for/" + release: accessSection("pushMerge", allow),
		}},
	}
	if got := handler.updates; !reflect.DeepEqual(got, wantUpdates) {
		t.Errorf("access updates = %#v, want %#v", got, wantUpdates)
	}
	wantLocal := map[string]any{
		master:                      map[string]any{"permissions": masterRules},
		release:                     map[string]any{"permissions": masterRules},
		"refs/for/" + master:        accessSection("pushMerge", allow),
		"refs/for/" + release:       accessSection("pushMerge", allow),
		"refs/heads/private":        accessSection("push", deny),
		"refs/for/refs/heads/local": accessSection("pushMerge", deny),
		"refs/tags/*":               accessSection("create", allow),
		"refs/meta/config":          accessSection("push", deny),
	}
	if got := local; !reflect.DeepEqual(got, wantLocal) {
		t.Errorf("local access = %#v, want %#v", got, wantLocal)
	}
}

func TestEnsureGoImportAccessRejectsConflict(t *testing.T) {
	const ref = "refs/heads/release/stable"
	handler := &importAccessHandler{
		t:       t,
		project: "build",
		access: map[string]any{"local": map[string]any{
			"refs/for/" + ref: accessSection("pushMerge", map[string]any{"action": "DENY"}),
		}},
	}
	server := httptest.NewTestServer(t, handler)
	client := NewClient(server.Client(), server.URL)
	if err := client.EnsureGoImportAccess(t.Context(), "build", ref); !errors.Is(err, ErrOperation) {
		t.Errorf("ensure import access error = %v, want %v", err, ErrOperation)
	}
	server.Close()
	if got, want := len(handler.updates), 0; got != want {
		t.Errorf("access update count = %d, want %d", got, want)
	}
}

func TestEnsureGoImportAccessRejectsNonExactHead(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	client := NewClient(server.Client(), server.URL)
	for _, ref := range []string{"refs/heads/*", "refs/heads/release/*", "^refs/heads/.*", "refs/heads/${username}", "refs/heads/", "refs/tags/v1", "refs/meta/config"} {
		if err := client.EnsureGoImportAccess(t.Context(), "build", ref); !errors.Is(err, ErrOperation) {
			t.Errorf("ensure import access for %q error = %v, want %v", ref, err, ErrOperation)
		}
	}
}

func TestChangeWire(t *testing.T) {
	const (
		revision = "1111111111111111111111111111111111111111"
		document = `{"project":"mono","branch":"main","status":"NEW","current_revision":"` + revision + `","revisions":{"` + revision + `":{"ref":"refs/changes/01/1/1"}}}`
	)
	for _, test := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"XSSIPrefix", ")]}'\n" + document + "\n", true},
		{"DuplicateName", ")]}'\n" + strings.Replace(document, `"status":"NEW"`, `"status":"NEW","status":"MERGED"`, 1), false},
		{"SecondDocument", ")]}'\n" + document + ` {}`, false},
		{"TrailingJunk", ")]}'\n" + document + ` junk`, false},
		{"WrongCase", ")]}'\n" + strings.Replace(document, `"current_revision"`, `"Current_Revision"`, 1), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, test.body)
			}))
			info, err := NewClient(server.Client(), server.URL).Change(t.Context(), "1")
			if !test.valid {
				if !errors.Is(err, ErrOperation) {
					t.Errorf("Change error = %v, want %v", err, ErrOperation)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := info.Revision, revision; got != want {
				t.Errorf("revision = %s, want %s", got, want)
			}
			if got, want := info.Ref, "refs/changes/01/1/1"; got != want {
				t.Errorf("ref = %s, want %s", got, want)
			}
		})
	}
}
