package yah

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/mirror"
	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yahd"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

var (
	errArguments       = errors.New("invalid upgrade arguments")
	ErrOutcomeUnknown  = errors.New("upgrade outcome unknown")
	ErrUpgradeFailed   = errors.New("host upgrade failed")
	ErrUpgradeConflict = errors.New("host is upgrading another version")
	errNotTriggered    = errors.New("not triggered")
)

const upgradeRequestTimeout = 30 * time.Second

type upgradeClient struct {
	http      *http.Client
	tailscale yetwork.StatusClient
	output    io.Writer
}

type upgradeHost struct {
	name    string
	address string
	roles   []string
}

func (h upgradeHost) sandbox() bool {
	return len(h.roles) == 1 && h.roles[0] == "sandbox"
}

func (h upgradeHost) priority() int {
	if slices.Contains(h.roles, "mirror") {
		return 0
	}
	if slices.Contains(h.roles, "supermarket") {
		return 1
	}
	if slices.Contains(h.roles, "proxy") {
		return 2
	}
	return 3
}

func (h upgradeHost) endpoint(port int) string {
	return "http://" + net.JoinHostPort(h.address, fmt.Sprint(port))
}

func fleet(status *ipnstate.Status) ([]upgradeHost, error) {
	var hosts []upgradeHost
	add := func(peer *ipnstate.PeerStatus, self bool) {
		host := upgradeHost{name: peer.HostName}
		var tags []string
		if peer.Tags != nil {
			tags = peer.Tags.AsSlice()
		}
		for _, tag := range tags {
			if role, ok := strings.CutPrefix(tag, "tag:yah-"); ok && role != "privileged" && yahd.RecognizedRole(role) {
				host.roles = append(host.roles, role)
			}
		}
		if len(host.roles) == 0 {
			return
		}
		ips := peer.TailscaleIPs
		if self && len(status.TailscaleIPs) != 0 {
			ips = status.TailscaleIPs
		}
		for _, ip := range ips {
			if ip.IsValid() {
				host.address = ip.String()
				break
			}
		}
		slices.Sort(host.roles)
		hosts = append(hosts, host)
	}
	add(status.Self, true)
	for _, peer := range status.Peer {
		add(peer, false)
	}
	for _, role := range []string{"mirror", "supermarket", "proxy"} {
		count := 0
		for _, host := range hosts {
			if slices.Contains(host.roles, role) {
				count++
			}
		}
		if count != 1 {
			return nil, fmt.Errorf("%w: %s has %d visible hosts", security.ErrServiceRole, role, count)
		}
	}
	for _, host := range hosts {
		if slices.Contains(host.roles, "mirror") && slices.Contains(host.roles, "proxy") && !slices.Contains(host.roles, "supermarket") {
			return nil, fmt.Errorf("%w: %s combines mirror and proxy without supermarket; cannot satisfy restart ordering", security.ErrServiceRole, host.name)
		}
	}
	slices.SortFunc(hosts, func(a, b upgradeHost) int {
		if d := a.priority() - b.priority(); d != 0 {
			return d
		}
		return strings.Compare(a.name, b.name)
	})
	return hosts, nil
}

