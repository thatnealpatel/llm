package yah

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/websocket"
	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/mirror"
	"patel.codes/llm/internal/yahd"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
)

type upgradeInventory struct {
	status *ipnstate.Status
	err    error
}

func (i *upgradeInventory) Status(context.Context) (*ipnstate.Status, error) { return i.status, i.err }

func fleetPeer(name string, roles ...string) *ipnstate.PeerStatus {
	tags := make([]string, len(roles))
	for i, role := range roles {
		tags[i] = "tag:yah-" + role
	}
	tagView := views.SliceOf(tags)
	return &ipnstate.PeerStatus{HostName: name, Tags: &tagView}
}

func fleetInventory() *ipnstate.Status {
	status := &ipnstate.Status{
		Self:         fleetPeer("privileged", "privileged"),
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.4")},
		Peer:         map[key.NodePublic]*ipnstate.PeerStatus{},
	}
	for i, role := range []string{"mirror", "supermarket", "proxy", "sandbox", "sandbox"} {
		peer := fleetPeer(fmt.Sprintf("%s%d", role, i), role, "privileged")
		peer.TailscaleIPs = []netip.Addr{netip.MustParseAddr(fmt.Sprintf("100.64.0.%d", i+10))}
		status.Peer[key.NewNode().Public()] = peer
	}
	return status
}

func TestFleetRetainsUnavailableHostsAndOrdersCombinedRoles(t *testing.T) {
	status := fleetInventory()
	for _, peer := range status.Peer {
		if peer.HostName == "sandbox4" {
			peer.TailscaleIPs = nil
		}
	}
	hosts, err := fleet(status)
	if err != nil {
		t.Fatalf("fleet: %v", err)
	}
	if len(hosts) != 5 {
		t.Fatalf("hosts = %d, want 5", len(hosts))
	}
	if host := hosts[len(hosts)-1]; host.name != "sandbox4" || host.address != "" {
		t.Errorf("unavailable sandbox = %+v", host)
	}
	if host := hosts[2]; host.name != "proxy2" || !slices.Equal(host.roles, []string{"proxy"}) {
		t.Errorf("proxy = %+v, want proxy2 with only proxy role", host)
	}
	for id, peer := range status.Peer {
		switch peer.HostName {
		case "proxy2":
			delete(status.Peer, id)
		case "supermarket1":
			peer.Tags = fleetPeer("", "supermarket", "proxy").Tags
		}
	}
	hosts, err = fleet(status)
	if err != nil {
		t.Fatalf("fleet with combined roles: %v", err)
	}
	if host := hosts[1]; host.name != "supermarket1" || !slices.Equal(host.roles, []string{"proxy", "supermarket"}) {
		t.Errorf("combined supermarket and proxy = %+v", host)
	}
}

func TestFleetSeparatesPrivilegeFromDeploymentRoles(t *testing.T) {
	for _, roles := range [][]string{{"privileged"}, {"privileged", "sandbox"}} {
		t.Run(strings.Join(roles, "+"), func(t *testing.T) {
			status := fleetInventory()
			status.Self = fleetPeer("self", roles...)
			status.Peer[key.NewNode().Public()] = fleetPeer("privileged-only", "privileged")
			hosts, err := fleet(status)
			if err != nil {
				t.Fatalf("fleet: %v", err)
			}
			var self *upgradeHost
			for i, host := range hosts {
				if host.name == "privileged-only" || slices.Contains(host.roles, "privileged") {
					t.Errorf("privilege included in deployment target: %+v", host)
				}
				if host.name == "self" {
					self = &hosts[i]
				}
			}
			if len(roles) == 1 {
				if self != nil {
					t.Errorf("privileged-only self = %+v, want excluded", self)
				}
				return
			}
			if self == nil {
				t.Fatalf("self with deployment role %s excluded", roles[1])
			}
			if self.address != "100.64.0.4" || !slices.Equal(self.roles, roles[1:]) {
				t.Errorf("self = %+v, want address 100.64.0.4 and roles %v", self, roles[1:])
			}
			if got, want := self.sandbox(), roles[1] == "sandbox"; got != want {
				t.Errorf("self sandbox = %t, want %t", got, want)
			}
		})
	}
}

