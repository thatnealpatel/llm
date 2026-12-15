package supermarket

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

type yfsWhoIsFunc func(context.Context, string) (*apitype.WhoIsResponse, error)

func (f yfsWhoIsFunc) WhoIs(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) {
	return f(ctx, addr)
}

func yfsSandbox(context.Context, string) (*apitype.WhoIsResponse, error) {
	return &apitype.WhoIsResponse{Node: &tailcfg.Node{Name: "sandbox.tail.test.", Tags: []string{security.TagSandbox}}}, nil
}

func TestYFSPolicyHTTP(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	h := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/yfs/v1/policy", nil))
	if got, want := w.Code, http.StatusOK; got != want {
		t.Errorf("policy status = %d, want %d", got, want)
	}
	yfsWantJSON(t, w.Body.Bytes(), fmt.Sprintf(`{"epoch":%q,"projects":{"a/managed":"project","b/managed":"other-project"}}`, a.epoch))
}

func TestYFSMapHTTP(t *testing.T) {
	home := yfsHome(t)
	file := filepath.Join(home, ".yfs", "gerrit")
	const initial = "a/managed\tproject\nscratch/hidden\tprivate-project"
	if err := os.WriteFile(file, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial map: %v", err)
	}
	a, _ := yfsOpen(t, home)
	const edited = initial + "\na/manual\tteam/manual"
	if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
		t.Fatalf("write manual map edit: %v", err)
	}
	srv := &yetwork.YetworkServer{TrustedMux: http.NewServeMux(), UntrustedMux: http.NewServeMux()}
	a.routeYFS(srv, yfsWhoIsFunc(yfsSandbox))
	request := func(t *testing.T, mux *http.ServeMux, method, target, body string, want int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body)))
		if got := w.Code; got != want {
			t.Errorf("%s %s status = %d, want %d (body %q)", method, target, got, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	const route = "/yfs/v1/gerrit"
	request(t, srv.UntrustedMux, http.MethodPost, route, "a/not-trusted\tuntrusted\n", http.StatusNotFound)
	request(t, srv.TrustedMux, http.MethodGet, route, "", http.StatusMethodNotAllowed)
	const writePath = "/yfs/v1/file?path=a/repos/new/file"
	request(t, srv.UntrustedMux, http.MethodDelete, writePath, "", http.StatusOK)
	request(t, srv.TrustedMux, http.MethodPost, route, "a/repos/new\tteam/new\n", http.StatusNoContent)
	request(t, srv.UntrustedMux, http.MethodDelete, writePath, "", http.StatusForbidden)
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"InvalidPath", "a/../invalid\trepo", http.StatusBadRequest},
		{"InvalidProject", "a/invalid\t../repo", http.StatusBadRequest},
		{"MultipleLines", "a/invalid\trepo\na/extra\textra", http.StatusBadRequest},
		{"OutsideRoots", "scratch/outside\trepo", http.StatusBadRequest},
		{"Root", "a\trepo", http.StatusBadRequest},
		{"Duplicate", "a/repos/new\tteam/new", http.StatusConflict},
		{"Ancestor", "a/repos\trepo", http.StatusConflict},
		{"Descendant", "a/repos/new/nested\trepo", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request(t, srv.TrustedMux, http.MethodPost, route, tc.body, tc.status)
		})
	}
	mapping, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read map after append: %v", err)
	}
	if got, want := string(mapping), edited+"\na/repos/new\tteam/new\n"; got != want {
		t.Errorf("map after endpoint requests = %q, want %q", got, want)
	}
	want := fmt.Sprintf(`{"epoch":%q,"projects":{"a/managed":"project","a/manual":"team/manual","a/repos/new":"team/new"}}`, a.epoch)
	for _, mux := range []*http.ServeMux{srv.TrustedMux, srv.UntrustedMux} {
		yfsWantJSON(t, request(t, mux, http.MethodGet, "/yfs/v1/policy", "", http.StatusOK), want)
	}
}

