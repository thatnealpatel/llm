package yfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfspath"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"uuid"
)

var (
	ErrNotEnrolled = errors.New("YFS replica is not enrolled")
	ErrMissingRoot = errors.New("YFS published root missing with indexed files")
	ErrIdentity    = errors.New("YFS requires the enrolled node identity without mixed roles")
	ErrConflict    = errors.New("YFS local namespace conflict")
	ErrProtocol    = errors.New("invalid YFS protocol response")
	ErrUnmanaged   = errors.New("not a Gerrit-managed YFS path in the enrolled scope")
)

// Init reserves absent or completely empty published roots for this node.
// It only records enrollment; yahd owns subsequent replication. No service,
// tailnet, or authority configuration is changed.
func Init(ctx context.Context, home string, peers yetwork.StatusClient, client *http.Client) error {
	status, err := localStatus(ctx, peers, "")
	if err != nil {
		return err
	}
	base, err := service(status)
	if err != nil {
		return err
	}
	p, err := getPolicy(ctx, client, base)
	if err != nil {
		return err
	}
	disk, err := openDisk(home)
	if err != nil {
		return err
	}
	defer disk.close()
	lock, err := disk.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	if _, err := os.Lstat(filepath.Join(disk.directory, "state.json")); err == nil {
		return fsConflict("already enrolled")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for root := range yfspath.Roots {
		if err := disk.emptyRoot(root); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(home, "s"), 0o700); err != nil {
		return fmt.Errorf("create scratch directory: %w", err)
	}
	s := state{
		Node:   string(status.Self.ID),
		Policy: p,
		Files:  make(map[string]record),
	}
	return disk.save(&s)
}

// PolicyPath returns the standing-policy file and local YFS location for a
// project directory. A mapped workspace uses the same policy as its published
// source path.
func PolicyPath(home, dir string) (string, ProjectLocation, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", ProjectLocation{}, err
	}
	project, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", ProjectLocation{}, fmt.Errorf("resolve policy project: %w", err)
	}
	location, err := policyProject(home, project)
	if err != nil {
		return "", location, err
	}
	identity := location.Directory
	if identity == "" {
		if identity, err = projectRoot(project); err != nil {
			return "", location, err
		}
	}
	return filepath.Join(home, yfspath.PolicyFile(identity)), location, nil
}

// ProjectLocation describes local YFS
// enrollment and any mapping for a tool
// root.
type ProjectLocation struct {
	Enrolled      bool
	Directory     string
	GerritProject string
	Workspace     bool
}

// LocateProject resolves a tool root against local YFS
// enrollment.
func LocateProject(home, root string) (ProjectLocation, error) {
	project, err := canonicalHome(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ProjectLocation{}, err
	}
	return policyProject(home, project)
}

// Workspace creates a private jj workspace with an empty working change atop
// the mapped Gerrit project's freshly fetched default-branch tip.
func Workspace(ctx context.Context, home string, peers yetwork.StatusClient, project string) (string, error) {
	return workspace(ctx, home, peers, nil, project, "")
}

// Checkout creates a private jj workspace editing the current patch set of a
// change in the mapped Gerrit project, preserving its commit and description.
// The change must target the sole main/master branch used by propose.
func Checkout(ctx context.Context, home string, status *ipnstate.Status, client *http.Client, project, change string) (string, error) {
	if number, err := strconv.ParseUint(change, 10, 64); err != nil || number == 0 {
		return "", fmt.Errorf("%w: invalid change number %q", gerrit.ErrOperation, change)
	}
	return workspace(ctx, home, statusSnapshot{status}, client, project, change)
}

type statusSnapshot struct{ status *ipnstate.Status }

func (s statusSnapshot) Status(context.Context) (*ipnstate.Status, error) { return s.status, nil }