func TestUpgradePresentReleaseAndPartialFailures(t *testing.T) {
	for _, test := range []struct {
		name, failedHost string

		noAddress bool
		wantErr   bool
		want      []string
	}{
		{name: "Success", want: []string{"100.64.0.10", "100.64.0.11", "100.64.0.12", "100.64.0.13", "100.64.0.14"}},
		{
			name:       "SandboxBestEffort",
			failedHost: "100.64.0.13",
			want:       []string{"100.64.0.10", "100.64.0.11", "100.64.0.12", "100.64.0.13", "100.64.0.14"},
		},
		{
			name:       "UnavailableSandbox",
			failedHost: "100.64.0.13",
			noAddress:  true,
			want:       []string{"100.64.0.10", "100.64.0.11", "100.64.0.12", "100.64.0.14"},
		},
		{
			name:       "MarketBlocksProxyAndDependents",
			failedHost: "100.64.0.11",
			wantErr:    true,
			want:       []string{"100.64.0.10", "100.64.0.11"},
		},
		{
			name:       "MirrorBlocksDownloads",
			failedHost: "100.64.0.10",
			wantErr:    true,
			want:       []string{"100.64.0.10"},
		},
		{
			name:       "ProxyBlocksSandboxes",
			failedHost: "100.64.0.12",
			wantErr:    true,
			want:       []string{"100.64.0.10", "100.64.0.11", "100.64.0.12"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			installReleaseFixture(t, root)
			artifacts := mirror.New(root)
			var (
				mu        sync.Mutex
				triggered []string
			)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host, port, err := net.SplitHostPort(r.Host)
				if err != nil {
					t.Errorf("request host = %s: %v", r.Host, err)
					w.WriteHeader(500)
					return
				}
				if port == "9001" {
					artifacts.ServeHTTP(w, r)
					return
				}
				switch r.URL.Path {
				case "/yetwork/peers":
					if got, want := r.Host, "100.64.0.12:9999"; got != want {
						t.Errorf("got discovery host %q, want %q", got, want)
					}
					_ = json.MarshalWrite(w, []any{})

				case "/upgrade":
					var request yahd.UpgradeRequest
					if err := json.UnmarshalRead(r.Body, &request); err != nil {
						t.Errorf("decode request: %v", err)
					}
					if request.Version != "v1.2.3" {
						t.Errorf("target = %s, want v1.2.3", request.Version)
					}
					mu.Lock()
					triggered = append(triggered, host)
					mu.Unlock()
					w.WriteHeader(202)
					_ = json.MarshalWrite(w, yahd.Operation{
						ID:     host,
						Target: "v1.2.3",
						State:  "running",
					})
				case "/status":
					state := "succeeded"
					if host == test.failedHost {
						state = "failed"
					}
					_ = json.MarshalWrite(w, yahd.Status{Operation: &yahd.Operation{
						ID:     host,
						Target: "v1.2.3",
						State:  state,
					}})
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			inventory := fleetInventory()
			if test.noAddress {
				for _, peer := range inventory.Peer {
					if len(peer.TailscaleIPs) > 0 && peer.TailscaleIPs[0].String() == test.failedHost {
						peer.TailscaleIPs = nil
					}
				}
			}
			t.Chdir(t.TempDir())
			client := &upgradeClient{
				http:      server.Client(),
				tailscale: &upgradeInventory{status: inventory},
			}
			err := client.upgrade(t.Context(), []string{"v1.2.3"})
			if test.wantErr {
				want := ErrUpgradeFailed
				if !errors.Is(err, want) {
					t.Errorf("upgrade error = %v, want %v", err, want)
				}
			} else if err != nil {
				t.Errorf("upgrade: %v", err)
			}
			mu.Lock()
			got := slices.Clone(triggered)
			mu.Unlock()
			slices.Sort(got)
			slices.Sort(test.want)
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("triggered hosts = %v, want %v", got, test.want)
			}
		})
	}
}