func TestYFSUnmapHTTP(t *testing.T) {
	const initial = "a/drop\tproject\na/keep\tproject\nscratch/hidden\tprivate"
	home := yfsPolicyHome(t, initial)
	a, closeA := yfsOpen(t, home)
	file := filepath.Join(home, ".yfs", "gerrit")
	const edited = initial + "\nb/manual\tmanual"
	if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
		t.Fatalf("manual edit: %v", err)
	}
	srv := &yetwork.YetworkServer{
		TrustedMux:   http.NewServeMux(),
		UntrustedMux: http.NewServeMux(),
	}
	a.routeYFS(srv, yfsWhoIsFunc(yfsSandbox))
	request := func(mux *http.ServeMux, method, name string, want int) string {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, "/yfs/v1/gerrit?"+url.Values{"path": {name}}.Encode(), nil)
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("%s %q status = %d, want %d", method, name, w.Code, want)
		}
		return w.Body.String()
	}
	request(srv.UntrustedMux, http.MethodDelete, "a/drop", http.StatusNotFound)
	request(srv.TrustedMux, http.MethodDelete, "a/drop/child", http.StatusConflict)
	request(srv.TrustedMux, http.MethodDelete, "a", http.StatusConflict)
	request(srv.TrustedMux, http.MethodDelete, "a/../drop", http.StatusBadRequest)
	if got, err := os.ReadFile(file); err != nil || string(got) != edited {
		t.Fatalf("rejected requests changed durable map: %q, %v", got, err)
	}
	if got := request(srv.TrustedMux, http.MethodDelete, "a/drop", http.StatusOK); got != "project\n" {
		t.Errorf("removed project = %q, want project", got)
	}
	const kept = "a/keep\tproject\nscratch/hidden\tprivate\nb/manual\tmanual\n"
	if got, err := os.ReadFile(file); err != nil || string(got) != kept {
		t.Errorf("durable map = %q, %v; want %q", got, err, kept)
	}
	request(srv.TrustedMux, http.MethodDelete, "a/drop", http.StatusConflict)
	want := map[string]string{"a/keep": "project", "b/manual": "manual"}
	for _, mux := range []*http.ServeMux{srv.TrustedMux, srv.UntrustedMux} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/yfs/v1/policy", nil))
		yfsWantJSON(t, w.Body.Bytes(), fmt.Sprintf(`{"epoch":%q,"projects":{"a/keep":"project","b/manual":"manual"}}`, a.epoch))
	}
	if err := closeA(); err != nil {
		t.Fatalf("close authority: %v", err)
	}
	restarted, _ := yfsOpen(t, home)
	if got := restarted.policy.Load().projects(); !maps.Equal(got, want) {
		t.Errorf("restarted policy = %v, want %v", got, want)
	}
}

