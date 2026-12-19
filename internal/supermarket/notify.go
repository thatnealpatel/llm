package supermarket

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

const (
	clPollInterval    = 5 * time.Second
	clRequestTimeout  = 10 * time.Second
	clAnnounceTimeout = 40 * time.Second
)

var (
	errSessionMarker = errors.New("invalid gerrit session marker")
	errGerritStatus  = errors.New("unexpected gerrit status")
)

type clWatcher struct {
	client       *http.Client
	localClient  *local.Client
	logger       *slog.Logger
	nonMerged    map[int]bool
	noHuman      map[string]bool
	comments     map[int]*clCommentState
	issueUpdates map[int]issueUpdateState
	merges       chan watchedCL
	config       *Config
}

type watchedCL struct {
	Number  int    `json:"_number"`
	Project string `json:"project"`
	Status  string `json:"status"`
	Updated string `json:"updated"`
	More    bool   `json:"_more_changes"`
}

type clComment struct {
	ID     string `json:"id"`
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
	Updated    string `json:"updated"`
	Message    string `json:"message"`
	Unresolved bool   `json:"unresolved"`
}

type clCommentState struct {
	updated string
	seen    map[string]bool
}

func newCLWatcher(localClient *local.Client, logger *slog.Logger, config *Config) *clWatcher {
	return &clWatcher{
		client:       &http.Client{CheckRedirect: yetwork.RejectRedirect},
		localClient:  localClient,
		logger:       logger,
		nonMerged:    make(map[int]bool),
		noHuman:      make(map[string]bool),
		comments:     make(map[int]*clCommentState),
		issueUpdates: make(map[int]issueUpdateState),
		merges:       make(chan watchedCL, 100),
		config:       config,
	}
}

func (w *clWatcher) run(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.runMerges(ctx)
	}()
	defer func() { <-done }()
	ticker := time.NewTicker(clPollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		w.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *clWatcher) runMerges(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case cl := <-w.merges:
			w.closeFixedIssues(ctx, cl)
			target := w.config.Projects[cl.Project].PushOnHumanMerge
			if target == "" || ctx.Err() != nil {
				continue
			}
			if err := w.publishHumanMerge(ctx, cl, target); err != nil {
				w.logger.Warn("publish merged CL", "cl", cl.Number, "project", cl.Project, "target", target, "err", err)
			}
		}
	}
}

func (w *clWatcher) announce(ctx context.Context, uuid, text string) error {
	ctx, cancel := context.WithTimeout(ctx, clAnnounceTimeout)
	defer cancel()
	proxy, err := yetwork.ResolveService(ctx, w.localClient, security.TagProxy, security.TrustedPort)
	if err != nil {
		return err
	}
	return hermes.NewChatter(w.client, proxy).Chat(ctx, uuid, text)
}

func (w *clWatcher) get(ctx context.Context, path string, query url.Values, result any) error {
	ctx, cancel := context.WithTimeout(ctx, clRequestTimeout)
	defer cancel()
	target := defaultGerritTarget().JoinPath(path)
	target.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Gerrit-User", security.GerritAgent)
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %d", errGerritStatus, resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	if prefix, _ := reader.Peek(4); string(prefix) == ")]}'" {
		if _, err := reader.ReadString('\n'); err != nil {
			return err
		}
	}
	return json.UnmarshalRead(reader, result)
}

func (w *clWatcher) poll(ctx context.Context) {
	var pending []watchedCL
	for start := 0; ctx.Err() == nil; {
		var changes []watchedCL
		query := url.Values{"q": {"status:open OR status:merged OR status:abandoned"}, "n": {"100"}, "S": {strconv.Itoa(start)}}
		if err := w.get(ctx, "/gerrit/a/changes/", query, &changes); err != nil {
			w.logger.Error("poll Gerrit CLs", "err", err)
			break
		}
		for _, cl := range changes {
			w.observe(ctx, cl)
			if cl.Project == "yah" && cl.Status == "NEW" && cl.Number > 0 {
				pending = append(pending, cl)
			} else {
				delete(w.issueUpdates, cl.Number)
			}
		}
		if len(changes) == 0 || !changes[len(changes)-1].More {
			break
		}
		start += len(changes)
	}
	w.syncIssueMentions(ctx, pending)
}