func (c *upgradeClient) upgrade(ctx context.Context, args []string) error {
	if len(args) != 1 || !security.CanonicalStableVersion(args[0]) {
		return fmt.Errorf("%w: usage: yah upgrade <canonical-stable-version>", errArguments)
	}
	version := args[0]
	progress := &upgradeProgress{output: c.output}
	defer progress.finish()
	progress.update("reading tailnet inventory")
	status, err := c.tailscale.Status(ctx)
	if err != nil {
		return fmt.Errorf("read tailnet inventory: %w", err)
	}
	hosts, err := fleet(status)
	if err != nil {
		return err
	}
	mirror := hosts[0]
	if mirror.address == "" {
		return fmt.Errorf("mirror %s has no tailnet address", mirror.name)
	}
	progress.update("checking release %s", version)
	present, err := availableRelease(ctx, c.http, mirror.endpoint(security.UntrustedPort), version)
	if err != nil {
		return err
	}
	if !present {
		if err := c.publish(ctx, mirror.endpoint(security.TrustedPort), version, progress); err != nil {
			return err
		}
		progress.update("checking published release %s", version)
		present, err = availableRelease(ctx, c.http, mirror.endpoint(security.UntrustedPort), version)
		if err != nil {
			return err
		}
		if !present {
			return errRemoteRelease
		}
	}
	var failures []error
	mirrorHealthy, supermarketHealthy := false, false
	proxyHealthy := false
	sandboxStart := len(hosts)
	for i, host := range hosts {
		if host.sandbox() {
			sandboxStart = i
			break
		}
		var err error
		switch {
		case ctx.Err() != nil:
			err = fmt.Errorf("%w: %w", errNotTriggered, context.Cause(ctx))
		case i > 0 && !mirrorHealthy:
			err = fmt.Errorf("%w: mirror upgrade did not complete healthy", errNotTriggered)
		case slices.Contains(host.roles, "proxy") && !slices.Contains(host.roles, "supermarket") && !supermarketHealthy:
			err = fmt.Errorf("%w: supermarket upgrade did not complete healthy", errNotTriggered)
		default:
			progress.update("%s (%s): upgrading to %s", host.name, strings.Join(host.roles, ","), version)
			err = c.upgradeHost(ctx, host, version)
		}
		if i == 0 {
			mirrorHealthy = err == nil
			if mirrorHealthy {
				c.announceUpgrade(ctx, hosts)
			}
		}
		if slices.Contains(host.roles, "proxy") {
			proxyHealthy = err == nil
		}
		if slices.Contains(host.roles, "supermarket") {
			supermarketHealthy = err == nil
		}
		if err != nil {
			progress.message("%s (%s): %v", host.name, strings.Join(host.roles, ","), err)
			failures = append(failures, fmt.Errorf("%s: %w", host.name, err))
		} else {
			progress.update("%s: succeeded", host.name)
		}
	}
	type hostResult struct {
		index int
		err   error
	}
	var pending sync.WaitGroup
	jobs := make(chan int)
	finished := make(chan hostResult)
	remaining := len(hosts) - sandboxStart
	for range min(32, remaining) {
		pending.Go(func() {
			for i := range jobs {
				finished <- hostResult{i, c.upgradeHost(ctx, hosts[i], version)}
			}
		})
	}
	if remaining != 0 {
		progress.update("sandbox upgrades: %d hosts remaining", remaining)
	}
	next := sandboxStart
	canceled := ctx.Done()
	for remaining > 0 {
		var enqueue chan int
		if next < len(hosts) {
			var err error
			switch {
			case ctx.Err() != nil:
				err = fmt.Errorf("%w: %w", errNotTriggered, context.Cause(ctx))
			case !mirrorHealthy:
				err = fmt.Errorf("%w: mirror upgrade did not complete healthy", errNotTriggered)
			case !proxyHealthy:
				err = fmt.Errorf("%w: proxy upgrade did not complete healthy", errNotTriggered)
			default:
				enqueue = jobs
			}
			if err != nil {
				progress.message("%s (%s): %v", hosts[next].name, strings.Join(hosts[next].roles, ","), err)
				next++
				remaining--
				progress.update("sandbox upgrades: %d hosts remaining", remaining)
				continue
			}
		}
		select {
		case enqueue <- next:
			next++
		case result := <-finished:
			if result.err != nil {
				host := hosts[result.index]
				progress.message("%s (%s): %v", host.name, strings.Join(host.roles, ","), result.err)
			}
			remaining--
			progress.update("sandbox upgrades: %d hosts remaining", remaining)
		case <-canceled:
			canceled = nil
		}
	}
	close(jobs)
	pending.Wait()
	return errors.Join(append(failures, context.Cause(ctx))...)
}

func (c *upgradeClient) announceUpgrade(ctx context.Context, hosts []upgradeHost) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var proxyHost upgradeHost
	for _, host := range hosts {
		if slices.Contains(host.roles, "proxy") {
			proxyHost = host
			break
		}
	}
	if proxyHost.address == "" {
		return
	}
	endpoint := proxyHost.endpoint(security.TrustedPort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/yetwork/peers", nil)
	if err != nil {
		return
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return
	}
	var peers []proxy.PeerSessions
	if resp.StatusCode == http.StatusOK {
		err = json.UnmarshalRead(resp.Body, &peers)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil {
		return
	}
	chatter := hermes.NewChatter(c.http, strings.TrimPrefix(endpoint, "http://"))
	var pending sync.WaitGroup
	for _, peer := range peers {
		for _, session := range peer.Sessions {
			pending.Go(func() {
				_ = chatter.Chat(ctx, session.UUID, "A network upgrade is underway. You may encounter retryable interruptions over the next 3–5 minutes. No reply is required.")
			})
		}
	}
	pending.Wait()
}

func (c *upgradeClient) startUpgrade(ctx context.Context, host upgradeHost, version string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, upgradeRequestTimeout)
	defer cancel()
	body, err := json.Marshal(yahd.UpgradeRequest{Version: version})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host.endpoint(security.YahdPort)+"/upgrade", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", errNotTriggered, context.Cause(ctx))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: admission request: %w", ErrOutcomeUnknown, err)
	}
	var op yahd.Operation
	decodeErr := json.UnmarshalRead(http.MaxBytesReader(nil, resp.Body, 64<<10), &op)
	resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return "", ErrUpgradeConflict
	}
	if resp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("%w: admission HTTP %d", ErrOutcomeUnknown, resp.StatusCode)
	}
	if decodeErr != nil || op.ID == "" || op.Target != version {
		return "", fmt.Errorf("%w: invalid admission response", ErrOutcomeUnknown)
	}
	return op.ID, nil
}