func TestUpgradeAdvisory(t *testing.T) {
	const (
		first  = "01a107e5-a7ee-71af-bdb7-3ed7ab186b9d"
		second = "01a0c545-f3c7-704b-94b9-a341b126255c"
	)
	for _, test := range []struct {
		name string
	}{
		{name: "Submitted"},
		{name: "ChatRejected"},
		{name: "DiscoveryFailed"},
		{name: "DiscoveryMalformed"},
		{name: "DiscoveryTimeout"},
		{name: "ChatTimeout"},
		{name: "MirrorFailed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				installReleaseFixture(t, root)
				artifacts := mirror.New(root)
				var (
					mu     sync.Mutex
					events []string
				)
				record := func(event string) {
					mu.Lock()
					defer mu.Unlock()
					events = append(events, event)
				}
				socket := websocket.Server{Handler: func(conn *websocket.Conn) {
					var message struct {
						Text string `json:"text"`
					}
					if err := hermes.Frame.Receive(conn, &message); err != nil {
						t.Errorf("receive advisory: %v", err)
						return
					}
					if got, want := message.Text, "A network upgrade is underway. You may encounter retryable interruptions over the next 3–5 minutes. No reply is required."; got != want {
						t.Errorf("advisory = %q, want %q", got, want)
					}
					path := conn.Request().URL.Path
					record(path)
					if test.name == "ChatTimeout" && strings.Contains(path, first) {
						var extra string
						if err := websocket.Message.Receive(conn, &extra); err == nil {
							t.Errorf("extra chat frame = %q, want connection closed", extra)
						}
						return
					}
					ack := map[string]string{"type": "submit", "result": "queued"}
					if strings.Contains(path, first) && test.name == "ChatRejected" {
						ack = map[string]string{"type": "submit", "error": "busy"}
					} else if strings.Contains(path, second) {
						ack["result"] = "accepted"
					}
					if err := hermes.Frame.Send(conn, ack); err != nil {
						t.Errorf("send acknowledgement: %v", err)
					}
				}}
				discoveryStarted := make(chan struct{})
				discoveryRelease := make(chan struct{})
				if test.name == "ChatTimeout" {
					go func() {
						<-discoveryStarted
						time.Sleep(2 * time.Second)
						close(discoveryRelease)
					}()
				}
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/yetwork/peers":
						record("discover")
						if got, want := r.Host, "100.64.0.12:9999"; got != want {
							t.Errorf("discovery host = %q, want %q", got, want)
						}
						if got, want := r.Method, http.MethodGet; got != want {
							t.Errorf("discovery method = %q, want %q", got, want)
						}
						switch test.name {
						case "DiscoveryFailed":
							w.WriteHeader(http.StatusServiceUnavailable)
						case "DiscoveryMalformed":
							_, _ = io.WriteString(w, "not JSON")
						case "DiscoveryTimeout":
							<-r.Context().Done()
						default:
							if test.name == "ChatTimeout" {
								close(discoveryStarted)
								<-discoveryRelease
							}
							_, _ = io.WriteString(w, `[{"machine":"one","sessions":[{"uuid":"`+first+`"}]},{"machine":"two","sessions":[{"uuid":"`+second+`"}]}]`)
						}
					case strings.HasSuffix(r.URL.Path, "/chat"):
						if got, want := r.Host, "100.64.0.12:9999"; got != want {
							t.Errorf("chat host = %q, want %q", got, want)
						}
						socket.ServeHTTP(w, r)
					case r.URL.Path == "/upgrade":
						if r.Host == "100.64.0.11:9998" {
							record("supermarket upgrade")
						}
						w.WriteHeader(http.StatusAccepted)
						_ = json.MarshalWrite(w, yahd.Operation{ID: r.Host, Target: "v1.2.3"})
					case r.URL.Path == "/status":
						state := "succeeded"
						if r.Host == "100.64.0.10:9998" {
							record("mirror status")
							if test.name == "MirrorFailed" {
								state = "failed"
							}
						}
						_ = json.MarshalWrite(w, yahd.Status{Operation: &yahd.Operation{
							ID:     r.Host,
							Target: "v1.2.3",
							State:  state,
						}})
					default:
						artifacts.ServeHTTP(w, r)
					}
				}))
				client := &upgradeClient{http: server.Client(), tailscale: &upgradeInventory{status: fleetInventory()}}
				start := time.Now()
				err := client.upgrade(t.Context(), []string{"v1.2.3"})
				if test.name == "MirrorFailed" {
					if !errors.Is(err, ErrUpgradeFailed) {
						t.Errorf("upgrade error = %v, want ErrUpgradeFailed", err)
					}
				} else if err != nil {
					t.Errorf("upgrade error = %v, want nil", err)
				}
				want := []string{"mirror status"}
				if test.name != "MirrorFailed" {
					want = append(want, "discover")
					switch test.name {
					case "Submitted", "ChatRejected", "ChatTimeout":
						want = append(want, "/yetwork/sessions/"+first+"/chat", "/yetwork/sessions/"+second+"/chat")
					}
					want = append(want, "supermarket upgrade")
				}
				mu.Lock()
				got := slices.Clone(events)
				mu.Unlock()
				if len(got) == 5 {
					slices.Sort(got[2:4])
				}
				if len(want) == 5 {
					slices.Sort(want[2:4])
				}
				if !slices.Equal(got, want) {
					t.Errorf("events = %v, want %v", got, want)
				}
				if test.name == "DiscoveryTimeout" || test.name == "ChatTimeout" {
					if got, want := time.Since(start), 6*time.Second; got != want {
						t.Errorf("upgrade duration = %v, want %v", got, want)
					}
				}
			})
		})
	}
}

func TestHostOperationOutcomes(t *testing.T) {
	for _, test := range []struct {
		name, state string
		status      int
		lost        bool
		want        error
	}{
		{
			name:  "Failed",
			state: "failed",
			want:  ErrUpgradeFailed,
		},
		{
			name: "LostOperation",
			lost: true,
			want: ErrOutcomeUnknown,
		},
		{
			name:   "ConflictingTarget",
			status: 409,
			want:   ErrUpgradeConflict,
		},
		{
			name:   "PollingDeadline",
			status: 503,
			want:   ErrOutcomeUnknown,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/upgrade" {
						if test.status == 409 {
							w.WriteHeader(409)
							return
						}
						w.WriteHeader(202)
						_ = json.MarshalWrite(w, yahd.Operation{ID: "operation", Target: "v1.2.3"})
						return
					}
					if test.status != 0 {
						w.WriteHeader(test.status)
						return
					}
					status := yahd.Status{}
					if !test.lost {
						status.Operation = &yahd.Operation{
							ID:     "operation",
							Target: "v1.2.3",
							State:  test.state,
						}
					}
					_ = json.MarshalWrite(w, status)
				}))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				c := &upgradeClient{http: server.Client()}
				err := c.upgradeHost(ctx, upgradeHost{address: "100.64.0.1"}, "v1.2.3")
				if !errors.Is(err, test.want) {
					t.Errorf("upgradeHost error = %v, want %v", err, test.want)
				}
				if test.status == 503 && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("poll error = %v, want deadline cause", err)
				}
			})
		})
	}
}

