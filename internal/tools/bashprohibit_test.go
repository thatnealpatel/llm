package tools

import "testing"

func TestIsProhibited(t *testing.T) {
	prohibited := []string{
		"/proc/self/exe", `"/proc/self/exe"`, "/proc//self/./exe", "echo ready; /proc/self/exe", "env /proc/self/exe",
		"ssh tailnet-host", "/usr/bin/ssh tailnet-host", `"s"sh tailnet-host`, `s\s\h tailnet-host`, `$'\x73sh' tailnet-host`, `/proc/self/e\xe`,
		"echo ready && ssh tailnet-host", "echo $(ssh tailnet-host)", "env FOO=bar ssh tailnet-host", "env -u FOO ssh tailnet-host", "env --chdir=/tmp ssh tailnet-host",
		"env -S 'ssh tailnet-host'", "env -iS 'ssh tailnet-host'", "env -ivS'ssh tailnet-host'", "env -iu FOO ssh tailnet-host", "env -iuFOO ssh tailnet-host",
		"env --split-string 'ssh tailnet-host'", "env --split-string='ssh tailnet-host'", "find . -exec ssh tailnet-host {} \\;", "find . -execdir env ssh tailnet-host {} +",
		"find . -exec sh -c 'ssh tailnet-host' {} \\;", "command -- ssh tailnet-host", "command -p ssh tailnet-host", "exec -a client ssh tailnet-host", "exec -cla client ssh tailnet-host",
		"nice -n 5 ssh tailnet-host", "nohup ssh tailnet-host", "setsid --wait ssh tailnet-host", "stdbuf -oL ssh tailnet-host", "sudo --user root ssh tailnet-host", "sudo -nu root ssh tailnet-host",
		"/usr/bin/time --format=%e ssh tailnet-host", "/usr/bin/time -pf elapsed ssh tailnet-host", "timeout --signal TERM 5 ssh tailnet-host", "timeout -vs TERM 5 ssh tailnet-host",
		"xargs -n 1 ssh tailnet-host", "xargs -tn 1 ssh tailnet-host", "bash -O extglob -c 'ssh tailnet-host'", "eval 'ssh tailnet-host'",
	}
	allowed := []string{
		"echo ssh", "printf '%s' /proc/self/exe", "rg ssh internal", "ssh-keygen -l -f key.pub", "bash -c 'echo ssh'", "env echo ssh", "env -S 'echo ssh'",
		"env -iS 'echo ssh'", "env -ivS'echo ssh'", "env -iu ssh", "env -0 ssh tailnet-host", "env --help ssh tailnet-host", "env --unknown ssh tailnet-host",
		`find . -exec echo ssh {} \;`, `find . -exec echo -exec ssh {} \;`, "command -v ssh", "command -V ssh",
	}
	tests := make([]struct {
		cmd  string
		want bool
	}, 0, len(prohibited)+len(allowed))
	for _, cmd := range prohibited {
		tests = append(tests, struct {
			cmd  string
			want bool
		}{cmd: cmd, want: true})
	}
	for _, cmd := range allowed {
		tests = append(tests, struct {
			cmd  string
			want bool
		}{cmd: cmd})
	}
	for _, tt := range tests {
		if got := isProhibited(tt.cmd); got != tt.want {
			t.Errorf("isProhibited(%q) = %t, want %t", tt.cmd, got, tt.want)
		}
	}
}
