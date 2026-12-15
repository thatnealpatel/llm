package yahd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/yetwork"
)

func TestGoBinDir(t *testing.T) {
	for _, name := range []string{"ConfiguredGOBIN", "FirstGOPATH", "DefaultGOPATH"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatalf("create home: %v", err)
			}
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("GOENV", filepath.Join(root, "goenv"))
			t.Setenv("GOBIN", "")
			t.Setenv("GOPATH", "")
			if err := runCommand(t.Context(), nil, "go", "telemetry", "off"); err != nil {
				t.Fatalf("disable Go telemetry: %v", err)
			}

			var want string
			switch name {
			case "ConfiguredGOBIN":
				want = filepath.Join(root, "configured-bin")
				if err := runCommand(t.Context(), nil, "go", "env", "-w", "GOBIN="+want); err != nil {
					t.Fatalf("configure GOBIN: %v", err)
				}
			case "FirstGOPATH":
				first := filepath.Join(root, "first")
				gopath := first + string(os.PathListSeparator) + filepath.Join(root, "second")
				if err := runCommand(t.Context(), nil, "go", "env", "-w", "GOPATH="+gopath); err != nil {
					t.Fatalf("configure GOPATH: %v", err)
				}
				want = filepath.Join(first, "bin")
			case "DefaultGOPATH":
				want = filepath.Join(home, "go", "bin")
			}

			got, err := GoBinDir(t.Context())
			if err != nil {
				t.Fatalf("GoBinDir: %v", err)
			}
			if got != want {
				t.Errorf("GoBinDir = %q, want %q", got, want)
			}
		})
	}
}

func TestUpgradePreservesNativeGOBIN(t *testing.T) {
	bin := t.TempDir()
	goCommand := filepath.Join(bin, "go")
	if err := os.WriteFile(goCommand, []byte("#!/bin/sh\nprintf '%s' \"$GOBIN\" >\"$RESULT\"\n"), 0o700); err != nil {
		t.Fatalf("create go command: %v", err)
	}
	result := filepath.Join(t.TempDir(), "gobin")
	want := filepath.Join(t.TempDir(), "native-bin")
	t.Setenv("PATH", bin)
	t.Setenv("GOBIN", want)
	t.Setenv("RESULT", result)
	executor := &Executor{
		Config: &Config{MirrorURL: "http://mirror.invalid", Roles: []string{"sandbox"}},
		BinDir: filepath.Join(t.TempDir(), "inspection-bin"),
	}
	if err := executor.Upgrade(t.Context(), "v1.2.3"); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	got, err := os.ReadFile(result)
	if err != nil {
		t.Fatalf("read observed GOBIN: %v", err)
	}
	if string(got) != want {
		t.Errorf("upgrade GOBIN = %q, want native value %q", got, want)
	}
}

func TestHealthWaitDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu       sync.Mutex
			requests int
		)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/patel.codes/llm/@v/list" {
				t.Errorf("health path = %q, want module version list", r.URL.Path)
			}
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		executor := &Executor{Host: "100.64.0.1", HTTPClient: server.Client()}
		started := time.Now()
		err := executor.waitHealthy(t.Context(), "mirror", "v1.2.3")
		if !errors.Is(err, ErrHealth) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("health error = %v, want ErrHealth and DeadlineExceeded", err)
		}
		if elapsed := time.Since(started); elapsed != time.Minute {
			t.Errorf("health wait = %v, want 1m", elapsed)
		}
		mu.Lock()
		got := requests
		mu.Unlock()
		if got < 2 {
			t.Errorf("health requests = %d, want retries", got)
		}
	})
}