func TestHostOperationResponseSize(t *testing.T) {
	for _, test := range []struct {
		name, overflowPath string
		want               error
	}{
		{name: "AtLimit"},
		{
			name:         "AdmissionPastLimit",
			overflowPath: "/upgrade",
			want:         ErrOutcomeUnknown,
		},
		{
			name:         "StatusPastLimit",
			overflowPath: "/status",
			want:         ErrOutcomeUnknown,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const (
					admission = `{"id":"operation","target":"v1.2.3"}`
					status    = `{"operation":{"id":"operation","target":"v1.2.3","state":"succeeded"}}`
				)
				admissionBody := admission + strings.Repeat(" ", (64<<10)-len(admission))
				statusBody := status + strings.Repeat(" ", (1<<20)-len(status))
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body := statusBody
					if r.URL.Path == "/upgrade" {
						w.WriteHeader(http.StatusAccepted)
						body = admissionBody
					}
					if r.URL.Path == test.overflowPath {
						body += "{}"
					}
					fmt.Fprint(w, body)
				}))
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				c := &upgradeClient{http: server.Client()}
				err := c.upgradeHost(ctx, upgradeHost{address: "100.64.0.1"}, "v1.2.3")
				if !errors.Is(err, test.want) {
					t.Errorf("upgradeHost error = %v, want %v", err, test.want)
				}
				if test.overflowPath == "/status" {
					if cause, ok := errors.AsType[*http.MaxBytesError](err); !ok || cause.Limit != 1<<20 {
						t.Errorf("poll error = %v, want a 1 MiB limit error", err)
					}
				}
			})
		})
	}
}

func installReleaseFixture(t *testing.T, root string) {
	t.Helper()
	if err := mirror.Install(root, mirror.Upload{
		Version: "v1.2.3",
		Info:    []byte(`{"Version":"v1.2.3","Time":"2026-09-10T00:00:00Z"}`),
		Mod:     []byte("module patel.codes/llm\n"),
		Zip:     []byte("archive"),
	}); err != nil {
		t.Fatalf("install release fixture: %v", err)
	}
}