func workspace(ctx context.Context, home string, peers yetwork.StatusClient, client *http.Client, project, change string) (string, error) {
	home, err := canonicalHome(home)
	if err != nil {
		return "", err
	}
	project, err = canonicalHome(project)
	if err != nil {
		return "", err
	}
	saved, err := localState(home)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotEnrolled
	}
	if err != nil {
		return "", err
	}
	mapped, remoteProject, err := workspaceProject(home, project, saved.Policy)
	if err != nil {
		return "", err
	}
	var (
		info      gerrit.ChangeInfo
		changeURL string
	)
	if change != "" {
		status, err := localStatus(ctx, peers, saved.Node)
		if err != nil {
			return "", err
		}
		addr, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.UntrustedPort)
		if err != nil {
			return "", err
		}
		base := "http://" + addr + "/gerrit/a"
		info, err = gerrit.NewClient(client, base).Change(ctx, change)
		if err != nil {
			return "", err
		}
		if info.Project != remoteProject {
			return "", fmt.Errorf("%w: change %s belongs to %s, not %s", ErrConflict, change, info.Project, remoteProject)
		}
		if info.Status != "NEW" {
			return "", fmt.Errorf("%w: change %s is %s", ErrConflict, change, info.Status)
		}
		changeURL = base + "/" + remoteProject
		branch, _, err := gerrit.RemoteBranch(ctx, "", changeURL, remoteProject)
		if err != nil {
			return "", err
		}
		if info.Branch != branch {
			return "", fmt.Errorf("%w: change %s targets %s, but propose targets %s", ErrConflict, change, info.Branch, branch)
		}
	}
	session := os.Getenv("YAH_SESSION")
	if session == "" {
		session = os.Getenv("CLAUDE_CODE_SESSION_ID")
	}
	if session == "" {
		session = uuid.NewV7().String()
	}
	if err := store.ValidateSessionID(session); err != nil {
		return "", err
	}
	repo := workspaceStore(home, mapped)
	backend, err := initStore(ctx, repo, peers, remoteProject)
	if err != nil {
		return "", err
	}
	var tip string
	if change == "" {
		tip, err = fetchTip(ctx, repo, backend, remoteProject)
	} else {
		tip, err = fetchChange(ctx, repo, backend, changeURL, info)
	}
	if err != nil {
		return "", err
	}
	name := security.NewLowEntropyID()
	dir := filepath.Join(home, ".yah", "jj", session, "workspaces", name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if _, err := jj(ctx, repo, "workspace", "add", "--name", name, "--sparse-patterns=full", "-r", tip, dir); err != nil {
		return "", err
	}
	if change != "" {
		immutable, err := jj(ctx, dir, "config", "get", `revset-aliases."immutable_heads()"`)
		if err != nil {
			return "", err
		}
		parents, err := jj(ctx, dir, "log", "--no-graph", "-r", tip+"-", "-T", `commit_id ++ "\n"`)
		if err != nil {
			return "", err
		}
		heads := "(" + immutable + ")"
		for _, parent := range strings.Fields(parents) {
			heads += " | " + parent
		}
		// Keep unchanged pending ancestors out of this workspace's uploads.
		if _, err := jj(ctx, dir, "config", "set", "--workspace", `revset-aliases."immutable_heads()"`, heads); err != nil {
			return "", err
		}
		// Workspace add creates a child; checkout must edit
		// the original change.
		if _, err := jj(ctx, dir, "edit", tip); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// TrackingPath validates the checkout root against the trusted authority's
// published roots and returns its home-relative map key.
func TrackingPath(ctx context.Context, client *http.Client, base, home, checkout string) (string, error) {
	home, err := canonicalHome(home)
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	checkout, err = filepath.EvalSymlinks(checkout)
	if err != nil {
		return "", fmt.Errorf("resolve checkout root: %w", err)
	}
	name, err := filepath.Rel(home, checkout)
	if err != nil {
		return "", err
	}
	p, err := getPolicy(ctx, client, base)
	if err != nil {
		return "", fmt.Errorf("read YFS project map: %w", err)
	}
	if !yfspath.Allows(nil, name, true) {
		return "", fmt.Errorf("checkout %q must be at a valid path under a published YFS root relative to %q", checkout, home)
	}
	if !yfspath.Allows(p.Projects, name, true) {
		return "", fmt.Errorf("checkout path %q overlaps an existing YFS Gerrit mapping", name)
	}
	return name, nil
}

// TrackAgent turns an unmanaged sandbox directory into a new Gerrit mapping and
// returns the enrolled project name.
func TrackAgent(ctx context.Context, client *http.Client, status *ipnstate.Status, home, dir, suffix string) (string, error) {
	if err := checkLocalStatus(status, ""); err != nil {
		return "", err
	}
	base, err := service(status)
	if err != nil {
		return "", err
	}
	home, err = canonicalHome(home)
	if err != nil {
		return "", err
	}
	name, source, err := trackSource(home, dir)
	if err != nil {
		return "", err
	}
	defer source.Close()
	project := security.AgentProjectPrefix + suffix
	if err := security.ValidateAgentProject(project); err != nil {
		return "", err
	}
	repo := workspaceStore(home, filepath.Join(home, name))
	bundle, size, err := trackBundle(ctx, repo, name, source)
	if err != nil {
		return "", err
	}
	defer os.Remove(bundle.Name())
	defer bundle.Close()
	if err := sendTrack(ctx, client, base, name, project, bundle, size); err != nil {
		return "", fmt.Errorf("%w; check the authority's mapping for %q. If it is still unmanaged, delete the local YFS store %q before retrying", err, name, repo)
	}
	return project, nil
}

// UnmapProject removes exactly one mapping on the trusted authority and returns
// its Gerrit project. Gerrit and standing policy are unchanged.
func UnmapProject(ctx context.Context, client *http.Client, base, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := request(ctx, client, http.MethodDelete, base+"gerrit?path="+url.QueryEscape(name), nil, 0)
	if err != nil {
		return "", fmt.Errorf("remove YFS mapping: %w", err)
	}
	defer resp.Body.Close()
	body, err := security.ReadAllLimited(resp.Body, 8192)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(body), "\n"), nil
}

// MapProject adds one mapping on the trusted authority after Gerrit enrollment.
func MapProject(ctx context.Context, client *http.Client, base, name, project string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodPost, base+"gerrit", strings.NewReader(name+"\t"+project+"\n"))
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("write YFS mapping: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		body, _ := security.ReadAllLimited(resp.Body, 1024)
		return fmt.Errorf("write YFS mapping: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func localStatus(ctx context.Context, peers yetwork.StatusClient, enrolled string) (*ipnstate.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	status, err := peers.Status(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkLocalStatus(status, enrolled); err != nil {
		return nil, err
	}
	return status, nil
}

func checkLocalStatus(status *ipnstate.Status, enrolled string) error {
	if status == nil || status.Self == nil || status.Self.ID == "" || enrolled != "" && string(status.Self.ID) != enrolled {
		return ErrIdentity
	}
	var tags []string
	if status.Self.Tags != nil {
		tags = status.Self.Tags.AsSlice()
	}
	peer := &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: tags}}
	if !security.IsSandbox(peer) {
		return ErrIdentity
	}
	return nil
}