func TestYFSTrackAdmission(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	srv := &yetwork.YetworkServer{TrustedMux: http.NewServeMux(), UntrustedMux: http.NewServeMux()}
	a.routeYFS(srv, yfsWhoIsFunc(yfsSandbox))
	for _, tc := range []struct {
		name, method, path, project string
		want                        int
	}{
		{"WrongMethod", "GET", "a/new", "agent/tools/demo", http.StatusMethodNotAllowed},
		{"OutsideRoot", "POST", "s/new", "agent/tools/demo", http.StatusBadRequest},
		{"ManagedAncestor", "POST", "a/managed/child", "agent/tools/demo", http.StatusConflict},
		{"Unprefixed", "POST", "a/managed/child", "project", http.StatusBadRequest},
		{"OutsideNamespace", "POST", "a/managed/child", "agent-abcdefg-demo", http.StatusBadRequest},
		{"Traversal", "POST", "a/managed/child", "agent/../project", http.StatusBadRequest},
		{"BadBundle", "POST", "a/new", "agent/tools/demo", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			query := url.Values{"path": {tc.path}, "project": {tc.project}}
			req := httptest.NewRequestWithContext(t.Context(), tc.method, "/yfs/v1/track?"+query.Encode(), strings.NewReader("invalid bundle"))
			srv.UntrustedMux.ServeHTTP(w, req)
			if got := w.Code; got != tc.want {
				t.Errorf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestYFSPeerDenial(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	for _, tc := range []struct {
		name    string
		tags    []string
		err     error
		missing bool
	}{
		{
			name: "NotSandbox",
			tags: []string{security.TagProxy},
		},
		{
			name: "Market",
			tags: []string{security.TagSupermarket},
		},
		{
			name: "Untagged",
		},
		{
			name: "MixedRole",
			tags: []string{security.TagSandbox, security.TagSupermarket},
		},
		{
			name: "WhoIsFailure",
			tags: []string{security.TagSandbox},
			err:  io.ErrUnexpectedEOF,
		},
		{
			name:    "MissingNode",
			missing: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var addresses []string
			peers := yfsWhoIsFunc(func(_ context.Context, addr string) (*apitype.WhoIsResponse, error) {
				addresses = append(addresses, addr)
				peer := &apitype.WhoIsResponse{}
				if !tc.missing {
					peer.Node = &tailcfg.Node{Tags: tc.tags}
				}
				return peer, tc.err
			})
			h := &yfsHandler{authority: a, peers: peers}
			for _, req := range []struct{ method, target, body string }{
				{"GET", "/yfs/v1/policy", ""},
				{"GET", "/yfs/v1/snapshot", ""},
				{"GET", "/yfs/v1/changes?after=" + url.QueryEscape(a.cursor(0)), ""},
				{"GET", "/yfs/v1/file?path=a/note&rev=" + url.QueryEscape(a.cursor(2)), ""},
				{"PUT", "/yfs/v1/file?path=a/note&mode=0644", "replacement"},
				{"DELETE", "/yfs/v1/file?path=a/note", ""},
				{"POST", "/yfs/v1/track?path=a/new&project=agent/tools/demo", "invalid bundle"},
			} {
				addresses = nil
				r := httptest.NewRequestWithContext(t.Context(), req.method, req.target, strings.NewReader(req.body))
				r.Header.Set("X-Forwarded-For", "100.64.0.9")
				r.Header.Set("X-Yfs-Peer", security.TagSandbox)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if got, want := w.Code, http.StatusForbidden; got != want {
					t.Errorf("%s %s status = %d, want %d", req.method, req.target, got, want)
				}
				if got, want := w.Body.String(), "forbidden\n"; got != want {
					t.Errorf("%s %s body = %q, want %q", req.method, req.target, got, want)
				}
				if got, want := w.Header().Get("Cache-Control"), "no-store"; got != want {
					t.Errorf("%s %s Cache-Control = %q, want %q", req.method, req.target, got, want)
				}
				if want := []string{r.RemoteAddr}; !reflect.DeepEqual(addresses, want) {
					t.Errorf("%s %s WhoIs addresses = %q, want direct %q", req.method, req.target, addresses, want)
				}
			}
		})
	}
	if page, err := a.discover(t.Context(), nil, 0); err != nil {
		t.Fatal(err)
	} else if want := a.cursor(2); page.Head != want {
		t.Errorf("head after denied operations = %q, want %q", page.Head, want)
	}
}

func yfsHTTP(t *testing.T, server *httptest.Server, method, target, body string, status int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://example.com"+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-For", "100.64.0.9")
	req.Header.Set("X-Yfs-Peer", "not-the-writer")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status {
		t.Errorf("%s %s status = %d, want %d", method, target, resp.StatusCode, status)
	}
	return data
}

func TestYFSHTTPBounds(t *testing.T) {
	home := yfsHome(t)
	a, _ := yfsOpen(t, home)
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	for _, name := range []string{"../note", "/a/note", "a/../note", "a//note", "a/.git/config", "a/.yah/data", "a/.lake/data", "a/.jj/repo", "a/.yfs/config", "a/.yfs-73e0058c-b817-44e9-8285-0c97651d4107.swp", "s/note", "scratch/note", "A/note"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			yfsHTTP(t, server, method, "/yfs/v1/file?path="+url.QueryEscape(name)+"&mode=0644&rev="+url.QueryEscape(a.cursor(2)), "", http.StatusForbidden)
		}
	}
	for _, name := range []string{"a", "a/managed", "a/managed/readme"} {
		for _, method := range []string{"PUT", "DELETE"} {
			yfsHTTP(t, server, method, "/yfs/v1/file?path="+name+"&mode=0755", "", http.StatusForbidden)
		}
	}
	for _, tc := range []struct {
		method, target string
		status         int
	}{
		{"PUT", "/yfs/v1/file?path=a/note&mode=04755", 400},
		{"PUT", "/yfs/v1/file?path=a/note&mode=0777", 400},
		{"DELETE", "/yfs/v1/file?path=a/managed/readme/child", 403},
		{"GET", "/yfs/v1/file?path=a/note", 400},
		{"GET", "/yfs/v1/file?path=a/note&rev=old:2", 409},
		{"GET", "/yfs/v1/file?path=a/note&rev=" + url.QueryEscape(a.cursor(1)), 404},
		{"GET", "/yfs/v1/changes?after=old:2", 409},
		{"GET", "/yfs/v1/changes?after=" + url.QueryEscape(a.cursor(200)), 409},
		{"GET", "/yfs/v1/changes?after=" + url.QueryEscape(a.cursor(0)) + "&limit=1001", 400},
		{"POST", "/yfs/v1/file?path=a/note", 405},
	} {
		yfsHTTP(t, server, tc.method, tc.target, "", tc.status)
	}
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := page.Head, a.cursor(2); got != want {
		t.Errorf("head after rejected requests = %q, want %q", got, want)
	}
	// Retrying a conflicting upload must not leave an object on
	// disk.
	objects := filepath.Join(a.policy.Load().directory, "objects")
	before, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/note/child&mode=0644", "conflict", http.StatusConflict)
	}
	after, err := os.ReadDir(objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Errorf("object count after conflicts = %d, want %d", len(after), len(before))
	}
	// A missing-file deletion is still an accepted, ordered tombstone.
	data := yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/missing", "", 200)
	var ack struct {
		Seq int64 `json:"seq"`
	}
	if err := json.Unmarshal(data, &ack); err != nil {
		t.Fatal(err)
	}
	if ack.Seq != 3 {
		t.Errorf("delete seq = %d, want 3", ack.Seq)
	}
	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{"PUT", "a/directory/child", 200},
		{"PUT", "a/directory", 409},
		{"DELETE", "a/directory", 200},
		{"DELETE", "a/directory/child", 200},
		{"PUT", "a/directory", 200},
		{"PUT", "a/directory/child", 409},
		{"DELETE", "a/directory", 200},
		{"PUT", "a/directory/child", 200},
	} {
		yfsHTTP(t, server, tc.method, "/yfs/v1/file?path="+tc.path+"&mode=0644", "", tc.status)
	}
	yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/missing/child", "", 200)
}