func TestAvailableClassifiesRemoteRelease(t *testing.T) {
	for _, test := range []struct {
		name    string
		missing []string
		listed  bool
		bad     string
		status  int
		present bool
		failed  bool
	}{
		{
			name:    "Present",
			listed:  true,
			present: true,
		},
		{name: "Absent", missing: []string{".info", ".mod", ".zip", "list"}},
		{name: "AbsentFromExistingMirror", missing: []string{".info", ".mod", ".zip"}},
		{
			name:    "Incomplete",
			missing: []string{".zip"},
			failed:  true,
		},
		{
			name:    "ListedButAbsent",
			missing: []string{".info", ".mod", ".zip"},
			listed:  true,
			failed:  true,
		},
		{name: "UnlistedArtifacts", failed: true},
		{
			name:   "ServerError",
			bad:    ".info",
			status: 503,
			failed: true,
		},
		{
			name:   "InvalidInfo",
			bad:    ".info",
			failed: true,
		},
		{
			name:   "InvalidModule",
			bad:    ".mod",
			failed: true,
		},
		{
			name:   "EmptyArchive",
			bad:    ".zip",
			failed: true,
		},
		{
			name:   "ListUnavailable",
			listed: true,
			bad:    "list",
			status: 500,
			failed: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				suffix := strings.TrimPrefix(r.URL.Path, "/patel.codes/llm/@v/v1.2.3")
				if r.URL.Path == "/patel.codes/llm/@v/list" {
					suffix = "list"
				}
				for _, missing := range test.missing {
					if suffix == missing {
						w.WriteHeader(http.StatusNotFound)
						return
					}
				}
				if suffix == test.bad && test.status != 0 {
					w.WriteHeader(test.status)
					return
				}
				if suffix == test.bad {
					if suffix == ".zip" {
						w.Header().Set("Content-Length", "0")
						return
					}
					_, _ = fmt.Fprint(w, "invalid")
					return
				}
				switch suffix {
				case ".info":
					_, _ = fmt.Fprint(w, `{"Version":"v1.2.3","Time":"2026-09-10T00:00:00Z"}`)
				case ".mod":
					_, _ = fmt.Fprint(w, "module patel.codes/llm\n")
				case ".zip":
					w.Header().Set("Content-Length", "100")
				case "list":
					if test.listed {
						_, _ = fmt.Fprintln(w, "v1.2.3")
					} else {
						_, _ = fmt.Fprintln(w, "v1.0.0")
					}
				default:
					t.Errorf("unexpected artifact path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			client := server.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			present, err := availableRelease(t.Context(), client, server.URL, "v1.2.3")
			if present != test.present {
				t.Errorf("present = %t, want %t", present, test.present)
			}
			if test.failed {
				if !errors.Is(err, errRemoteRelease) {
					t.Errorf("error = %v, want errRemoteRelease", err)
				}
			} else if err != nil {
				t.Errorf("Available: %v", err)
			}
		})
	}
}

func TestAvailableTransportFailureIsNotAbsence(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	present, err := availableRelease(ctx, server.Client(), server.URL, "v1.2.3")
	if present || !errors.Is(err, errRemoteRelease) || !errors.Is(err, context.Canceled) {
		t.Errorf("Available = %t, %v, want false and transport cancellation", present, err)
	}
}

func gitRun(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //yah:exempt exectest: Release publication must be exercised against real local Git repositories and a bare remote.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_DATE=2026-09-10T00:00:00Z", "GIT_COMMITTER_DATE=2026-09-10T00:00:00Z")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return output
}

func writeReleaseFile(t *testing.T, source, name, content string) {
	t.Helper()
	path := filepath.Join(source, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("create source directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write source: %v", err)
	}
}

func releaseRepository(t *testing.T) (string, string) {
	t.Helper()
	source, remote := t.TempDir(), t.TempDir()
	gitRun(t, remote, "init", "--bare", "--quiet")
	gitRun(t, source, "init", "--quiet", "--initial-branch=main")
	gitRun(t, source, "config", "user.name", "Release Test")
	gitRun(t, source, "config", "user.email", "release@example.invalid")
	gitRun(t, source, "config", "commit.gpgsign", "false")
	gitRun(t, source, "config", "tag.gpgsign", "false")
	writeReleaseFile(t, source, "go.mod", "module patel.codes/llm\n")
	writeReleaseFile(t, source, "yah.go", "package yah\n")
	writeReleaseFile(t, source, ".gitignore", ".jj/\nignored\n")
	gitRun(t, source, "add", ".")
	gitRun(t, source, "commit", "--quiet", "-m", "release fixture")
	gitRun(t, source, "tag", "-a", "v1.2.3", "-m", "release")
	gitRun(t, source, "remote", "add", "gerrit", remote)
	writeReleaseFile(t, source, ".jj/repo/store", "local jj metadata\n")
	writeReleaseFile(t, source, "ignored", "not release source\n")
	return source, remote
}

type upgradeDeadlineTransport struct {
	t *testing.T
	http.RoundTripper
}

func (tr upgradeDeadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	want := 30 * time.Second
	if req.Method == http.MethodPost && req.URL.Path == "/" {
		want = 2 * time.Minute
	} else if req.URL.Path == "/yetwork/peers" {
		want = 6 * time.Second
	}
	deadline, ok := req.Context().Deadline()
	if left := time.Until(deadline); !ok || left > want || left < want-time.Second {
		tr.t.Errorf("%s %s: time left %v, want about %v", req.Method, req.URL, left, want)
	}
	return tr.RoundTripper.RoundTrip(req)
}

func TestUpgradePublishesTaggedReleaseBeforeTriggering(t *testing.T) {
	for _, test := range []struct {
		name       string
		pushFails  bool
		uploadFail bool
	}{
		{name: "Published"},
		{name: "PushFailurePreventsUpload", pushFails: true},
		{name: "UploadFailureCanRetryPushedTag", uploadFail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, remote := releaseRepository(t)
			if test.pushFails {
				gitRun(t, source, "remote", "set-url", "gerrit", filepath.Join(t.TempDir(), "missing.git"))
			}
			root := t.TempDir()
			artifacts, uploader := mirror.New(root), mirror.UploadHandler(root)
			var mu sync.Mutex
			uploads, triggers := 0, 0
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, port, err := net.SplitHostPort(r.Host)
				if err != nil {
					t.Errorf("request address: %v", err)
					w.WriteHeader(500)
					return
				}
				switch port {
				case "9001":
					artifacts.ServeHTTP(w, r)
				case "9999":
					if _, err := os.Stat(filepath.Join(remote, "refs", "tags", "v1.2.3")); err != nil {
						t.Errorf("release uploaded before tag exists on remote: %v", err)
					}
					mu.Lock()
					uploads++
					fail := test.uploadFail && uploads == 1
					mu.Unlock()
					if fail {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					uploader.ServeHTTP(w, r)
				case "9998":
					if _, err := os.Stat(filepath.Join(root, "patel.codes", "llm", "@v", "v1.2.3.zip")); err != nil {
						t.Errorf("host triggered before release publication: %v", err)
					}
					if r.URL.Path == "/upgrade" {
						mu.Lock()
						triggers++
						mu.Unlock()
						w.WriteHeader(202)
						_ = json.MarshalWrite(w, yahd.Operation{ID: r.Host, Target: "v1.2.3"})
					} else {
						_ = json.MarshalWrite(w, yahd.Status{Operation: &yahd.Operation{
							ID:     r.Host,
							Target: "v1.2.3",
							State:  "succeeded",
						}})
					}
				default:
					t.Errorf("unexpected port %s", port)
					w.WriteHeader(404)
				}
			}))
			t.Chdir(source)
			var output bytes.Buffer
			client := newUpgradeClient()
			client.http.Transport = upgradeDeadlineTransport{t, server.Client().Transport}
			client.tailscale = &upgradeInventory{status: fleetInventory()}
			client.output = &output
			err := client.upgrade(t.Context(), []string{"v1.2.3"})
			phases := []string{"checking release v1.2.3", "generating release v1.2.3 from tag", "pushing release tag v1.2.3"}
			if !test.pushFails {
				phases = append(phases, "uploading release v1.2.3")
				if !test.uploadFail {
					phases = append(phases, "checking published release v1.2.3", "mirror0 (mirror): upgrading to v1.2.3", "mirror0: succeeded", "supermarket1 (supermarket): upgrading to v1.2.3", "supermarket1: succeeded", "sandbox upgrades: 2 hosts remaining", "sandbox upgrades: 1 hosts remaining", "sandbox upgrades: 0 hosts remaining")
				}
			}
			last := -1
			for _, phase := range phases {
				position := strings.Index(output.String(), "  "+phase)
				if position <= last {
					t.Errorf("progress phase %q at %d, want after %d: %q", phase, position, last, output.String())
				}
				last = position
			}
			if !strings.HasSuffix(output.String(), "\n") {
				t.Errorf("progress termination = %q, want newline", output.String())
			}
			if test.pushFails || test.uploadFail {
				if err == nil {
					t.Errorf("upgrade error = nil, want publication failure")
				}
				mu.Lock()
				gotUploads, gotTriggers := uploads, triggers
				mu.Unlock()
				wantUploads := 0
				if test.uploadFail {
					wantUploads = 1
				}
				if gotUploads != wantUploads || gotTriggers != 0 {
					t.Errorf("uploads, triggers = %d, %d, want %d, 0", gotUploads, gotTriggers, wantUploads)
				}
				if test.pushFails {
					return
				}
				if err := client.upgrade(t.Context(), []string{"v1.2.3"}); err != nil {
					t.Fatalf("retry publication with existing remote tag: %v", err)
				}
			} else if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			mu.Lock()
			gotTriggers := triggers
			mu.Unlock()
			if gotTriggers != 5 {
				t.Errorf("triggered hosts = %d, want 5", gotTriggers)
			}
			gotTag := gitRun(t, remote, "rev-parse", "refs/tags/v1.2.3")
			wantTag := gitRun(t, source, "rev-parse", "refs/tags/v1.2.3")
			if !bytes.Equal(gotTag, wantTag) {
				t.Errorf("remote tag = %q, want %q", gotTag, wantTag)
			}
			archive, err := zip.OpenReader(filepath.Join(root, "patel.codes", "llm", "@v", "v1.2.3.zip"))
			if err != nil {
				t.Fatalf("read module archive: %v", err)
			}
			defer archive.Close()
			files := make(map[string]string)
			for _, file := range archive.File {
				reader, err := file.Open()
				if err != nil {
					t.Fatalf("open archived source: %v", err)
				}
				body, err := io.ReadAll(reader)
				reader.Close()
				if err != nil {
					t.Fatalf("read archived source: %v", err)
				}
				files[strings.TrimPrefix(file.Name, "patel.codes/llm@v1.2.3/")] = string(body)
			}
			wantFiles := map[string]string{"go.mod": "module patel.codes/llm\n", "yah.go": "package yah\n", ".gitignore": ".jj/\nignored\n"}
			if !reflect.DeepEqual(files, wantFiles) {
				t.Errorf("archive files = %v, want only tagged files %v", files, wantFiles)
			}
		})
	}
}

