package yah

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestEnrollArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"one", "two"}, {""}, {"host.exe.xyz"}, {"user@host"}, {"-oProxyCommand=bad"}, {"host;id"}, {"$(id)"}, {"host\nother"}, {"host/other"}, {"-host"}, {"host-"}, {strings.Repeat("h", 64)}} {
		if _, err := enrollCommand(t.Context(), args); err == nil {
			t.Errorf("enrollCommand(%q) error = nil, want invalid arguments", args)
		}
	}
	for _, host := range []string{"h", "Sandbox-42", strings.Repeat("h", 63)} {
		if _, err := enrollCommand(t.Context(), []string{host}); err != nil {
			t.Errorf("enrollCommand(%q) error = %v, want nil", host, err)
		}
	}
	if err := Main(t.Context(), []string{"enroll", "host.exe.xyz"}, nil, io.Discard, io.Discard, nil); !errors.Is(err, errSSHHostname) {
		t.Errorf("Main enroll error = %v, want %v", err, errSSHHostname)
	}
}

func TestEnrollSSH(t *testing.T) {
	var stdout, stderr bytes.Buffer
	failure := errors.New("SSH failed")
	err := runEnroll(t.Context(), []string{"sandbox"}, &stdout, &stderr, func(cmd *exec.Cmd) error {
		if got, want := cmd.Args, []string{"ssh", "-T", "--", "sandbox.exe.xyz", "bash -l -s"}; !slices.Equal(got, want) {
			t.Errorf("SSH args = %q, want %q", got, want)
		}
		script, err := io.ReadAll(cmd.Stdin)
		if err != nil {
			t.Fatalf("read SSH stdin: %v", err)
		}
		if len(script) == 0 || bytes.Contains(script, []byte("{{")) {
			t.Errorf("SSH stdin = %q, want rendered bootstrap script", script)
		}
		for _, chunk := range []string{"\x1b", "[31m$(remote output is only data)\x1b[", "0m\nfinal partial"} {
			fmt.Fprint(cmd.Stdout, chunk)
		}
		for _, chunk := range []string{"\x1b]0;untrusted", " title\x1b", "\\remote diagnostic\r"} {
			fmt.Fprint(cmd.Stderr, chunk)
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Errorf("enroll error = %v, want %v", err, failure)
	}
	if got, want := stdout.String(), "$(remote output is only data)\nfinal partial"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if got, want := stderr.String(), "remote diagnostic"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

func TestEnrollOutputBounded(t *testing.T) {
	var output bytes.Buffer
	writer := &enrollOutput{dst: &output}
	if _, err := writer.Write(bytes.Repeat([]byte("x"), 128<<10)); err != nil {
		t.Fatalf("write long line: %v", err)
	}
	if got, want := len(writer.line), 64<<10; got != want {
		t.Errorf("buffered bytes = %d, want %d", got, want)
	}
	if _, err := io.WriteString(writer, "\nafter"); err != nil {
		t.Fatalf("write next line: %v", err)
	}
	if err := writer.flush(false); err != nil {
		t.Fatalf("flush partial line: %v", err)
	}
	if got, want := output.String(), strings.Repeat("x", 64<<10)+"\nafter"; got != want {
		t.Errorf("truncated output bytes = %d, want %d and intact following line", len(got), len(want))
	}
}
