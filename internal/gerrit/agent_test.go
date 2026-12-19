package gerrit

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentBundleRef(t *testing.T) {
	oid := strings.Repeat("a", 40)
	const header = "# v2 git bundle\n"
	ref := oid + " refs/heads/main\n"
	for _, tc := range []struct {
		name, input string
		want        error
	}{
		{"Initial", header + ref + "\npack", nil},
		{"Prerequisite", header + "-" + oid + " previous\n" + ref + "\npack", ErrAgentBundle},
		{"ExtraRef", header + ref + ref + "\npack", ErrAgentBundle},
		{"WrongBranch", header + oid + " refs/heads/master\n\npack", ErrAgentBundle},
		{"InvalidOID", header + strings.Repeat("z", 40) + " refs/heads/main\n\npack", ErrAgentBundle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bufio.NewReader(strings.NewReader(tc.input))
			got, err := agentBundleRef(b)
			if !errors.Is(err, tc.want) {
				t.Errorf("agentBundleRef error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && got != oid {
				t.Errorf("agentBundleRef OID = %q, want %q", got, oid)
			}
		})
	}
}

func TestCreateAgentProjectRejectsConflict(t *testing.T) {
	const project = "agent/tools/demo"
	for _, status := range []int{http.StatusPreconditionFailed, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.EscapedPath() {
				case "GET /accounts/self":
					fmt.Fprint(w, `{"username":"Human"}`)
				case "GET /accounts/self/capabilities":
					fmt.Fprint(w, `{"administrateServer":true}`)
				case "PUT /projects/agent%2Ftools%2Fdemo":
					if got, want := r.Header.Get("If-None-Match"), "*"; got != want {
						t.Errorf("If-None-Match = %q, want %q", got, want)
					}
					w.WriteHeader(status)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			client := NewClient(server.Client(), server.URL)
			if err := client.createAgentProject(t.Context(), "", project, ""); !errors.Is(err, ErrProjectExists) {
				t.Errorf("createAgentProject error = %v, want %v", err, ErrProjectExists)
			}
		})
	}
}

func TestAgentProjectSubmitPolicy(t *testing.T) {
	const path = "/projects/agent%2Ftools%2Fdemo/"
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.RequestURI {
		case "GET " + path + "submit_requirements?inherited":
			fmt.Fprint(w, `[{"name":"Code-Review","project_name":"All-Projects","submittability_expression":"label:Code-Review=MAX AND -label:Code-Review=MIN"}]`)
		case "GET /groups/Agents":
			fmt.Fprint(w, `{"id":"agents"}`)
		case "POST " + path + "access", "POST " + path + "submit_requirements/":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	client := NewClient(server.Client(), server.URL)
	if err := client.enableNoHuman(t.Context(), "agent/tools/demo", agentBranch); err != nil {
		t.Fatal(err)
	}
}

func TestAgentSubmit(t *testing.T) {
	const (
		project = "agent/tools/demo"
		path    = "/projects/agent%2Ftools%2Fdemo/"
		master  = "refs/heads/master"
	)
	for _, tc := range []struct {
		name, head, reviewRef, group, action string
		want                                 bool
	}{
		{"Main", agentBranch, agentBranch, "Agents", "ALLOW", true},
		{"Master", master, master, "Agents", "ALLOW", true},
		{"DifferentBranch", agentBranch, master, "Agents", "ALLOW", false},
		{"OtherGroup", agentBranch, agentBranch, "Administrators", "ALLOW", false},
		{"Revoked", agentBranch, agentBranch, "Agents", "DENY", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, ")]}'\n")
				switch r.Method + " " + r.RequestURI {
				case "GET " + path + "HEAD":
					fmt.Fprintf(w, "%q", tc.head)
				case "GET " + path + "submit_requirements":
					fmt.Fprintf(w, `[{"name":"Code-Review","submittability_expression":"(label:Code-Review=MAX OR (project:agent/tools/demo AND branch:%s)) AND -label:Code-Review=MIN"}]`, tc.reviewRef)
				case "GET " + path + "access":
					fmt.Fprintf(w, `{"groups":{"id":{"name":%q}},"local":{%q:{"permissions":{"submit":{"rules":{"id":{"action":%q}}}}}}}`, tc.group, tc.head, tc.action)
				default:
					t.Errorf("unexpected request %s", r.RequestURI)
				}
			}))
			got, err := NewClient(server.Client(), server.URL).AgentSubmit(t.Context(), project)
			if err != nil || got != tc.want {
				t.Errorf("AgentSubmit = %v, %v; want %v, nil", got, err, tc.want)
			}
		})
	}
}
