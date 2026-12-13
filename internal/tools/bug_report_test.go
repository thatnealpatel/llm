package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"

	"patel.codes/llm/internal/debug"
)

func bugReportContext(t *testing.T, sessionID string, deposit DepositFunc) context.Context {
	t.Helper()
	return WithBugReportHandler(testContext(t), func(context.Context) (BugReportAuthority, error) {
		return BugReportAuthority{SessionID: sessionID, Deposit: deposit}, nil
	})
}

func recordingFileBug(gotTitle, gotBody *string) FileBugFunc {
	return func(_ context.Context, title, body string) (int, string, error) {
		if gotTitle != nil {
			*gotTitle = title
		}
		if gotBody != nil {
			*gotBody = body
		}
		return 42, "https://github.com/thatnealpatel/yah/issues/42", nil
	}
}

func TestBugReport(t *testing.T) {
	cases := []struct {
		name             string
		content          string
		wantErr          error
		wantTitle        string
		wantBodyContains []string
	}{
		{
			name:             "Happy",
			content:          "# widget broke\n\n## details\nstuff\n",
			wantTitle:        "widget broke",
			wantBodyContains: []string{"## Environment", "stuff"},
		},
		{
			name:    "Empty",
			content: "",
			wantErr: errBugReportEmpty,
		},
		{
			name:      "NoHeading",
			content:   "just text\nmore text\n",
			wantTitle: "just text",
		},
		{
			name:    "TooBig",
			content: "# title\n" + strings.Repeat("x", debug.MaxBugReportMarkdownBytes),
			wantErr: errBugReportOversize,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotTitle, gotBody string

			raw, err := json.Marshal(bugReportInput{Content: tc.content})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			res := BugReportTool(&BugReportParams{File: recordingFileBug(&gotTitle, &gotBody)}).Run(testContext(t), raw)

			if tc.wantErr != nil {
				if res.Error == nil {
					t.Fatalf("got output %q, want %v", res.Output, tc.wantErr)
				}
				if !errors.Is(res.Error, tc.wantErr) {
					t.Errorf("got %v, want %v", res.Error, tc.wantErr)
				}
				return
			}
			if res.Error != nil {
				t.Fatalf("unexpected error: %v", res.Error)
			}
			if !strings.Contains(res.Output, "github.com") {
				t.Errorf("output = %q, want issue URL", res.Output)
			}
			if gotTitle != tc.wantTitle {
				t.Errorf("title = %q, want %q", gotTitle, tc.wantTitle)
			}
			for _, want := range tc.wantBodyContains {
				if !strings.Contains(gotBody, want) {
					t.Errorf("body contains %q = false, want true", want)
				}
			}
		})
	}
}

func TestBugReportBodyTemplate(t *testing.T) {
	data := bugReportTemplateData{
		Body: "user body",
		Environment: debug.BugData{
			Host:      "test-host",
			Model:     "test-model",
			Effort:    "high",
			Rev:       "test-rev",
			GoVersion: "go1.test",
			SessionID: "test-session",
			Subagent:  "reviewer",
			AgentID:   "test-agent",
			Deposit:   "test-deposit",
		},
		SystemPrompt: "prompt without terminal newline",
	}
	var got strings.Builder
	if err := bugReportBodyTemplate.Execute(&got, data); err != nil {
		t.Fatalf("execute bug report body template: %v", err)
	}
	want := "user body\n\n## Environment\n\n" +
		"| Key | Value |\n" +
		"|-----|-------|\n" +
		"| Host | `test-host` |\n" +
		"| Model | `test-model` |\n" +
		"| Effort | `high` |\n" +
		"| Rev | `test-rev` |\n" +
		"| Go | `go1.test` |\n" +
		"| Session | `test-session` |\n" +
		"| Subagent | `reviewer` |\n" +
		"| Agent | `test-agent` |\n" +
		"| Debug | `test-deposit` |\n\n" +
		"<details>\n  <summary>System Prompt</summary>\n\n" +
		"`````markdown\nprompt without terminal newline\n`````\n\n</details>"
	if got.String() != want {
		t.Errorf("body = %q, want %q", got.String(), want)
	}
}