func (c *upgradeClient) upgradeHost(ctx context.Context, host upgradeHost, version string) error {
	if host.address == "" {
		return fmt.Errorf("%w: no tailnet address", errNotTriggered)
	}
	ctx, cancel := context.WithTimeout(ctx, yahd.UpgradeTimeout+2*time.Minute)
	defer cancel()
	id, err := c.startUpgrade(ctx, host, version)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastErr error
	for {
		pollCtx, stop := context.WithTimeout(ctx, upgradeRequestTimeout)
		req, err := http.NewRequestWithContext(pollCtx, http.MethodGet, host.endpoint(security.YahdPort)+"/status", nil)
		if err != nil {
			stop()
			return err
		}
		var status yahd.Status
		resp, err := c.http.Do(req)
		lastErr = err
		if err == nil {
			lastErr = json.UnmarshalRead(http.MaxBytesReader(nil, resp.Body, 1<<20), &status)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("status HTTP %d", resp.StatusCode)
			}
		}
		stop()
		if lastErr == nil {
			op := status.Operation
			if op == nil || op.ID != id || op.Target != version {
				return fmt.Errorf("%w: operation %s no longer available (daemon restarted or latest operation replaced)", ErrOutcomeUnknown, id)
			}
			switch op.State {
			case "succeeded":
				return nil
			case "failed":
				return fmt.Errorf("%w: operation %s: %s", ErrUpgradeFailed, id, op.Error)
			case "running":
			default:
				return fmt.Errorf("%w: operation %s invalid state %q", ErrOutcomeUnknown, id, op.State)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: operation %s polling ended: %w", ErrOutcomeUnknown, id, errors.Join(context.Cause(ctx), lastErr))
		case <-ticker.C:
		}
	}
}

// Upgrade upgrades the recognized tailnet fleet to a
// canonical release.
func Upgrade(ctx context.Context, args []string) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 100*time.Minute)
	defer cancel()
	return newUpgradeClient().upgrade(ctx, args)
}

func newUpgradeClient() *upgradeClient {
	return &upgradeClient{
		http:      &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		tailscale: new(local.Client), output: os.Stderr,
	}
}

const yahModulePath = "patel.codes/llm"

type releaseInfo struct {
	Version string    `json:"Version"`
	Time    time.Time `json:"Time"`
}

var errReleaseSource = errors.New("release requires a clean checkout at the exact tag")

func (c *upgradeClient) publish(ctx context.Context, endpoint, version string, progress *upgradeProgress) error {
	progress.update("generating release %s from tag", version)
	source, err := os.Getwd()
	if err != nil {
		return err
	}
	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = source
		output, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("git %s: %w\n%s", args[0], err, output)
		}
		return output, nil
	}
	prefix, err := run("rev-parse", "--show-prefix")
	if err != nil || len(bytes.TrimSpace(prefix)) != 0 {
		return errors.Join(errReleaseSource, err)
	}
	status, err := run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return errors.Join(errReleaseSource, err)
	}
	if len(status) != 0 {
		return errReleaseSource
	}
	head, err := run("rev-parse", "HEAD")
	if err != nil {
		return errors.Join(errReleaseSource, err)
	}
	ref := "refs/tags/" + version
	tag, err := run("rev-parse", ref+"^{commit}")
	if err != nil {
		return errors.Join(errReleaseSource, err)
	}
	if strings.TrimSpace(string(head)) == "" || !bytes.Equal(bytes.TrimSpace(head), bytes.TrimSpace(tag)) {
		return errReleaseSource
	}
	data, err := run("show", "-s", "--format=%cI", ref+"^{commit}")
	if err != nil {
		return err
	}
	released, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return fmt.Errorf("read release time: %w", err)
	}
	mod, err := run("show", ref+":go.mod")
	if err != nil {
		return errors.Join(errReleaseSource, err)
	}
	if modfile.ModulePath(mod) != yahModulePath {
		return errReleaseSource
	}
	var archive bytes.Buffer
	if err := modzip.CreateFromVCS(&archive, module.Version{Path: yahModulePath, Version: version}, source, ref, ""); err != nil {
		return err
	}
	info, err := json.Marshal(releaseInfo{Version: version, Time: released.UTC()})
	if err != nil {
		return err
	}
	upload := mirror.Upload{
		Version: version,
		Info:    append(info, '\n'),
		Mod:     mod,
		Zip:     archive.Bytes(),
	}
	body, err := json.Marshal(upload)
	if err != nil {
		return err
	}
	progress.update("pushing release tag %s", version)
	_, err = run("push", "gerrit", ref+":"+ref)
	if err != nil {
		return fmt.Errorf("push release tag: %w", err)
	}
	progress.update("uploading release %s", version)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("upload release: %w: %w", ErrOutcomeUnknown, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("upload release: HTTP %d", resp.StatusCode)
	}
	return nil
}

