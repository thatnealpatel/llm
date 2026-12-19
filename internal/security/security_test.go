package security

import (
	"strings"
	"testing"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/views"
)

func TestNewLowEntropyID(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	seen := make(map[string]bool)
	for range 100 {
		id := NewLowEntropyID()
		if got, want := len(id), 7; got != want {
			t.Errorf("ID length = %d, want %d", got, want)
		}
		for _, value := range id {
			if !strings.ContainsRune(alphabet, value) {
				t.Errorf("ID %q contains character %q, want ASCII letter", id, value)
			}
		}
		if seen[id] {
			t.Errorf("generated duplicate ID %q", id)
		}
		seen[id] = true
	}
}

func TestValidNudgeName(t *testing.T) {
	tests := []struct {
		label string
		name  string
		want  bool
	}{
		{
			label: "Simple",
			name:  "review",
			want:  true,
		},
		{
			label: "KebabWithDigit",
			name:  "review-work2",
			want:  true,
		},
		{label: "Empty"},
		{label: "Uppercase", name: "Review"},
		{label: "LeadingHyphen", name: "-review"},
		{label: "TrailingHyphen", name: "review-"},
		{label: "RepeatedHyphen", name: "review--work"},
		{label: "Underscore", name: "review_work"},
	}
	for _, test := range tests {
		t.Run(test.label, func(t *testing.T) {
			if got := ValidNudgeName(test.name); got != test.want {
				t.Errorf("ValidNudgeName(%q) = %t, want %t", test.name, got, test.want)
			}
		})
	}
}

func TestHostTags(t *testing.T) {
	for _, status := range []*ipnstate.Status{nil, {}, {Self: &ipnstate.PeerStatus{}}} {
		if IsPrivilegedHost(status) || HostHasSandboxTag(status) {
			t.Error("missing local tags identified a privileged or sandbox host")
		}
	}
	for _, tc := range []struct {
		tags                []string
		privileged, sandbox bool
	}{
		{[]string{TagPrivileged}, true, false},
		{[]string{TagSupermarket}, false, false},
		{[]string{TagSandbox}, false, true},
		{[]string{TagPrivileged, TagSandbox}, false, true},
		{[]string{TagMote, TagPrivileged}, false, false},
		{[]string{TagInference, TagPrivileged}, false, false},
		{[]string{TagForge, TagPrivileged}, false, false},
	} {
		tags := views.SliceOf(tc.tags)
		status := &ipnstate.Status{Self: &ipnstate.PeerStatus{Tags: &tags}}
		if got := IsPrivilegedHost(status); got != tc.privileged {
			t.Errorf("IsPrivilegedHost(%v) = %t, want %t", tc.tags, got, tc.privileged)
		}
		if got := HostHasSandboxTag(status); got != tc.sandbox {
			t.Errorf("HostHasSandboxTag(%v) = %t, want %t", tc.tags, got, tc.sandbox)
		}
	}
}

func TestGenerationPeerAllowed(t *testing.T) {
	for _, tc := range []struct {
		tags []string
		want bool
	}{
		{[]string{TagProxy}, true},
		{[]string{TagSupermarket}, false},
		{[]string{TagProxy, TagSandbox}, false},
		{[]string{TagProxy, TagMote}, false},
		{[]string{TagProxy, TagInference}, false},
		{[]string{TagProxy, TagForge}, false},
	} {
		peer := &apitype.WhoIsResponse{Node: &tailcfg.Node{Tags: tc.tags}}
		if got := GenerationPeerAllowed(peer); got != tc.want {
			t.Errorf("GenerationPeerAllowed(%v) = %t, want %t", tc.tags, got, tc.want)
		}
	}
	if GenerationPeerAllowed(nil) || GenerationPeerAllowed(&apitype.WhoIsResponse{}) {
		t.Error("accepted a generation without a node identity")
	}
}
