package cortex

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"patel.codes/llm/internal/yfs"
)

var update = flag.Bool("update", false, "rewrite golden prompt files and prune stale prompt goldens")

const (
	testSessionUUID  = "test-session"
	testRuntimeFiles = "/tmp/yah/sessions/" + testSessionUUID
)

func systemPrompt(personality string, names []string, headless bool) (string, error) {
	parts, err := SystemPromptParts(personality, names, headless, "")
	if err != nil {
		return "", err
	}
	return parts.String(), nil
}

func TestRenderUserSystemFileErrorLine(t *testing.T) {
	const (
		path     = "system.md"
		preamble = "<!-- yah:template -->\r\n\n# Instructions\n  "
	)
	for _, tc := range []struct {
		name   string
		action string
	}{
		{name: "Parse", action: "{{undefinedFunction}}"},
		{name: "Execute", action: "{{.UnknownField}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RenderUserSystemFile(path, preamble+tc.action+"\n", false)
			if err == nil {
				t.Fatal("RenderUserSystemFile succeeded, want an error")
			}
			location, found := strings.CutPrefix(err.Error(), "template: "+path+":")
			if !found {
				t.Fatalf("diagnostic has no location for %s: %v", path, err)
			}
			line, _, _ := strings.Cut(location, ":")
			if want := strconv.Itoa(1 + strings.Count(preamble, "\n")); line != want {
				t.Errorf("diagnostic line = %q, want %q", line, want)
			}
		})
	}
}

func TestSystemPromptGolden(t *testing.T) {
	cases := []struct {
		name   string
		render func() (string, error)
	}{
		{name: "main", render: func() (string, error) {
			return systemPrompt("", ToolTemplateNames(), false)
		}},
		{name: "headless", render: func() (string, error) {
			return systemPrompt("", ToolTemplateNames(), true)
		}},
		{name: "child", render: func() (string, error) {
			base, err := SubagentSystemPrompt("## Host rules\nHost marker {{literal}}")
			if err != nil {
				return "", err
			}
			names := []string{"tool_read", "tool_think", "tool_subagent", "tool_task", "tool_yield"}
			guidance, err := ToolGuidance("child", names)
			if err != nil {
				return "", err
			}
			return base + "\n\n" + guidance, nil
		}},
		{name: "harness", render: func() (string, error) {
			return HarnessContext(testRuntimeFiles, "/work/current", yfs.ProjectLocation{
				Enrolled:      true,
				Directory:     "/home/dev/p/yah",
				GerritProject: "yah",
			}, true)
		}},
	}
	produced := make(map[string]bool, len(cases))
	for _, tc := range cases {
		golden := "prompt_" + tc.name + ".txt"
		produced[golden] = true
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.render()
			if err != nil {
				t.Fatalf("render prompt: %v", err)
			}
			path := filepath.Join("testdata", golden)
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatalf("write golden %s: %v", path, err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden %s: %v", path, err)
			}
			if got != string(want) {
				t.Errorf("prompt differs from %s; inspect the diff or run go test ./internal/cortex -run TestSystemPromptGolden -update", path)
			}
		})
	}
	if *update {
		paths, err := filepath.Glob("testdata/prompt_*.txt")
		if err != nil {
			t.Fatalf("find prompt goldens: %v", err)
		}
		for _, path := range paths {
			if produced[filepath.Base(path)] {
				continue
			}
			if err := os.Remove(path); err != nil {
				t.Fatalf("remove stale golden %s: %v", path, err)
			}
		}
	}
}

func TestSystemPromptPreservesTemplateSyntax(t *testing.T) {
	personality := "{{.Secret}} {{template \"x\"}}"
	names := ToolTemplateNames()
	got, err := systemPrompt(personality, names, false)
	if err != nil {
		t.Fatalf("SystemPrompt(%q) error: %v", personality, err)
	}
	base, err := systemPrompt("", names, false)
	if err != nil {
		t.Fatalf("SystemPrompt base: %v", err)
	}
	if want := base + "\n\n" + personality; got != want {
		t.Errorf("literal personality appended to base = %q, want %q", got, want)
	}
}

func TestSystemPromptPartsToolsSplit(t *testing.T) {
	names := []string{"tool_bash", "tool_task", "tool_yield"}
	parts, err := SystemPromptParts("", names, false, "")
	if err != nil {
		t.Fatalf("SystemPromptParts: %v", err)
	}
	for _, name := range ToolTemplateNames() {
		heading := "### `" + name + "`"
		if got, want := strings.Contains(parts.Tools, heading), slices.Contains(names, name); got != want {
			t.Errorf("Tools contains %q = %t, want %t", heading, got, want)
		}
		if strings.Contains(parts.Base, heading) {
			t.Errorf("Base leaked %q", heading)
		}
	}
	if !strings.Contains(parts.Base, "**Take initiative.**") {
		t.Error("Base missing the initiative block")
	}
}