func TestBugReportDeposit(t *testing.T) {
	var (
		gotBody string

		deposited bool
	)
	deposit := func(context.Context) (string, error) {
		deposited = true
		return "sandbox-1-1720000000", nil
	}

	raw, err := json.Marshal(bugReportInput{Content: "# deposit test\nbody\n"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res := BugReportTool(&BugReportParams{File: recordingFileBug(nil, &gotBody)}).Run(bugReportContext(t, "bugreport-deposit-test", deposit), raw)
	if res.Error != nil {
		t.Fatalf("unexpected error: %v", res.Error)
	}
	if !deposited {
		t.Errorf("deposit func not called")
	}
	if !strings.Contains(gotBody, "| Debug | `sandbox-1-1720000000` |") {
		t.Errorf("deposit not inside env table, got %q", gotBody)
	}
	if !strings.Contains(gotBody, "| Session | `bugreport-deposit-test` |") {
		t.Errorf("session not inside env table, got %q", gotBody)
	}
	if strings.Contains(gotBody, "## Deposit") {
		t.Errorf("standalone Deposit section still present, got %q", gotBody)
	}
}

func TestBugReportDepositFailureDoesNotShadowFiling(t *testing.T) {
	deposit := func(context.Context) (string, error) {
		return "", fmt.Errorf("supermarket unreachable")
	}

	raw, err := json.Marshal(bugReportInput{Content: "# deposit fail\nbody\n"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res := BugReportTool(&BugReportParams{File: recordingFileBug(nil, nil)}).Run(bugReportContext(t, "bugreport-deposit-fail-test", deposit), raw)
	if res.Error != nil {
		t.Fatalf("deposit failure shadowed filing: %v", res.Error)
	}
	if !strings.Contains(res.Output, "github.com") {
		t.Errorf("output = %q, want issue URL", res.Output)
	}
}

func TestBugReportFilerError(t *testing.T) {
	errProxyDown := errors.New("proxy down")
	var attempts int
	tool := BugReportTool(&BugReportParams{OriginMetadata: &InvocationMetadata{}, File: func(context.Context, string, string) (int, string, error) {
		attempts++
		return 0, "", errProxyDown
	}})
	ctx := testContext(t)
	raw := jsontext.Value(`{"content":"# filing failed"}`)
	if res := tool.Run(ctx, raw); !errors.Is(res.Error, errProxyDown) {
		t.Errorf("first attempt: got %v, want %v", res.Error, errProxyDown)
	}
	if res := tool.Run(ctx, raw); res.Error == nil || attempts != 1 {
		t.Errorf("retry: error = %v, filing attempts = %d; want error and one attempt", res.Error, attempts)
	}
}

func TestBugReportPreservesOriginAndHumanDescription(t *testing.T) {
	const description = "  redraw failed\r\n\r\n````\nexample\n````\r<yah> & next line\t "
	var body string
	tool := BugReportTool(&BugReportParams{
		File:             recordingFileBug(nil, &body),
		HumanDescription: description,
		OriginMetadata: &InvocationMetadata{
			Model:        "origin-model",
			Effort:       "medium",
			SystemPrompt: "origin system prompt",
		},
	})
	if result := tool.Run(testContext(t), jsontext.Value(`{"content":"# Redraw failed\nReporter findings."}`)); result.Error != nil {
		t.Fatalf("run bug report: %v", result.Error)
	}
	for _, want := range []string{
		"## Human description (verbatim)\n\n>   redraw failed\n>\n> ````\n> example\n> ````\n> <yah> & next line\t \n\nReporter findings.",
		"| Model | `origin-model` |",
		"| Effort | `medium` |",
		"origin system prompt",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "test system prompt") {
		t.Error("body attributes the report to the reporter prompt")
	}
}

func TestBugReportInvocationMetadata(t *testing.T) {
	var gotBody string
	tool := BugReportTool(&BugReportParams{File: recordingFileBug(nil, &gotBody)})
	metadata := InvocationMetadata{
		Model:        "child-model",
		Effort:       "medium",
		SystemPrompt: "child system prompt",
		Slug:         "bug-review",
		AgentID:      "019c0000-0000-7000-8000-000000000610",
	}
	ctx := WithInvocationMetadata(testContext(t), metadata)
	if result := tool.Run(ctx, jsontext.Value(`{"content":"# child report\nbody"}`)); result.Error != nil {
		t.Fatalf("run bug report: %v", result.Error)
	}
	for _, value := range []string{"| Model | `child-model` |", "| Effort | `medium` |", "| Session | `test-session` |", "| Subagent | `bug-review` |", "| Agent | `019c0000-0000-7000-8000-000000000610` |", "child system prompt"} {
		if got, want := strings.Contains(gotBody, value), true; got != want {
			t.Errorf("body contains %q = %t, want %t", value, got, want)
		}
	}
}