const progressRefreshInterval = 120 * time.Millisecond

type upgradeProgress struct {
	output  io.Writer
	mu      sync.Mutex
	status  string
	started time.Time
	frame   int
	done    chan struct{}
	joined  chan struct{}
	stopped bool
}

func (p *upgradeProgress) update(format string, args ...any) {
	if p.output == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.status = fmt.Sprintf(format, args...)
	if p.started.IsZero() {
		p.started = time.Now()
		p.done = make(chan struct{})
		p.joined = make(chan struct{})
		go p.animate()
	}
	p.renderLocked()
}

func (p *upgradeProgress) animate() {
	defer close(p.joined)
	ticker := time.NewTicker(progressRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.mu.Lock()
			if !p.stopped {
				p.renderLocked()
			}
			p.mu.Unlock()
		}
	}
}

func (p *upgradeProgress) renderLocked() {
	frames := [...]string{"   ", ">  ", ">> ", ">>>", ">>>"}
	frame := frames[p.frame%len(frames)]
	p.frame++
	_, _ = fmt.Fprintf(p.output, "\r%s  %ds  %s\x1b[K", frame, int(time.Since(p.started)/time.Second), p.status)
}

func (p *upgradeProgress) message(format string, args ...any) {
	if p.output == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	_, _ = fmt.Fprint(p.output, "\r\x1b[K")
	_, _ = fmt.Fprintf(p.output, format+"\n", args...)
	if !p.started.IsZero() {
		p.renderLocked()
	}
}

func (p *upgradeProgress) finish() {
	if p.output == nil {
		return
	}
	p.mu.Lock()
	p.stopped = true
	if p.done != nil {
		close(p.done)
	}
	p.mu.Unlock()
	if p.joined != nil {
		<-p.joined
		_, _ = fmt.Fprintln(p.output)
	}
}

var errRemoteRelease = errors.New("mirror release unavailable or incomplete")

func availableRelease(ctx context.Context, client *http.Client, base, version string) (bool, error) {
	root := strings.TrimRight(base, "/") + "/" + yahModulePath + "/@v/"
	missing := 0
	for _, suffix := range []string{".info", ".mod", ".zip"} {
		method := http.MethodGet
		if suffix == ".zip" {
			method = http.MethodHead
		}
		checkCtx, cancel := context.WithTimeout(ctx, upgradeRequestTimeout)
		req, err := http.NewRequestWithContext(checkCtx, method, root+version+suffix, nil)
		if err != nil {
			cancel()
			return false, err
		}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			return false, fmt.Errorf("%w: %w", errRemoteRelease, err)
		}
		var data []byte
		if method == http.MethodGet && resp.StatusCode == http.StatusOK {
			data, err = security.ReadAllLimited(resp.Body, 1<<20)
		}
		resp.Body.Close()
		cancel()
		if err != nil {
			return false, fmt.Errorf("%w: %w", errRemoteRelease, err)
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			missing++
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return false, fmt.Errorf("%w: %s HTTP %d", errRemoteRelease, suffix, resp.StatusCode)
		}
		switch suffix {
		case ".info":
			var info releaseInfo
			if err := json.Unmarshal(data, &info); err != nil || info.Version != version || info.Time.IsZero() {
				return false, fmt.Errorf("%w: invalid release info", errRemoteRelease)
			}
		case ".mod":
			if modfile.ModulePath(data) != yahModulePath {
				return false, fmt.Errorf("%w: invalid module file", errRemoteRelease)
			}
		case ".zip":
			if resp.ContentLength <= 0 {
				return false, fmt.Errorf("%w: empty or unknown archive length", errRemoteRelease)
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, upgradeRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"list", nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errRemoteRelease, err)
	}
	defer resp.Body.Close()
	listed := false
	switch resp.StatusCode {
	case http.StatusOK:
		data, err := security.ReadAllLimited(resp.Body, 1<<20)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errRemoteRelease, err)
		}
		listed = slices.Contains(strings.Fields(string(data)), version)
	case http.StatusNotFound, http.StatusGone:
	default:
		return false, fmt.Errorf("%w: list HTTP %d", errRemoteRelease, resp.StatusCode)
	}
	if missing == 3 && !listed {
		return false, nil
	}
	if missing != 0 || !listed {
		return false, errRemoteRelease
	}
	return true, nil
}