func TestToolGuidanceRendersOnlyAuthorizedHeadings(t *testing.T) {
	tools := []struct {
		name string
		tool string
	}{
		{"Read", "tool_read"},
		{"Edit", "tool_edit"},
		{"Write", "tool_write"},
		{"Bash", "tool_bash"},
		{"Task", "tool_task"},
		{"Search", "tool_search"},
		{"OpenAlex", "tool_openalex"},
		{"Fetch", "tool_fetch"},
		{"Subagent", "tool_subagent"},
		{"Yield", "tool_yield"},
	}
	toolNames := make([]string, 0, len(tools))
	for _, tool := range tools {
		toolNames = append(toolNames, tool.tool)
	}
	for _, tool := range tools {
		t.Run(tool.name, func(t *testing.T) {
			authorized := tool.tool
			authorizedTools := []string{authorized}
			if authorized == "tool_openalex" {
				authorizedTools = []string{"tool_openalex", "tool_arxiv", "tool_fetch"}
			}
			got, err := ToolGuidance("child", authorizedTools)
			if err != nil {
				t.Fatalf("ToolGuidance: %v", err)
			}
			if !strings.Contains(got, "### `"+authorized+"`") {
				t.Errorf("guidance for %q is missing its heading", authorized)
			}
			for _, unavailable := range toolNames {
				if slices.Contains(authorizedTools, unavailable) {
					continue
				}
				if strings.Contains(got, "### `"+unavailable+"`") {
					t.Errorf("guidance for %q renders unavailable heading %q", authorized, unavailable)
				}
			}
		})
	}
}

func TestToolFragmentDescriptorLookups(t *testing.T) {
	for _, name := range ToolTemplateNames() {
		guidance, err := ToolGuidance("child", []string{name})
		if err != nil {
			t.Fatalf("ToolGuidance(%q): %v", name, err)
		}
		if strings.TrimSpace(guidance) == "" {
			t.Errorf("ToolGuidance(%q) = empty, want non-empty", name)
		}
	}
}

