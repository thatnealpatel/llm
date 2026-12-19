// Package security is a leaf package that
// contains all security-adjacent functions,
// constants, and variables.
//
// Its purpose is to make it obvious during
// code review (both agentic and human), that
// there may be security implications that are
// otherwise non-obvious.
package security

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
)

const (
	UntrustedPort = 9001 // for agents
	TrustedPort   = 9999 // for humans, trusted machines
	YahdPort      = 9998

	TagProxy       = "tag:yah-proxy"
	TagSupermarket = "tag:yah-supermarket"
	TagMirror      = "tag:yah-mirror"
	TagSandbox     = "tag:yah-sandbox"
	TagMote        = "tag:mote"
	TagForge       = "tag:forge"
	TagInference   = "tag:inference"
	TagPrivileged  = "tag:yah-privileged"

	NudgeNamePattern = `[a-z0-9]+(?:-[a-z0-9]+)*`

	SessionPortMin = 10000
	SessionPortMax = 10099

	PathGomoteBuilders = "/gomote/builders"
	PathGomoteCreate   = "/gomote/create"
	PathLogs           = "/logs"
	PathDebug          = "/debug"

	MaxLogBody         = 1 << 20   // 1 MiB per log ingest request
	MaxDebugBody       = 512 << 20 // 512 MiB per debug deposit
	MaxConcurrentLogs  = 8         // in-flight /logs requests
	MaxConcurrentDebug = 4         // in-flight /debug requests

	PathWikipedia = "/wikipedia"
	PathOeis      = "/oeis"
	PathErdos     = "/erdos"

	HeaderBackend         = "X-Backend"
	HeaderSession         = "X-Session"
	HeaderOpencodeSession = "X-Opencode-Session"

	MaxBuildBody      = 25 << 20 // 25 MiB request body cap
	MaxConcurrentWiki = 4        // in-flight wikipedia requests
	MaxDocBody        = 1 << 10  // doc/wiki/oeis/erdos request body

	MaxConcurrentOeis  = 8
	MaxConcurrentErdos = 8

	MaxConcurrentGH = 16 // in-flight /gh requests

	// DocTimeout caps the wall-clock
	// exposure for a single retrieval query.
	DocTimeout = 30 * time.Second
)

var (
	ErrServiceRole = errors.New("Tailscale service role must resolve uniquely")

	//go:embed templates/compaction.md
	compactionPromptRaw string

	// CompactionPromptV3 is the system prompt for the
	// compaction curator.
	CompactionPromptV3 = strings.TrimSpace(compactionPromptRaw)

	// HostnameRE: DNS label for ref-path construction.
	HostnameRE        = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?$`)
	nudgeNamePattern  = regexp.MustCompile(`^(?:` + NudgeNamePattern + `)$`)
	gomoteNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.+-]{0,255}$`)
)

// ReadAllLimited reads up to limit bytes from r. If the body
// exceeds limit, it returns an error without buffering the
// full content.
func ReadAllLimited(r io.Reader, limit int64) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > limit {
		return nil, fmt.Errorf("body exceeds %d bytes: %w", limit, ErrBodyExceedsLimit)
	}
	return buf, nil
}

// ErrBodyExceedsLimit is returned by [ReadAllLimited] when
// the reader delivers more bytes than the caller's cap.
var ErrBodyExceedsLimit = errors.New("body exceeds limit")

// GenericStatusBody maps an HTTP status
// code to a safe, generic response string
// for error replies.
func GenericStatusBody(status int) string {
	if status >= 500 {
		return "Internal Server Error"
	}
	return "Bad Request"
}

func rand52Readable(length int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	id := make([]byte, length)
	for i := range id {
		id[i] = alphabet[mathrand.IntN(len(alphabet))]
	}
	return string(id)
}

// NewLowEntropyID returns a pseudorandom identifier with
// approximately 40 bits of entropy.
func NewLowEntropyID() string { return rand52Readable(7) }

// ValidNudgeName reports whether name
// uses the nudge kebab-name grammar.
func ValidNudgeName(name string) bool {
	return nudgeNamePattern.MatchString(name)
}

func hostTags(status *ipnstate.Status) []string {
	if status == nil || status.Self == nil || status.Self.Tags == nil {
		return nil
	}
	return status.Self.Tags.AsSlice()
}

func HostHasSandboxTag(status *ipnstate.Status) bool {
	return slices.Contains(hostTags(status), TagSandbox)
}

func IsPrivilegedHost(status *ipnstate.Status) bool {
	return hasTrustedRole(hostTags(status), TagPrivileged)
}

// LaunchHostAllowed reports whether the command center
// may start a session on peer. Unlike IsSandbox, it
// permits other sandbox roles such as tag:forge.
func LaunchHostAllowed(peer *ipnstate.PeerStatus) bool {
	return peer != nil && peer.Tags != nil && slices.Contains(peer.Tags.AsSlice(), TagSandbox)
}

// ControllerPeerAllowed reports whether peer may manage
// Codex enrollment.
func ControllerPeerAllowed(peer *apitype.WhoIsResponse) bool {
	return peer != nil && peer.Node != nil && hasTrustedRole(peer.Node.Tags, TagPrivileged)
}

// GenerationPeerAllowed reports whether peer may submit
// generation records.
func GenerationPeerAllowed(peer *apitype.WhoIsResponse) bool {
	return peer != nil && peer.Node != nil && hasTrustedRole(peer.Node.Tags, TagProxy)
}

func hasTrustedRole(tags []string, role string) bool {
	for _, tag := range tags {
		switch tag {
		case TagSandbox, TagMote, TagInference, TagForge:
			return false
		}
	}
	return slices.Contains(tags, role)
}

func IsSandbox(peer *apitype.WhoIsResponse) bool {
	if peer == nil || peer.Node == nil || !slices.Contains(peer.Node.Tags, TagSandbox) {
		return false
	}
	for _, tag := range peer.Node.Tags {
		switch tag {
		case TagMote, TagMirror, TagProxy, TagPrivileged, TagSupermarket, TagForge, TagInference:
			return false
		}
	}
	return true
}

func ValidGomoteName(name string) bool { return gomoteNamePattern.MatchString(name) }

// LockProcess takes an exclusive lock in
// dir or panics without waiting. Close
// the returned file after shutdown to
// release the lock.
func LockProcess(dir string) *os.File {
	lockPath := filepath.Join(dir, "lockfile")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		panic(fmt.Errorf("prepare process lock %s: %w", lockPath, err))
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		panic(fmt.Errorf("open process lock %s: %w", lockPath, err))
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		panic(fmt.Errorf("acquire process lock %s: %w", lockPath, err))
	}
	return lock
}