func (w *clWatcher) observe(ctx context.Context, cl watchedCL) {
	merged := cl.Status == "MERGED" && w.nonMerged[cl.Number]
	if cl.Status == "MERGED" {
		// Consume the transition before
		// attempting mutations: a failed
		// response does not establish whether
		// GitHub applied them.
		delete(w.nonMerged, cl.Number)
		if merged {
			select {
			case w.merges <- cl:
			default:
				w.logger.Warn("merged CL queue is full", "cl", cl.Number, "project", cl.Project)
			}
		}
	} else {
		w.nonMerged[cl.Number] = true
	}
	state := w.comments[cl.Number]
	if !merged && state != nil && state.updated == cl.Updated {
		return
	}
	var comments map[string][]clComment
	if err := w.get(ctx, fmt.Sprintf("/gerrit/a/changes/%d/comments", cl.Number), nil, &comments); err != nil {
		w.logger.Error("get CL comments", "cl", cl.Number, "err", err)
		return
	}
	baseline := state == nil
	if baseline {
		state = &clCommentState{seen: make(map[string]bool)}
		w.comments[cl.Number] = state
	}
	state.updated = cl.Updated
	newComments := false
	for _, group := range comments {
		for _, comment := range group {
			if comment.Author.Username == security.GerritHuman && comment.ID != "" {
				if !state.seen[comment.ID] && !baseline {
					newComments = true
				}
				state.seen[comment.ID] = true
			}
		}
	}
	if !merged && !newComments {
		return
	}
	uuid, err := clSession(comments)
	if err != nil {
		w.logger.Error("get CL session marker", "cl", cl.Number, "err", err)
		return
	}
	if newComments {
		if err := w.announce(ctx, uuid, fmt.Sprintf("MAINTAINER left comments for you to address on CL %d", cl.Number)); err != nil {
			w.logger.Error("announce CL comments", "cl", cl.Number, "err", err)
		}
	}
	if merged {
		noHuman, ok := w.noHuman[cl.Project]
		if !ok {
			// Only -nohuman enrollment installs a
			// project-local Code-Review rule.
			var rules []struct {
				Name string `json:"name"`
			}
			path := "/gerrit/a/projects/" + url.PathEscape(cl.Project) + "/submit_requirements"
			if err := w.get(ctx, path, nil, &rules); err != nil {
				w.logger.Error("get project submit requirements", "project", cl.Project, "err", err)
				return
			}
			for _, rule := range rules {
				if rule.Name == "Code-Review" {
					noHuman = true
					break
				}
			}
			w.noHuman[cl.Project] = noHuman
		}
		if noHuman {
			return
		}
		if err := w.announce(ctx, uuid, fmt.Sprintf("MAINTAINER merged CL %d; list any other outstanding work you have that may not be merged for MAINTAINER attention.", cl.Number)); err != nil {
			w.logger.Error("announce CL merge", "cl", cl.Number, "err", err)
		}
	}
}

func clSession(comments map[string][]clComment) (string, error) {
	var uuid, updated string
	for _, c := range comments["/PATCHSET_LEVEL"] {
		if c.Unresolved || c.Author.Username != security.GerritAgent || c.Updated < updated {
			continue
		}
		if value, ok := strings.CutPrefix(strings.TrimSpace(c.Message), "Yah-Session:"); ok {
			uuid = strings.TrimSpace(value)
			updated = c.Updated
		}
	}
	if err := store.ValidateSessionID(uuid); err != nil {
		return "", fmt.Errorf("%w: %w", errSessionMarker, err)
	}
	return uuid, nil
}