func TestHealthWaitsForTargetVersionAndHealthyInfo(t *testing.T) {
	for _, test := range []struct {
		name    string
		service string
		info    yetwork.ServerInfo
	}{
		{
			name:    "ProxyVersion",
			service: "proxy",
			info:    yetwork.ServerInfo{Version: "v1.2.2", Health: map[string]string{"/v1/": "ok"}},
		},
		{
			name:    "SupermarketVersion",
			service: "supermarket",
			info:    yetwork.ServerInfo{Version: "v1.2.2", Health: map[string]string{"/logs": "ok"}},
		},
		{
			name:    "ProxyHealth",
			service: "proxy",
			info:    yetwork.ServerInfo{Version: "v1.2.3", Health: map[string]string{"/v1/": "starting"}},
		},
		{
			name:    "SupermarketHealth",
			service: "supermarket",
			info:    yetwork.ServerInfo{Version: "v1.2.3", Health: map[string]string{"/logs": "starting"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					mu       sync.Mutex
					requests int
				)
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/status" {
						t.Errorf("health path = %q, want /status", r.URL.Path)
					}
					mu.Lock()
					requests++
					request := requests
					mu.Unlock()
					info := test.info
					if request > 1 {
						info = yetwork.ServerInfo{Version: "v1.2.3", Health: map[string]string{"/service": "ok"}}
					}
					_ = json.MarshalWrite(w, info)
				}))
				executor := &Executor{Host: "100.64.0.1", HTTPClient: server.Client()}
				started := time.Now()
				if err := executor.waitHealthy(t.Context(), test.service, "v1.2.3"); err != nil {
					t.Fatalf("health: %v", err)
				}
				if elapsed := time.Since(started); elapsed != 2*time.Second {
					t.Errorf("health wait = %v, want 2s", elapsed)
				}
				mu.Lock()
				got := requests
				mu.Unlock()
				if got != 2 {
					t.Errorf("health requests = %d, want 2", got)
				}
			})
		})
	}
}

func TestHealthAcceptsAvailableServices(t *testing.T) {
	for _, test := range []struct {
		name    string
		service string
		health  map[string]string
	}{
		{name: "Mirror", service: "mirror"},
		{
			name:    "DisabledOptionalProxyFeatures",
			service: "proxy",
			health:  map[string]string{"/v1/": "ok", "/search/": "disabled"},
		},
		{
			name:    "DegradedOptionalSupermarketPlugin",
			service: "supermarket",
			health:  map[string]string{"/logs": "ok", "/plugin": "degraded: unavailable"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if test.service == "mirror" {
						_, _ = w.Write([]byte("v1.2.3\n"))
						return
					}
					_ = json.MarshalWrite(w, yetwork.ServerInfo{Version: "v1.2.3", Health: test.health})
				}))
				executor := &Executor{Host: "100.64.0.1", HTTPClient: server.Client()}
				started := time.Now()
				if err := executor.waitHealthy(t.Context(), test.service, "v1.2.3"); err != nil {
					t.Fatalf("health: %v", err)
				}
				if elapsed := time.Since(started); elapsed != 0 {
					t.Errorf("health wait = %v, want no retries", elapsed)
				}
			})
		})
	}
}

func TestInstalledReportsDiskWithoutExecuting(t *testing.T) {
	executor := &Executor{Config: &Config{Roles: []string{"proxy", "sandbox"}}, BinDir: t.TempDir()}
	installed := executor.Installed()
	if len(installed) != 3 {
		t.Errorf("installed count = %d, want yah, yahd and proxy", len(installed))
	}
	for _, name := range []string{"yah", "yahd", "proxy"} {
		if binary := installed[name]; binary.Version != "" || binary.Error == "" {
			t.Errorf("%s = %+v, want missing file error without version", name, binary)
		}
	}
}

func TestDiskPressure(t *testing.T) {
	const mounts = "tmpfs 99 1\n/dev/vda 80 20\n"
	if diskPressure(mounts) {
		t.Error("full tmpfs and exactly 80% on vda triggered cleanup")
	}
	if !diskPressure(mounts + "/dev/vdb1 81 20\n") {
		t.Error("missed a second disk just over 80%")
	}
}