func TestAbsentReleaseRequiresCleanExactRootCheckout(t *testing.T) {
	for _, name := range []string{"Subdirectory", "DirtySource", "UntrackedSource", "WrongTag", "MissingTag", "WrongModule"} {
		t.Run(name, func(t *testing.T) {
			source, remote := releaseRepository(t)
			switch name {
			case "Subdirectory":
				source = filepath.Join(source, ".jj")
			case "DirtySource":
				writeReleaseFile(t, source, "yah.go", "package changed\n")
			case "UntrackedSource":
				writeReleaseFile(t, source, "other.go", "package yah\n")
			case "WrongTag":
				gitRun(t, source, "commit", "--quiet", "--allow-empty", "-m", "after tag")
			case "MissingTag":
				gitRun(t, source, "tag", "-d", "v1.2.3")
			case "WrongModule":
				writeReleaseFile(t, source, "go.mod", "module example.invalid/other\n")
				gitRun(t, source, "add", "go.mod")
				gitRun(t, source, "commit", "--quiet", "-m", "wrong module")
				gitRun(t, source, "tag", "--force", "v1.2.3")
			}
			requests := 0
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; w.WriteHeader(404) }))
			t.Chdir(source)
			c := &upgradeClient{
				http:      server.Client(),
				tailscale: &upgradeInventory{status: fleetInventory()},
			}
			err := c.upgrade(t.Context(), []string{"v1.2.3"})
			if !errors.Is(err, errReleaseSource) {
				t.Errorf("upgrade error = %v, want errReleaseSource", err)
			}
			if requests != 4 {
				t.Errorf("requests = %d, want only 4 read probes and no writes", requests)
			}
			if _, err := os.Stat(filepath.Join(remote, "refs", "tags", "v1.2.3")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("remote tag stat = %v, want no push before source validation", err)
			}
		})
	}
}