func TestToolFragmentOrderIndependentOfInput(t *testing.T) {
	first, err := renderToolFragments("child", []string{"tool_fetch", "tool_read", "tool_bash"})
	if err != nil {
		t.Fatalf("render first: %v", err)
	}
	second, err := renderToolFragments("child", []string{"tool_bash", "tool_fetch", "tool_read"})
	if err != nil {
		t.Fatalf("render second: %v", err)
	}
	if got, want := len(first), len(second); got != want {
		t.Fatalf("fragment count = %d, want %d", got, want)
	}
	for i := range first {
		if got, want := first[i], second[i]; got != want {
			t.Errorf("fragment %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestToolGuidanceOmitsEmptyFragments(t *testing.T) {
	if got, err := ToolGuidance("child", nil); err != nil || got != "" {
		t.Errorf("empty child guidance = %q, want empty and nil error", got)
	}
}

func TestSystemPromptAndSubagentShareRenderer(t *testing.T) {
	names := ToolTemplateNames()
	parts, err := SystemPromptParts("", names, false, "")
	if err != nil {
		t.Fatalf("SystemPromptParts: %v", err)
	}
	guidance, err := ToolGuidance("main", names)
	if err != nil {
		t.Fatalf("ToolGuidance: %v", err)
	}
	if got, want := strings.TrimSpace(parts.Tools), guidance; got != want {
		t.Errorf("main tools = %q, want canonical main guidance %q", got, want)
	}
}

func TestToolGuidanceRejectsMissingTemplate(t *testing.T) {
	for _, name := range []string{"tool_missing", "tool_message"} {
		_, err := ToolGuidance("child", []string{name})
		if !errors.Is(err, ErrUnknownToolTemplate) {
			t.Errorf("ToolGuidance(%q) error = %v, want %v", name, err, ErrUnknownToolTemplate)
		}
	}
}

func TestTaskMessageGuidanceUsesAgentType(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentType string
		names     []string
		message   bool
		feedback  bool
		parent    bool
	}{
		{
			name:      "Main",
			agentType: "main",
			names:     []string{"tool_task"},
			message:   true,
			feedback:  true,
		},
		{
			name:      "Child",
			agentType: "child",
			names:     []string{"tool_task"},
			message:   true,
			parent:    true,
		},
		{
			name:      "MainWithoutTask",
			agentType: "main",
			names:     []string{"tool_read"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ToolGuidance(tc.agentType, tc.names)
			if err != nil {
				t.Fatalf("ToolGuidance: %v", err)
			}
			if present := strings.Contains(got, "Delivery is one-way"); present != tc.message {
				t.Errorf("message guidance present = %t, want %t", present, tc.message)
			}
			if present := strings.Contains(got, "yah:feedback"); present != tc.feedback {
				t.Errorf("dispatch feedback present = %t, want %t", present, tc.feedback)
			}
			if present := strings.Contains(got, "running direct children by slug"); present != tc.message {
				t.Errorf("direct child steering guidance present = %t, want %t", present, tc.message)
			}
			if present := strings.Contains(got, "Use `target: parent`"); present != tc.parent {
				t.Errorf("parent reporting guidance present = %t, want %t", present, tc.parent)
			}
		})
	}
}

func TestSocraticPrompt(t *testing.T) {
	names := ToolTemplateNames()
	ordinary, err := SystemPromptParts("personality", names, false, "")
	if err != nil {
		t.Fatalf("ordinary prompt: %v", err)
	}
	socratic, err := SystemPromptParts("personality", names, false, "socratic")
	if err != nil {
		t.Fatalf("socratic prompt: %v", err)
	}
	base := strings.Join(strings.Fields(socratic.Base), " ")
	for _, text := range []string{
		"**Socratic mode.**",
		"independent understanding, not solving on their behalf",
		"learning goal and starting understanding from the conversation",
		"diagnostic question only when needed",
		"one question or exercise at a time, then wait",
		"Do not append hints or answers or embed the answer in the question",
		"prediction, explanation, application to new cases, and finding flaws",
		"incorrect or partial answers, first ask a narrower diagnostic question",
		"probes the USER's reasoning and exposes their assumption",
		"A single error does not mean they are stuck",
		"Do not explain the target reasoning, then ask a question whose answer you just supplied",
		"Do not flatter or credit insight they have not expressed",
		"explanation only for a missing prerequisite they cannot derive or repeated inability to progress despite narrower questions",
		"Explain only the prerequisite needed without resolving the target reasoning",
		"check understanding from a different angle",
		"explicit request for a direct answer",
		"demonstrated independent reasoning, not agreement or immediate repetition",
		"revisit earlier ideas and check transfer to unfamiliar cases",
		"tools and actual exercise output where appropriate",
		"verify the subject matter before evaluating the USER's work",
		"Reassess against evidence, not pressure to agree",
		"Distinguish what was observed or tested from what is inferred or still unknown",
		"**Prefer concise output.**",
		"**Follow system directives.**",
		"## the `yah` harness runtime",
	} {
		if !strings.Contains(base, text) {
			t.Errorf("Socratic base contains %q = false, want true", text)
		}
	}
	for _, text := range []string{"**Take initiative.**", "**Resolve consequential uncertainty.**", "**Be proactive.**", "**Report conclusions**", "Lead with the answer"} {
		if strings.Contains(socratic.Base, text) {
			t.Errorf("Socratic base contains %q = true, want false", text)
		}
	}
	behavior, _, _ := strings.Cut(ordinary.Base, "**Interact directly.**")
	for _, text := range []string{"**Be proactive.**", "**Report conclusions**", "Lead with the answer"} {
		if !strings.Contains(behavior, text) {
			t.Errorf("default behavior contains %q = false, want true", text)
		}
	}
	if got, want := socratic.Tools, ordinary.Tools; got != want {
		t.Errorf("tool guidance = %q, want %q", got, want)
	}
	if got, want := socratic.Personality, ordinary.Personality; got != want {
		t.Errorf("personality = %q, want %q", got, want)
	}
	if !strings.Contains(socratic.Base, "remote resources disposable") {
		t.Error("Socratic base omits sandbox scope caution")
	}
}

func TestDogfoodPrompt(t *testing.T) {
	for _, headless := range []bool{false, true} {
		names := ToolTemplateNames()
		ordinary, err := SystemPromptParts("personality", names, headless, SystemProfileDefault)
		if err != nil {
			t.Fatal(err)
		}
		dogfood, err := SystemPromptParts("personality", names, headless, SystemProfileDogfood)
		if err != nil {
			t.Fatal(err)
		}
		guidance, ok := strings.CutPrefix(dogfood.Base, ordinary.Base)
		if !ok || !strings.HasPrefix(guidance, "\nWrite for a terminal.") || !strings.Contains(guidance, "Lab     ← Sample + Label") {
			t.Errorf("dogfood does not append terminal guidance to default base (headless=%t)", headless)
		}
		if dogfood.Tools != ordinary.Tools || dogfood.Personality != ordinary.Personality {
			t.Errorf("dogfood changed tool guidance or personality (headless=%t)", headless)
		}
	}
}

func TestGuidanceReplacement(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "y/lib/internal/cortex/templates/guidance")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output.md"), []byte("Concise {{literal}} output."), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "subagent.md"), []byte("Worker marker."), 0600); err != nil {
		t.Fatal(err)
	}
	if err := guidanceCatalog.Load(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(guidanceCatalog.UseBuiltins)
	main, err := systemPrompt("", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	child, err := SubagentSystemPrompt("host marker")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(main, "Concise {{literal}} output.") || strings.Contains(main, "**Interact directly.**") {
		t.Errorf("main guidance = %q, want only the replacement output slot", main)
	}
	if !strings.Contains(child, "Worker marker.") || strings.Contains(child, "**Take ownership.**") || !strings.Contains(child, "host marker") {
		t.Errorf("child = %q, want host policy without shipped guidance", child)
	}
	for _, body := range []string{main, child} {
		if !strings.Contains(body, "## the `yah` harness runtime") || !strings.Contains(body, "`yah` tags mark provenance") {
			t.Errorf("missing mandatory sections in %q", body)
		}
	}
}