func TestYFSHTTPRecordFailure(t *testing.T) {
	home := yfsHome(t)
	a, _ := yfsOpen(t, home)
	if _, err := a.db.ExecContext(t.Context(), `CREATE TRIGGER refuse BEFORE INSERT ON current
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/note&mode=0644", "applied", http.StatusInternalServerError)
	if got, err := os.ReadFile(filepath.Join(home, ".yfs", "0", "a", "note")); err != nil || string(got) != "seed" {
		t.Errorf("seed after record failure = %q, %v; want seed", got, err)
	}
	page, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := page.Head, a.cursor(2); got != want {
		t.Errorf("head after record failure = %q, want %q", got, want)
	}
	objects, err := os.ReadDir(filepath.Join(a.policy.Load().directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(objects), 2; got != want {
		t.Errorf("object count after record failure = %d, want %d", got, want)
	}
	if got := yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(2)), "", 200); string(got) != "seed" {
		t.Errorf("pinned revision after record failure = %q, want seed", got)
	}
}

func TestYFSWholeFileHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The bubble clock stands still, so
		// every change is accepted now.
		now := time.Now().Unix()
		home := yfsHome(t)
		a, _ := yfsOpen(t, home)
		server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
		body := strings.Repeat("large whole-file data\n", 250000)
		data := yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/run&mode=0755", body, 200)
		var ack struct {
			Cursor string `json:"cursor"`
			Seq    int64  `json:"seq"`
		}
		if err := json.Unmarshal(data, &ack); err != nil {
			t.Fatal(err)
		}
		if ack.Seq != 3 {
			t.Errorf("put seq = %d, want 3", ack.Seq)
		}
		want := sha256.Sum256([]byte(body))
		yfsWantAccepted(t, a, yfsEntry{
			Seq:  3,
			Path: "a/run",
			Size: int64(len(body)),
			Mode: 0o755,
		}, now)
		req, err := http.NewRequestWithContext(t.Context(), "GET", "http://example.com/yfs/v1/file?path=a/run&rev="+url.QueryEscape(ack.Cursor), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.New()
		n, err := io.Copy(digest, resp.Body)
		if err := errors.Join(err, resp.Body.Close()); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(digest.Sum(nil), want[:]) || n != int64(len(body)) {
			t.Errorf("download = %d bytes, digest %x; want %d, %x", n, digest.Sum(nil), len(body), want)
		}
		if got := resp.Header.Get("X-Yfs-Mode"); got != "755" {
			t.Errorf("executable mode = %q, want 755", got)
		}
		if resp.StatusCode != 200 {
			t.Errorf("download status = %d", resp.StatusCode)
		}
		yfsWantJSON(t, yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/run", "", 200), fmt.Sprintf(`{"cursor":%q,"seq":4}`, a.cursor(4)))
		yfsWantAccepted(t, a, yfsEntry{
			Seq:     4,
			Path:    "a/run",
			Deleted: true,
		}, now)
		got := yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/run&rev="+url.QueryEscape(ack.Cursor), "", 200)
		if string(got) != body {
			t.Error("pinned revision changed after delete")
		}
		yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/recent&mode=0644", "recent", 200)
		yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/recent", "", 200)
		for _, seq := range []int64{1, 2, 5, 6} {
			var (
				host     string
				accepted int64
			)
			if err := a.db.QueryRowContext(t.Context(), "SELECT host,accepted FROM changes WHERE seq=?", seq).Scan(&host, &accepted); err != nil {
				t.Fatal(err)
			}
			wantHost := "sandbox"
			if seq <= 2 {
				wantHost = "seed"
			}
			if host != wantHost || accepted != now {
				t.Errorf("audit seq %d = %q, %d; want %q, %d", seq, host, accepted, wantHost, now)
			}
		}
		// Age the first three uploads, then overwrite an old object today. Recovery
		// lasts seven full days after overwrite or deletion, regardless of when the
		// old bytes were accepted.
		if _, err := a.db.ExecContext(t.Context(), "UPDATE changes SET accepted=? WHERE seq<=3", time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/note&mode=0644", "replacement", 200)
		if err := a.prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, file := range []struct {
			path string
			seq  int64
			body string
		}{{"a/note", 2, "seed"}, {"a/run", 3, body}, {"a/recent", 5, "recent"}} {
			got := yfsHTTP(t, server, "GET", "/yfs/v1/file?path="+file.path+"&rev="+url.QueryEscape(a.cursor(file.seq)), "", 200)
			if string(got) != file.body {
				t.Errorf("recently superseded %s changed", file.path)
			}
		}
		// Only age the superseding changes for note and run. The recent deletion
		// still protects its old bytes, and current objects need no age limit.
		if _, err := a.db.ExecContext(t.Context(), "UPDATE changes SET accepted=? WHERE seq IN (4,7)", time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		var object string
		if err := a.db.QueryRowContext(t.Context(), "SELECT object FROM changes WHERE seq=3").Scan(&object); err != nil {
			t.Fatal(err)
		}
		// A failed removal must not mark the revision pruned or
		// prevent a retry.
		if err := a.objects.Rename(object, object+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := a.objects.Mkdir(object, 0o700); err != nil {
			t.Fatal(err)
		}
		child := filepath.Join(a.policy.Load().directory, "objects", object, "child")
		if err := os.WriteFile(child, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.prune(t.Context()); err == nil {
			t.Fatal("pruning a nonempty directory succeeded")
		}
		var pruned int
		if err := a.db.QueryRowContext(t.Context(), "SELECT pruned FROM changes WHERE seq=3").Scan(&pruned); err != nil {
			t.Fatal(err)
		}
		if pruned != 0 {
			t.Fatal("failed removal marked pruned")
		}
		if err := os.Remove(child); err != nil {
			t.Fatal(err)
		}
		if err := a.objects.Remove(object); err != nil {
			t.Fatal(err)
		}
		if err := a.objects.Rename(object+".saved", object); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := a.prune(t.Context()); err != nil {
				t.Fatal(err)
			}
			yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/run&rev="+url.QueryEscape(ack.Cursor), "", 404)
			yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(2)), "", 404)
			for _, file := range []struct {
				path string
				seq  int64
				body string
			}{{"a/bin", 1, "program"}, {"a/note", 7, "replacement"}, {"a/recent", 5, "recent"}} {
				got := yfsHTTP(t, server, "GET", "/yfs/v1/file?path="+file.path+"&rev="+url.QueryEscape(a.cursor(file.seq)), "", 200)
				if string(got) != file.body {
					t.Errorf("retained %s = %q, want %q", file.path, got, file.body)
				}
			}
		}
		var count, prunedCount int
		if err := a.db.QueryRowContext(t.Context(), "SELECT count(*),sum(pruned) FROM changes").Scan(&count, &prunedCount); err != nil {
			t.Fatal(err)
		}
		if count != 7 || prunedCount != 2 {
			t.Errorf("audit rows = %d, pruned = %d; want 7, 2", count, prunedCount)
		}
		yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(a.cursor(3)), "", 200), fmt.Sprintf(`{
			"cursor":%q,"head":%q,"more":false,"entries":[
				{"seq":4,"path":"a/run","size":0,"mode":0,"deleted":true},
				{"seq":6,"path":"a/recent","size":0,"mode":0,"deleted":true},
				{"seq":7,"path":"a/note","size":11,"mode":420,"deleted":false}
			]}`, a.cursor(7), a.cursor(7)))
	})
}

func yfsWantAccepted(t *testing.T, a *yfsAuthority, want yfsEntry, wantAccepted int64) {
	t.Helper()
	got := yfsEntry{Seq: want.Seq}
	var (
		host              string
		accepted, current int64
	)
	err := a.db.QueryRowContext(t.Context(), `SELECT path,size,mode,deleted,host,accepted,
		coalesce((SELECT current.seq FROM current WHERE current.path=changes.path), 0)
		FROM changes WHERE seq=?`, want.Seq).Scan(&got.Path, &got.Size, &got.Mode, &got.Deleted, &host, &accepted, &current)
	if err != nil {
		t.Errorf("read committed change %d at acknowledgment: %v", want.Seq, err)
		return
	}
	if got != want {
		t.Errorf("committed change at acknowledgment = %+v, want %+v", got, want)
	}
	if host != "sandbox" || accepted != wantAccepted {
		t.Errorf("audit seq %d at acknowledgment = %q, %d; want sandbox, %d", got.Seq, host, accepted, wantAccepted)
	}
	wantCurrent := want.Seq
	if want.Deleted {
		wantCurrent = 0
	}
	if current != wantCurrent {
		t.Errorf("current seq for %q at acknowledgment = %d, want %d", want.Path, current, wantCurrent)
	}
}

func TestYFSConcurrentUploadDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		home := yfsHome(t)
		a, _ := yfsOpen(t, home)
		started := make(chan struct{})
		finished := make(chan struct{})
		h := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PUT" {
				defer close(finished)
				r.Body = &yfsNotifyingBody{ReadCloser: r.Body, started: started}
			}
			h.ServeHTTP(w, r)
		}))
		reader, writer := io.Pipe()
		defer writer.Close()
		req, err := http.NewRequestWithContext(t.Context(), "PUT", "http://example.com/yfs/v1/file?path=a/note&mode=0644", reader)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = 3
		result := make(chan error, 1)
		go func() {
			resp, err := server.Client().Do(req)
			if err == nil {
				_, copyErr := io.Copy(io.Discard, resp.Body)
				err = errors.Join(copyErr, resp.Body.Close())
				if resp.StatusCode != 200 {
					err = fmt.Errorf("PUT status %d", resp.StatusCode)
				}
			}
			result <- err
		}()
		if _, err := writer.Write([]byte("n")); err != nil {
			t.Fatal(err)
		}
		<-started
		// A stream in progress is invisible, and does not hold up reads or deletes.
		if got := string(yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(2)), "", 200)); got != "seed" {
			t.Errorf("staged bytes visible: %q", got)
		}
		yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/note", "", 200)
		if _, err := writer.Write([]byte("ew")); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if got := string(yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(4)), "", 200)); got != "new" {
			t.Errorf("file at final PUT acknowledgment = %q, want new", got)
		}
		if got, err := os.ReadFile(filepath.Join(home, ".yfs", "0", "a", "note")); err != nil || string(got) != "seed" {
			t.Errorf("seed after changes = %q, %v; want seed", got, err)
		}
		<-finished
		var page yfsPage
		if err := json.Unmarshal(yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(a.cursor(2))+"&limit=1", "", 200), &page); err != nil {
			t.Fatal(err)
		}
		want := []yfsEntry{{
			Seq:  4,
			Path: "a/note",
			Size: 3,
			Mode: 0o644,
		}}
		if !reflect.DeepEqual(page.Entries, want) {
			t.Errorf("latest accepted state = %+v, want %+v", page.Entries, want)
		}
		if page.Cursor != a.cursor(4) || page.More {
			t.Errorf("latest page did not reach head: %+v", page)
		}
		if _, err := a.db.ExecContext(t.Context(), "UPDATE changes SET accepted=?", time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if err := a.prune(t.Context()); err != nil {
			t.Fatal(err)
		}
		yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(2)), "", 404)
		if got := string(yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(a.cursor(4)), "", 200)); got != "new" {
			t.Errorf("current upload after pruning = %q, want new", got)
		}
	})
}

type yfsNotifyingBody struct {
	io.ReadCloser
	started chan struct{}
	once    sync.Once
}

func (r *yfsNotifyingBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.once.Do(func() { close(r.started) })
	}
	return n, err
}

func TestYFSHTTPInterruptedUpload(t *testing.T) {
	a, _ := yfsOpen(t, yfsHome(t))
	h := &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)}
	req := httptest.NewRequestWithContext(t.Context(), "PUT", "/yfs/v1/file?path=a/note&mode=0644", strings.NewReader("part"))
	req.ContentLength = 10
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if got, want := w.Code, http.StatusBadRequest; got != want {
		t.Errorf("truncated upload status = %d, want %d", got, want)
	}
	snap, err := a.discover(t.Context(), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := snap.Head, a.cursor(2); got != want {
		t.Errorf("head after truncated upload = %q, want %q", got, want)
	}
}

func TestYFSDiscoveryHTTP(t *testing.T) {
	home := t.TempDir()
	a, closeA := yfsOpen(t, home)
	server := httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	epoch := a.epoch
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/policy", "", 200), fmt.Sprintf(`{"epoch":%q,"projects":{}}`, epoch))
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/bin&mode=0755", "program", 200)
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/note&mode=0644", "seed", 200)
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=q/notes&mode=0644", "new q\n", 200)
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/snapshot", "", 200), fmt.Sprintf(`{
		"cursor":%q,"head":%q,"more":false,"entries":[
			{"seq":1,"path":"a/bin","size":7,"mode":493,"deleted":false},
			{"seq":2,"path":"a/note","size":4,"mode":420,"deleted":false},
			{"seq":3,"path":"q/notes","size":6,"mode":420,"deleted":false}
		]}`, epoch+":3", epoch+":3"))
	yfsWantJSON(t, yfsHTTP(t, server, "DELETE", "/yfs/v1/file?path=a/note", "", 200),
		fmt.Sprintf(`{"cursor":%q,"seq":4}`, epoch+":4"))
	yfsWantJSON(t, yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=a/run&mode=0755", "payload", 200),
		fmt.Sprintf(`{"cursor":%q,"seq":5}`, epoch+":5"))
	yfsHTTP(t, server, "PUT", "/yfs/v1/file?path=q/last&mode=0644", "later", 200)
	server.Close()

	// Bypass admission to model a revision
	// accepted before profiles left YFS.
	const profile = ".config/yah/sys/system.md"
	object, err := a.stage(strings.NewReader("profile"), 7)
	if err != nil {
		t.Fatalf("stage profile fixture: %v", err)
	}
	tx, err := a.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("begin profile fixture: %v", err)
	}
	defer tx.Rollback()
	if _, err := a.record(t.Context(), tx, yfsEntry{
		Path: profile,
		Size: 7,
		Mode: 0o644,
	}, object, "sandbox"); err != nil {
		t.Fatalf("record profile fixture: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit profile fixture: %v", err)
	}
	if err := closeA(); err != nil {
		t.Fatal(err)
	}
	a, _ = yfsOpen(t, home)
	server = httptest.NewTestServer(t, &yfsHandler{authority: a, peers: yfsWhoIsFunc(yfsSandbox)})
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/snapshot", "", 200), fmt.Sprintf(`{
		"cursor":%q,"head":%q,"more":false,"entries":[
			{"seq":1,"path":"a/bin","size":7,"mode":493,"deleted":false},
			{"seq":5,"path":"a/run","size":7,"mode":493,"deleted":false},
			{"seq":6,"path":"q/last","size":5,"mode":420,"deleted":false},
			{"seq":3,"path":"q/notes","size":6,"mode":420,"deleted":false}
		]}`, epoch+":7", epoch+":7"))
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(epoch+":0")+"&limit=2", "", 200),
		fmt.Sprintf(`{"cursor":%q,"head":%q,"more":true,"entries":[
			{"seq":1,"path":"a/bin","size":7,"mode":493,"deleted":false},
			{"seq":3,"path":"q/notes","size":6,"mode":420,"deleted":false}
		]}`, epoch+":3", epoch+":7"))
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(epoch+":3")+"&limit=1", "", 200),
		fmt.Sprintf(`{"cursor":%q,"head":%q,"more":true,"entries":[
			{"seq":4,"path":"a/note","size":0,"mode":0,"deleted":true}
		]}`, epoch+":4", epoch+":7"))
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(epoch+":4")+"&limit=2", "", 200),
		fmt.Sprintf(`{"cursor":%q,"head":%q,"more":true,"entries":[
			{"seq":5,"path":"a/run","size":7,"mode":493,"deleted":false},
			{"seq":6,"path":"q/last","size":5,"mode":420,"deleted":false}
		]}`, epoch+":6", epoch+":7"))
	yfsWantJSON(t, yfsHTTP(t, server, "GET", "/yfs/v1/changes?after="+url.QueryEscape(epoch+":6")+"&limit=1", "", 200),
		fmt.Sprintf(`{"cursor":%q,"head":%q,"more":false,"entries":[]}`, epoch+":7", epoch+":7"))
	yfsHTTP(t, server, "GET", "/yfs/v1/file?path="+url.QueryEscape(profile)+"&rev="+url.QueryEscape(epoch+":7"), "", http.StatusForbidden)
	if got := string(yfsHTTP(t, server, "GET", "/yfs/v1/file?path=q/notes&rev="+url.QueryEscape(epoch+":3"), "", 200)); got != "new q\n" {
		t.Errorf("new letter revision after restart = %q, want %q", got, "new q\n")
	}
	if got := string(yfsHTTP(t, server, "GET", "/yfs/v1/file?path=a/note&rev="+url.QueryEscape(epoch+":2"), "", 200)); got != "seed" {
		t.Errorf("snapshot revision after restart = %q, want seed", got)
	}
}

func yfsWantJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}