func TestUpgradeBoundsConcurrentSandboxesAfterControlPlane(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "IndependentSandboxFailure"
		if canceled {
			name = "CancellationLeavesQueuedHostsNotTriggered"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inventory := fleetInventory()
				for i := 0; i < 34; i++ {
					peer := fleetPeer(fmt.Sprintf("sandbox-extra%d", i), "sandbox")
					peer.TailscaleIPs = []netip.Addr{netip.MustParseAddr(fmt.Sprintf("100.64.0.%d", i+20))}
					inventory.Peer[key.NewNode().Public()] = peer
				}
				hosts, err := fleet(inventory)
				if err != nil {
					t.Fatalf("fleet: %v", err)
				}
				root := t.TempDir()
				installReleaseFixture(t, root)
				artifacts := mirror.New(root)
				started := make(chan string, 36)
				release := make(chan struct{})
				var mu sync.Mutex
				completed := make(map[string]bool)
				admitted := make(map[string]bool)
				active, peak := 0, 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					address, port, err := net.SplitHostPort(r.Host)
					if err != nil {
						t.Errorf("request address: %v", err)
						w.WriteHeader(500)
						return
					}
					if port == "9001" {
						artifacts.ServeHTTP(w, r)
						return
					}
					sandbox := slices.ContainsFunc(hosts, func(host upgradeHost) bool { return host.address == address && host.sandbox() })
					if r.URL.Path == "/upgrade" {
						mu.Lock()
						admitted[address] = true
						if address != hosts[0].address && !completed[hosts[0].address] {
							t.Errorf("%s admitted before mirror completed", address)
						}

						if address == "100.64.0.12" && !completed["100.64.0.11"] {
							t.Errorf("proxy admitted before supermarket completed")
						}
						if sandbox {
							for _, host := range hosts {
								if !host.sandbox() && !completed[host.address] {
									t.Errorf("sandbox admitted before control-plane host %s completed", host.name)
								}
							}
							active++
							peak = max(peak, active)
						}
						mu.Unlock()
						if sandbox {
							started <- address
						}
						w.WriteHeader(202)
						_ = json.MarshalWrite(w, yahd.Operation{ID: address, Target: "v1.2.3"})
						return
					}
					if sandbox {
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					mu.Lock()
					completed[address] = true
					if sandbox {
						active--
					}
					mu.Unlock()
					state := "succeeded"
					if address == "100.64.0.13" {
						state = "failed"
					}
					_ = json.MarshalWrite(w, yahd.Status{Operation: &yahd.Operation{
						ID:     address,
						Target: "v1.2.3",
						State:  state,
					}})
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var output upgradeOutput
				client := &upgradeClient{
					http:      server.Client(),
					tailscale: &upgradeInventory{status: inventory},
					output:    &output,
				}
				result := make(chan error, 1)
				go func() { result <- client.upgrade(ctx, []string{"v1.2.3"}) }()
				admissionCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				defer stop()
				for range 32 {
					select {
					case <-started:
					case <-admissionCtx.Done():
						t.Fatalf("32 sandboxes were not admitted concurrently: %v", context.Cause(admissionCtx))
					}
				}
				synctest.Wait()
				mu.Lock()
				gotPeak, gotAdmitted := peak, len(admitted)
				mu.Unlock()
				if gotPeak != 32 || gotAdmitted != 35 {
					t.Errorf("peak sandbox operations, admitted hosts = %d, %d, want 32, 35", gotPeak, gotAdmitted)
				}
				before := output.String()
				time.Sleep(2160 * time.Millisecond)
				synctest.Wait()
				updates := strings.TrimPrefix(output.String(), before)
				if !strings.Contains(updates, "  2s  sandbox upgrades: 36 hosts remaining\x1b[K") {
					t.Errorf("progress during sandbox wait = %q, want elapsed seconds before remaining count", updates)
				}
				if canceled {
					cancel()
				} else {
					release <- struct{}{}
					synctest.Wait()
					mu.Lock()
					gotActive, gotAdmitted := active, len(admitted)
					mu.Unlock()
					if gotActive != 32 || gotAdmitted != 36 {
						t.Errorf("active and admitted after one completes = %d, %d, want 32, 36", gotActive, gotAdmitted)
					}
					close(release)
				}
				err = <-result
				if canceled {
					if !errors.Is(err, context.Canceled) {
						t.Errorf("upgrade error = %v, want context.Canceled", err)
					}
				} else if err != nil {
					t.Errorf("upgrade error = %v, want sandbox failure to remain best effort", err)
				}
				last := -1
				for remaining := 36; remaining >= 0; remaining-- {
					phase := fmt.Sprintf("  sandbox upgrades: %d hosts remaining", remaining)
					position := strings.Index(output.String(), phase)
					if position <= last {
						t.Errorf("countdown %d at %d, want after %d: %q", remaining, position, last, output.String())
					}
					last = position
				}
				if !strings.HasSuffix(output.String(), "\n") {
					t.Errorf("progress termination = %q, want newline", output.String())
				}
				if !canceled {
					marker := "sandbox3 (sandbox): host upgrade failed:"
					position := strings.Index(output.String(), marker)
					if position < 0 {
						t.Errorf("progress = %q, want permanent sandbox failure", output.String())
					} else {
						line, _, found := strings.Cut(output.String()[position:], "\n")
						if !found || strings.Contains(line, "\r") {
							t.Errorf("failure line = %q, want newline without overwrite", line)
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if !canceled && len(admitted) != 39 {
					t.Errorf("admitted hosts = %d, want all 39", len(admitted))
				}
				if canceled {
					if len(admitted) != 35 {
						t.Errorf("admitted hosts after cancellation = %d, want 35", len(admitted))
					}
					for _, host := range hosts {
						if !admitted[host.address] && !strings.Contains(output.String(), host.name+" (sandbox): not triggered:") {
							t.Errorf("queued host %s not reported as not triggered: %s", host.name, output.String())
						}
					}
				}
			})
		})
	}
}

type upgradeOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (o *upgradeOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.Write(data)
}

func (o *upgradeOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.String()
}

func TestUpgradeProgressAnimation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output upgradeOutput
		progress := &upgradeProgress{output: &output}
		progress.update("reading tailnet inventory")
		synctest.Wait()
		for i, frame := range []string{"   ", ">  ", ">> ", ">>>", ">>>", "   "} {
			if i != 0 {
				time.Sleep(120 * time.Millisecond)
				synctest.Wait()
			}
			if got, want := output.String(), "\r"+frame+"  0s  reading tailnet inventory\x1b[K"; !strings.HasSuffix(got, want) {
				t.Errorf("frame %d output = %q, want suffix %q", i, got, want)
			}
		}
		time.Sleep(42*time.Second - 600*time.Millisecond)
		synctest.Wait()
		progress.update("supermarket (supermarket): upgrading to v0.0.54")
		if got, want := output.String(), "  42s  supermarket (supermarket): upgrading to v0.0.54\x1b[K"; !strings.HasSuffix(got, want) {
			t.Errorf("new phase = %q, want suffix %q without resetting elapsed time", got, want)
		}
		progress.message("sandbox (sandbox): %v", ErrUpgradeFailed)
		before := output.String()
		if want := "\r\x1b[Ksandbox (sandbox): host upgrade failed\n\r"; !strings.Contains(before, want) {
			t.Errorf("error output = %q, want cleared line, permanent error, then progress redraw", before)
		}
		time.Sleep(2160 * time.Millisecond)
		synctest.Wait()
		if got := output.String(); !strings.HasPrefix(got, before) || !strings.Contains(strings.TrimPrefix(got, before), "  44s  supermarket (supermarket): upgrading to v0.0.54\x1b[K") {
			t.Errorf("progress after error = %q, want preserved error and continued elapsed time", got)
		}
		progress.update("done")
		if got := output.String(); !strings.HasSuffix(got, "  44s  done\x1b[K") {
			t.Errorf("shorter status = %q, want line cleared after done", got)
		}
		progress.finish()
		finished := output.String()
		if !strings.HasSuffix(finished, "\x1b[K\n") {
			t.Errorf("finished output = %q, want final newline", finished)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := output.String(); got != finished {
			t.Errorf("output changed after finish: %q", strings.TrimPrefix(got, finished))
		}
	})
}