func service(status *ipnstate.Status) (string, error) {
	addr, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return "", err
	}
	return "http://" + addr + "/yfs/v1/", nil
}

func fsConflict(name string) error { return fmt.Errorf("%w: %s", ErrConflict, name) }

// NewHTTPClient confines replica requests
// to their addressed tailnet service.
// Individual metadata and file operations
// impose their own deadlines.
func NewHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		CheckRedirect: yetwork.RejectRedirect,
	}
}

// Replica owns the durable local replica
// index. Call Close after joining
// Replica.Run.
type Replica struct {
	projectionMu sync.Mutex
	disk         *disk
	lock         *os.File
	peers        yetwork.StatusClient
	client       *http.Client
	logger       *slog.Logger
	state        state
	cache        map[string]cached
	reported     map[string]bool
}

// Open returns ErrNotEnrolled without creating directories when enrollment is
// absent. Identity is rechecked by every Sync, including the first one.
func Open(home string, peers yetwork.StatusClient, client *http.Client, logger *slog.Logger) (*Replica, error) {
	name := filepath.Join(home, ".yfs", "state.json")
	if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	} else if err != nil {
		return nil, err
	}
	home, err := canonicalHome(home)
	if err != nil {
		return nil, err
	}
	d, err := openDisk(home)
	if err != nil {
		return nil, err
	}
	lock, err := d.lock()
	if err != nil {
		d.close()
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &Replica{
		disk:     d,
		lock:     lock,
		peers:    peers,
		client:   client,
		logger:   logger,
		cache:    make(map[string]cached),
		reported: make(map[string]bool),
	}
	if err := d.load(&r.state); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Replica) Close() error { return errors.Join(r.lock.Close(), r.disk.close()) }

// Run polls unmanaged metadata once a
// second and enforces mapped projections
// independently every fifteen seconds.
// It returns after all owned work stops.
// Unmanaged errors back off to at most
// eight seconds.
func (r *Replica) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	policies := make(chan policy, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.runProjections(ctx, policies)
	}()
	defer func() {
		cancel()
		<-done
	}()
	delay := time.Second
	var failing bool
	for ctx.Err() == nil {
		err := r.sync(ctx, policies)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !failing {
				r.logger.Warn("YFS reconciliation", "outcome", "error", "err", err, "cursor", r.state.Cursor)
			}
			failing = true
			delay = min(delay*2, 8*time.Second)
		} else {
			if failing {
				r.logger.Info("YFS reconciliation", "outcome", "recovered", "cursor", r.state.Cursor)
			}
			failing = false
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Sync reconciles unmanaged files, including shared configuration. Run owns
// enforcement of the current mapped projections.
func (r *Replica) Sync(ctx context.Context) error { //yah:exempt testonly: Supermarket tests reconcile a replica without running its loop.
	return r.sync(ctx, nil)
}

func (r *Replica) sync(ctx context.Context, policies chan policy) error {
	status, err := localStatus(ctx, r.peers, r.state.Node)
	if err != nil {
		return err
	}
	base, err := service(status)
	if err != nil {
		return err
	}
	p, err := getPolicy(ctx, r.client, base)
	if err != nil {
		return err
	}
	if err := r.reconcileMappings(p, policies); err != nil {
		return err
	}
	tree, err := r.scan(ctx, p)
	if err != nil {
		return err
	}
	if err := r.replay(ctx, base, p, tree); err != nil {
		return err
	}
	return r.sendDiff(ctx, base, tree)
}
