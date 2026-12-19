// Package koa implements the agent client for fleet services and public Go Gerrit.
// It never holds credentials.
package koa

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

var (
	// ErrTrustBoundary reports a request refused by the proxy or Gerrit.
	ErrTrustBoundary = errors.New("refused at the trust boundary; do not retry, report to the USER")

	errGerritUnavailable = errors.New("unavailable with KOA_GERRIT=go")
	errGerritTarget      = errors.New("unknown KOA_GERRIT value")
)

// statusError reports a non-2xx HTTP response status.
type statusError int

func (e statusError) Error() string {
	return fmt.Sprintf("%d %s", int(e), http.StatusText(int(e)))
}

const maxResponse = 16 << 20

// Env is the process environment koa runs in.
type Env struct {
	Tailscale  yetwork.StatusClient
	Client     *http.Client
	Stdout     io.Writer
	Stderr     io.Writer
	SessionTag string
	Gerrit     string
}

// SessionTag returns the agent session
// marker, preferring Yah over standalone
// Claude, or empty when its ID is absent.
func SessionTag() (string, error) {
	name, prefix := "YAH_SESSION", "Yah-Session: "
	if os.Getenv(name) == "" && os.Getenv("CLAUDECODE") == "1" {
		name, prefix = "CLAUDE_CODE_SESSION_ID", "Claude-Session: "
	}
	session := os.Getenv(name)
	for _, r := range session {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("%s must be a single token", name)
		}
	}
	if session == "" {
		return "", nil
	}
	return prefix + session, nil
}

// Run executes one koa command.
func Run(ctx context.Context, env *Env, args []string) error {
	if len(args) == 0 {
		return help(env, "", false)
	}
	if args[0] == "help" {
		return help(env, strings.Join(args[1:], " "), false)
	}
	if helpFlag(args[0]) {
		return help(env, "", true)
	}
	name, rest := args[0], args[1:]
	if len(rest) > 0 && (helpFlag(rest[0]) || rest[0] == "help") {
		return help(env, name, true)
	}
	if name != "notify" {
		if len(rest) == 0 {
			return fmt.Errorf("%s requires a verb; run 'koa help %s' for details", name, name)
		}
		name, rest = name+" "+rest[0], rest[1:]
		if len(rest) > 0 && helpFlag(rest[0]) {
			return help(env, name, true)
		}
	}
	err := run(ctx, env, name, rest)
	if err == flag.ErrHelp {
		return help(env, name, true)
	}
	if err == errUsage {
		t, _ := lookupTopic(name)
		return fmt.Errorf("usage: %s", t.usage())
	}
	return err
}

func run(ctx context.Context, env *Env, name string, rest []string) error {
	noun, verb, _ := strings.Cut(name, " ")
	k := &koa{env: env, bases: map[string]string{}}
	switch name {
	case "gerrit abandon", "gerrit comment", "gerrit submit", "gerrit view", "gerrit patch", "gerrit search":
		switch env.Gerrit {
		case "", "supermarket":
		case "go":
			if name == "gerrit abandon" || name == "gerrit comment" || name == "gerrit submit" {
				return fmt.Errorf("%s is %w", name, errGerritUnavailable)
			}
		default:
			return fmt.Errorf("%w %q: want supermarket or go", errGerritTarget, env.Gerrit)
		}
	}
	timeout := 30 * time.Second
	if name == "gomote create" {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch name {
	case "notify":
		return k.notify(ctx, rest)
	case "gerrit abandon":
		return k.clAbandon(ctx, rest)
	case "gerrit submit":
		return k.clSubmit(ctx, rest)
	case "gerrit search":
		return k.searchCLs(ctx, rest)
	case "gerrit view":
		return k.clView(ctx, rest)
	case "gerrit patch":
		return k.clPatch(ctx, rest)
	case "gerrit comment":
		return k.clComment(ctx, rest)
	case "issue search":
		return k.searchIssues(ctx, rest)
	case "issue view":
		return k.issueView(ctx, rest)
	case "issue create":
		return k.issueCreate(ctx, rest)
	case "issue edit":
		return k.issueEdit(ctx, rest)
	case "issue comment":
		return k.issueComment(ctx, rest)
	case "issue close":
		return k.issueClose(ctx, rest)
	case "issue reopen":
		return k.issueReopen(ctx, rest)
	case "label list":
		return k.labelList(ctx, rest)
	case "gomote create", "gomote list":
		return k.gomote(ctx, verb, rest)
	case "oeis show", "oeis search", "oeis match":
		return k.retrieve(ctx, noun, security.PathOeis, verb, rest)
	case "erdos list", "erdos search":
		return k.retrieve(ctx, noun, security.PathErdos, verb, rest)
	case "wiki article", "wiki links", "wiki search":
		return k.retrieve(ctx, noun, security.PathWikipedia, verb, rest)
	default:
		return fmt.Errorf("unknown command %q; run 'koa help' for available commands", name)
	}
}

type koa struct {
	env   *Env
	bases map[string]string
}

func (k *koa) base(ctx context.Context, tag string) (string, error) {
	if b, ok := k.bases[tag]; ok {
		return b, nil
	}
	address, err := yetwork.ResolveService(ctx, k.env.Tailscale, tag, security.UntrustedPort)
	if err != nil {
		return "", err
	}
	k.bases[tag] = "http://" + address
	return k.bases[tag], nil
}

func (k *koa) do(ctx context.Context, method, rawURL, accept string, body any) ([]byte, http.Header, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal request: %w", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := yetwork.NewRequest(ctx, method, rawURL, r)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.env.Client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(data[:min(len(data), 4<<10)]))
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			return nil, nil, fmt.Errorf("%s %s: %w: %s", method, req.URL.Path, ErrTrustBoundary, msg)
		}
		return nil, nil, fmt.Errorf("%s %s: %w: %s", method, req.URL.Path, statusError(resp.StatusCode), msg)
	}
	if len(data) > maxResponse {
		return nil, nil, fmt.Errorf("%s %s: response exceeds %d bytes", method, req.URL.Path, maxResponse)
	}
	return data, resp.Header, nil
}

func writeJSON(w io.Writer, v any) error {
	return json.MarshalEncode(jsontext.NewEncoder(w, jsontext.WithIndent("  ")), v, json.Deterministic(true))
}
