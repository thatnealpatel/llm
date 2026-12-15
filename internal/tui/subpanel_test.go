package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

func TestRegistrySubagentLabelIncludesSlugAndEffort(t *testing.T) {
	cases := []struct {
		name   string
		effort llm.Effort
		want   string
	}{
		{"Concrete", llm.EffortXHigh, "child (xhigh)"},
		{"Unset", "", "child"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRegistry()
			id := string(tc.name)
			r.applySubagent(agent.SubagentEvent{
				Phase: agent.SubagentStarted, ID: id, Slug: "child",
				EffectiveEffort: tc.effort, Recursive: true,
			}, time.Time{})
			row := r.byID[string(id)]
			if row == nil {
				t.Fatalf("subagent row = nil, want non-nil")
			}
			if got, want := row.recursive, true; got != want {
				t.Errorf("recursive label = %t, want %t", got, want)
			}
			if got, want := (model{}).rowDisplayLabel(row), tc.want; got != want {
				t.Errorf("display label = %q, want %q", got, want)
			}
		})
	}
}

func TestSubPanelRendersNestedAgentsInPreorder(t *testing.T) {
	m := newTestModel(t)
	m.width = 80
	for _, ev := range []agent.SubagentEvent{
		{
			Phase: agent.SubagentStarted,
			ID:    "root-a",
			Slug:  "root-a",
		},
		{
			Phase: agent.SubagentStarted,
			ID:    "root-b",
			Slug:  "root-b",
		},
		{
			Phase:    agent.SubagentStarted,
			ID:       "child-a",
			ParentID: "root-a",
			Slug:     "child-a",
		},
	} {
		m.registry.applySubagent(ev, time.Time{})
	}
	lines := strings.Split(ansi.Strip(m.subPanel()), "\n")
	if got, want := lines[1:], []string{
		"  ○ main",
		"    ○ root-a",
		"      ○ child-a",
		"    ○ root-b",
	}; !slices.Equal(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
}

func TestSubPanelRootRowShowsSessionWebURL(t *testing.T) {
	m := newTestModel(t)
	m.width = 120
	m.session = "019ff3a3-c840-77a2-ac17-ede0e8e1abaf"
	webURL := "http://machine-a:10023/yah/chat"
	m.webURL = webURL
	lines := strings.Split(ansi.Strip(m.subPanel()), "\n")
	want := "  ○ 019ff3a3-c840-77a2-ac17-ede0e8e1abaf (http://machine-a:10023/yah/chat)"
	if got := lines[1]; got != want {
		t.Errorf("root row = %q, want %q", got, want)
	}
}

func TestRegistryPreservesMixedSiblingOrder(t *testing.T) {
	r := newRegistry()
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    "root-a",
		Slug:  "dup",
	}, time.Time{})
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   "explicit",
		AgentID:  "root-a",
		TaskSlug: "explicit",
		Name:     "tool_bash",
	})
	r.applySubagent(agent.SubagentEvent{
		Phase:    agent.SubagentStarted,
		ID:       "child-a",
		ParentID: "root-a",
		Slug:     "dup",
	}, time.Time{})
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   "child-task",
		AgentID:  "child-a",
		TaskSlug: "child-task",
		Name:     "tool_bash",
	})
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   "root-task",
		TaskSlug: "root-task",
		Name:     "tool_bash",
	})
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    "root-b",
		Slug:  "dup",
	}, time.Time{})

	got := make([]string, len(r.rows))
	for i, row := range r.rows {
		got[i] = row.key
	}
	want := []string{"main", "root-a", "task:explicit", "child-a", "task:child-task", "task:root-task", "root-b"}
	if !slices.Equal(got, want) {
		t.Errorf("row IDs = %q, want %q", got, want)
	}
	for id, wantDepth := range map[string]int{
		"root-a": 1, "task:explicit": 2, "child-a": 2, "task:child-task": 3,
		"task:root-task": 1, "root-b": 1,
	} {
		row := r.byID[id]
		if row == nil {
			t.Fatalf("row %q = nil, want non-nil", id)
		}
		if got, want := row.depth, wantDepth; got != want {
			t.Errorf("row %q depth = %d, want %d", id, got, want)
		}
	}
}

func focusedRowID(t *testing.T, m *model) string {
	t.Helper()
	if got, want := m.panelFocus, len(m.registry.rows); got < 0 || got >= want {
		t.Fatalf("panel focus = %d, want in [0, %d)", got, want)
	}
	return m.registry.rows[m.panelFocus].key
}

func TestStructuralInsertionPreservesFocusByID(t *testing.T) {
	m := newTestModel(t)
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    "root-a",
		Slug:  "root-a",
	}, time.Time{})
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    "root-b",
		Slug:  "root-b",
	}, time.Time{})
	m.panelFocus = 2

	if got, want := focusedRowID(t, &m), "root-b"; got != want {
		t.Errorf("focused row after task adoption = %q, want %q", got, want)
	}
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase:    agent.SubagentStarted,
		ID:       "child",
		ParentID: "root-a",
		Slug:     "child",
	})
	if got, want := focusedRowID(t, &m), "root-b"; got != want {
		t.Errorf("focused row after nested insertion = %q, want %q", got, want)
	}
	m, _ = updateModel(m, agent.SubagentEvent{Phase: agent.SubagentFinished, ID: "root-b"})
	if got, want := m.panelFocus, -1; got != want {
		t.Errorf("focus after focused row finish = %d, want %d", got, want)
	}
}

func newSubagentStateTestModel(t *testing.T, now time.Time) (*model, string) {
	t.Helper()
	m := newTestModel(t)
	m.width = 160
	id := string("child")
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: id, Slug: "child",
		Stats: agent.SubagentStats{State: agent.SubagentQueued},
	}, now)
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentUpdated, ID: id,
		Stats: agent.SubagentStats{State: agent.SubagentInference, StateElapsedSec: 3},
	}, now)
	m.panelFocus = 1
	return &m, id
}

func TestSubagentStateLine(t *testing.T) {
	now := time.Unix(100, 0)
	t.Run("Preview", func(t *testing.T) {
		m, _ := newSubagentStateTestModel(t, now)
		rendered := ansi.Strip(m.subagentBox())
		lines := strings.Split(rendered, "\n")
		footer := lines[len(lines)-1]
		if got, want := strings.Contains(footer, "inference 3s"), true; got != want {
			t.Errorf("footer contains state = %t, want %t", got, want)
		}
		if got, want := strings.HasSuffix(footer, " 0 compacts ─╯"), true; got != want {
			t.Errorf("footer right compactions aligned = %t, want %t; footer %q", got, want, footer)
		}
		m.registry.byID["child"].compactions = 99
		footer = strings.Split(ansi.Strip(m.subagentBox()), "\n")[len(lines)-1]
		if got, want := strings.HasSuffix(footer, " 99 compacts ─╯"), true; got != want {
			t.Errorf("footer right compactions aligned = %t, want %t; footer %q", got, want, footer)
		}
		if got, want := strings.Contains(ansi.Strip(m.subPanel()), "inference"), false; got != want {
			t.Errorf("subpanel contains state = %t, want %t", got, want)
		}
	})
	t.Run("TerminalPreview", func(t *testing.T) {
		m, id := newSubagentStateTestModel(t, now)
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentFinished, ID: id, Slug: "child",
			Stats: agent.SubagentStats{State: agent.SubagentFinalizing, TerminalReason: agent.SubagentTerminalNormalCompletion},
		}, now)
		if got, want := m.subagentBox(), ""; got != want {
			t.Errorf("terminal preview = %q, want empty", got)
		}
		rendered := ansi.Strip(m.subPanel())
		if got, want := strings.Contains(rendered, "child · terminal normal completion"), true; got != want {
			t.Errorf("terminal notice in subpanel = %t, want %t", got, want)
		}
		lines := strings.Split(rendered, "\n")
		if got, want := lines[len(lines)-1], "  child · terminal normal completion"; got != want {
			t.Errorf("terminal notice line = %q, want %q", got, want)
		}
	})
	t.Run("TerminalCleared", func(t *testing.T) {
		m, id := newSubagentStateTestModel(t, now)
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentFinished, ID: id, Slug: "child",
			Stats: agent.SubagentStats{State: agent.SubagentFinalizing, TerminalReason: agent.SubagentTerminalNormalCompletion},
		}, now)
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentStarted,
			ID:    "next",
			Slug:  "next",
		}, now)
		if got, want := strings.Contains(ansi.Strip(m.subagentBox()), "terminal normal completion"), false; got != want {
			t.Errorf("stale terminal reason visible = %t, want %t", got, want)
		}
	})
}

func TestTaskStartsAndKeepsTelemetryTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestModel(t)
		m, cmd := updateModel(m, agent.ToolEvent{
			Phase: agent.ToolStart, CallID: "task", TaskSlug: "task",
			Name: "tool_bash", StartedAt: time.Now().Add(-10 * time.Second),
		})
		if got, want := cmd != nil, true; got != want {
			t.Errorf("start tick command present = %t, want %t", got, want)
		}
		if got, want := m.subagentTelemetryTicking, true; got != want {
			t.Errorf("telemetry ticking = %t, want %t", got, want)
		}

		time.Sleep(2 * time.Second)
		m, cmd = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := cmd != nil, true; got != want {
			t.Errorf("live task tick command present = %t, want %t", got, want)
		}

		m, _ = updateModel(m, agent.ToolEvent{
			Phase:    agent.ToolDone,
			CallID:   "task",
			TaskSlug: "task",
		})
		m, cmd = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := cmd == nil, true; got != want {
			t.Errorf("finished task tick command absent = %t, want %t", got, want)
		}
		if got, want := m.subagentTelemetryTicking, false; got != want {
			t.Errorf("telemetry ticking = %t, want %t", got, want)
		}
	})
}

func TestSubagentTelemetryTickUpdatesElapsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestModel(t)
		id := string("child")

		m, cmd := updateModel(m, agent.SubagentEvent{
			Phase: agent.SubagentStarted, ID: id, Slug: "child",
			StartedAt: time.Now().Add(-10 * time.Second), Stats: agent.SubagentStats{ElapsedSec: 10},
		})
		if got, want := cmd != nil, true; got != want {
			t.Errorf("start tick command present = %t, want %t", got, want)
		}
		if got, want := m.subagentTelemetryTicking, true; got != want {
			t.Errorf("telemetry ticking = %t, want %t", got, want)
		}
		row := m.registry.byID[string(id)]
		if row == nil {
			t.Fatalf("row = nil, want non-nil")
		}

		time.Sleep(2 * time.Second)
		m, cmd = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := row.elapsedSec, 12.0; got != want {
			t.Errorf("elapsed seconds = %v, want %v", got, want)
		}
		if got, want := cmd != nil, true; got != want {
			t.Errorf("active tick command present = %t, want %t", got, want)
		}

		m.registry.applyTool(agent.ToolEvent{AgentID: id, Stats: agent.SubagentStats{ElapsedSec: 15}})
		time.Sleep(time.Second)
		m, _ = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := row.elapsedSec, 15.0; got != want {
			t.Errorf("monotonic elapsed seconds = %v, want %v", got, want)
		}
		m.registry.applyTool(agent.ToolEvent{AgentID: id, Stats: agent.SubagentStats{ElapsedSec: 14}})
		if got, want := row.elapsedSec, 14.0; got != want {
			t.Errorf("elapsed seconds after newer snapshot = %v, want %v", got, want)
		}

		m, _ = updateModel(m, agent.SubagentEvent{Phase: agent.SubagentFinished, ID: id})
		m, cmd = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := cmd == nil, true; got != want {
			t.Errorf("inactive tick command absent = %t, want %t", got, want)
		}
	})
}

func TestSubagentToolTelemetryRebasesStateElapsed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestModel(t)
		id := string("child")
		m, _ = updateModel(m, agent.SubagentEvent{
			Phase: agent.SubagentStarted, ID: id, Slug: "child",
			Stats: agent.SubagentStats{State: agent.SubagentInference, StateElapsedSec: 10},
		})
		row := m.registry.byID[id]
		if row == nil {
			t.Fatalf("row = nil, want non-nil")
		}

		time.Sleep(20 * time.Second)
		m, _ = updateModel(m, subagentTelemetryTickMsg{})
		m, _ = updateModel(m, agent.ToolEvent{
			Phase: agent.ToolStart, AgentID: id, CallID: "tool", Name: "tool_bash",
			Stats: agent.SubagentStats{State: agent.SubagentToolExecution, StateElapsedSec: 0.25},
		})
		time.Sleep(time.Second)
		m, _ = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := row.state, agent.SubagentToolExecution; got != want {
			t.Errorf("state after tool start = %q, want %q", got, want)
		}
		if got, want := row.stateElapsedSec, 1.25; got != want {
			t.Errorf("tool execution elapsed seconds = %v, want %v", got, want)
		}

		m, _ = updateModel(m, agent.ToolEvent{
			Phase: agent.ToolDone, AgentID: id, CallID: "tool", Name: "tool_bash",
			Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
			Stats:    agent.SubagentStats{State: agent.SubagentInference, StateElapsedSec: 0.5},
		})
		time.Sleep(time.Second)
		m, _ = updateModel(m, subagentTelemetryTickMsg{})
		if got, want := row.state, agent.SubagentInference; got != want {
			t.Errorf("state after tool done = %q, want %q", got, want)
		}
		if got, want := row.stateElapsedSec, 1.5; got != want {
			t.Errorf("inference elapsed seconds = %v, want %v", got, want)
		}
	})
}

func TestSubagentTelemetryTickCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		msg := subagentTelemetryTickCmd()()
		_, got := msg.(subagentTelemetryTickMsg)
		if want := true; got != want {
			t.Errorf("tick message type matched = %t, want %t; type %T", got, want, msg)
		}
	})
}

func TestSubPanelAlignsMetaColumns(t *testing.T) {
	m := newTestModel(t)
	m.width = 120
	rows := []struct {
		parent  string
		slug    string
		effort  llm.Effort
		model   string
		elapsed float64
		ctxPct  float64
		rate    float64
	}{
		{"", "audit-540-main", llm.EffortHigh, "gpt-6.1-sol", 31, 0.02, 32},
		{"d0", "transcript-audit", llm.EffortLow, "gpt-5.6-luna", 95, 0.13, 128},
		{"d1", "code-issues-audit", llm.EffortMinimal, "gpt-5.6-luna", 3, 0.05, 4.2},
		{"", "warmup", llm.EffortNone, "gpt-5.6-luna", 1, 0, 8},
		{"", "native-review", llm.EffortHigh, "claude-mythos-5-2[1m]", 31, 0.02, 32},
	}
	for i, r := range rows {
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentStarted, ID: string(fmt.Sprintf("d%d", i)), ParentID: r.parent, Slug: r.slug,
			EffectiveEffort: r.effort,
			Stats: agent.SubagentStats{
				ModelName:  r.model,
				ElapsedSec: r.elapsed,
				ContextPct: r.ctxPct,
				TokPerSec:  r.rate,
			},
		}, time.Unix(100, 0))
	}
	lines := strings.Split(ansi.Strip(m.subPanel()), "\n")
	elapsedEnd, modelCol, ctxCol, rateCol := -1, -1, -1, -1
	for i, r := range rows {
		line := lines[i+2]
		if got, want := strings.Contains(line, fmt.Sprintf("%s (%s)", r.slug, r.effort)), true; got != want {
			t.Errorf("row %q contains slug-effort label = %t, want %t", r.slug, got, want)
		}
		column := func(label, text string, col *int) {
			idx := strings.Index(line, text)
			if idx < 0 {
				t.Fatalf("row %q %s %q missing from line %q", r.slug, label, text, line)
			}
			visual := lipgloss.Width(line[:idx])
			if *col == -1 {
				*col = visual
			}
			if got, want := visual, *col; got != want {
				t.Errorf("row %q %s column = %d, want %d", r.slug, label, got, want)
			}
		}
		elapsed := shortDuration(time.Duration(r.elapsed * float64(time.Second)))
		idx := strings.Index(line, elapsed)
		if idx < 0 {
			t.Fatalf("row %q elapsed %q missing from line %q", r.slug, elapsed, line)
		}
		end := lipgloss.Width(line[:idx]) + lipgloss.Width(elapsed)
		if elapsedEnd == -1 {
			elapsedEnd = end
		}
		if got, want := end, elapsedEnd; got != want {
			t.Errorf("row %q elapsed end column = %d, want %d", r.slug, got, want)
		}
		column("model", r.model, &modelCol)
		if r.ctxPct > 0 {
			column("ctx", "ctx ", &ctxCol)
		}
		column("rate", humanRate(r.rate), &rateCol)
	}
}

func TestSubPanelClampsToNarrowWidth(t *testing.T) {
	m := newTestModel(t)
	m.width = 30
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: "d0", Slug: "a-very-long-subagent-slug-name",
		Stats: agent.SubagentStats{
			ModelName:  "gpt-5.6-luna",
			ElapsedSec: 31,
			ContextPct: 0.1,
			TokPerSec:  40,
		},
	}, time.Unix(100, 0))
	for i, line := range strings.Split(ansi.Strip(m.subPanel()), "\n") {
		if got, want := lipgloss.Width(line), m.width; got > want {
			t.Errorf("line %d width = %d, want <= %d; line %q", i, got, want, line)
		}
	}
}

func TestSubagentBoxShowsToolCallCount(t *testing.T) {
	cases := []struct {
		name  string
		calls int
		want  string
	}{
		{"ZeroCalls", 0, " 0 tool calls ─╮"},
		{"SingleCall", 1, " 1 tool call ─╮"},
		{"MultipleCalls", 2, " 2 tool calls ─╮"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			r := newRegistry()
			id := string("child")
			r.applySubagent(agent.SubagentEvent{
				Phase: agent.SubagentStarted, ID: id, Slug: "child",
				EffectiveEffort: llm.EffortXHigh,
			}, time.Time{})
			if tc.calls > 0 {
				r.applyTool(agent.ToolEvent{
					Phase:   agent.ToolStart,
					CallID:  "call-0",
					AgentID: id,
					Name:    "tool_read",
				})
				r.applyTool(agent.ToolEvent{
					Phase:   agent.ToolProgress,
					CallID:  "call-0",
					AgentID: id,
					Name:    "tool_read",
					Output:  "working",
				})
				r.applyTool(agent.ToolEvent{
					Phase:    agent.ToolDone,
					CallID:   "call-0",
					AgentID:  id,
					Name:     "tool_read",
					Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
				})
			}
			for i := 1; i < tc.calls; i++ {
				r.applyTool(agent.ToolEvent{
					Phase:   agent.ToolStart,
					CallID:  string(fmt.Sprintf("call-%d", i)),
					AgentID: id,
					Name:    "tool_bash",
				})
			}
			row := r.byID[string(id)]
			if row == nil {
				t.Fatalf("subagent row = nil, want non-nil")
			}
			top, _, _ := strings.Cut(ansi.Strip(m.renderSubagentBox(row)), string(rune(10)))
			if got, want := strings.Contains(top, "○ child "), true; got != want {
				t.Errorf("header contains slug = %t, want %t", got, want)
			}
			if got, want := strings.Contains(top, "(xhigh)"), false; got != want {
				t.Errorf("header contains subpanel effort = %t, want %t", got, want)
			}
			if got, want := strings.HasSuffix(top, tc.want), true; got != want {
				t.Errorf("header = %q ends with count %q = %t, want %t", top, tc.want, got, want)
			}
		})
	}
}

func TestRegistryAttributesToolCallsByDispatch(t *testing.T) {
	r := newRegistry()
	parentID := string("parent")
	nestedID := string("nested")
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    parentID,
		Slug:  "parent",
	}, time.Time{})
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    nestedID,
		Slug:  "nested",
	}, time.Time{})
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   "task",
		AgentID:  parentID,
		TaskSlug: "task",
		Name:     "tool_bash",
	})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  "read",
		AgentID: nestedID,
		Name:    "tool_read",
	})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolProgress,
		CallID:  "read",
		AgentID: nestedID,
		Name:    "tool_read",
		Output:  "working",
	})
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolDone,
		CallID:   "read",
		AgentID:  nestedID,
		Name:     "tool_read",
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	})
	if got, want := r.byID[string(parentID)].toolCalls, 1; got != want {
		t.Errorf("parent tool calls = %d, want %d", got, want)
	}
	if got, want := r.byID[string(nestedID)].toolCalls, 1; got != want {
		t.Errorf("nested tool calls = %d, want %d", got, want)
	}
}

func TestSubagentProgressKeepsSummaryAndInFlightStart(t *testing.T) {
	m := newTestModel(t)
	m.width = 40
	r := newRegistry()
	id := string("child")
	exec := string("bash")
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	}, time.Time{})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  exec,
		AgentID: id,
		Name:    "tool_bash",
	})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolProgress,
		CallID:  exec,
		AgentID: id,
		Name:    "tool_bash",
		Output:  "progress",
	})
	row := r.byID[string(id)]
	if row == nil {
		t.Fatalf("subagent row = nil, want non-nil")
	}
	if got, want := len(row.activity), 1; got != want {
		t.Errorf("retained activity = %d, want %d", got, want)
	}
	if got, want := len(row.activityIDs), 1; got != want {
		t.Errorf("in-flight activity IDs = %d, want %d", got, want)
	}
	if got, want := strings.Contains(ansi.Strip(m.renderSubagentBox(row)), "progress"), false; got != want {
		t.Errorf("preview contains progress = %t, want %t", got, want)
	}
	if got, want := strings.Contains(ansi.Strip(m.renderSubagentBox(row)), "→ bash"), true; got != want {
		t.Errorf("preview contains invocation = %t, want %t", got, want)
	}
	r.applyTool(agent.ToolEvent{
		Phase:    agent.ToolDone,
		CallID:   exec,
		AgentID:  id,
		Name:     "tool_bash",
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	})
	if got, want := row.activity[0].line, "✓ bash"; got != want {
		t.Errorf("completed activity = %q, want %q", got, want)
	}
	if got, want := len(row.activityIDs), 0; got != want {
		t.Errorf("in-flight activity IDs = %d, want %d", got, want)
	}
}

func TestSubagentPreviewStylesCompletedToolHeads(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })

	m := newTestModel(t)
	m.width = 100
	id := string("child")
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	}, time.Time{})
	for _, ev := range []agent.ToolEvent{
		{
			Phase:   agent.ToolStart,
			CallID:  "pending",
			AgentID: id,
			Name:    "tool_bash",
			Detail:  "still\nrunning",
		},
		{
			Phase:   agent.ToolStart,
			CallID:  "success",
			AgentID: id,
			Name:    "tool_read",
			Detail:  "success detail",
		},
		{
			Phase:    agent.ToolDone,
			CallID:   "success",
			AgentID:  id,
			Name:     "tool_read",
			Detail:   "success\ndetail",
			Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
		},
		{
			Phase:   agent.ToolStart,
			CallID:  "failure",
			AgentID: id,
			Name:    "tool_edit",
			Detail:  "failure detail",
		},
		{
			Phase:    agent.ToolDone,
			CallID:   "failure",
			AgentID:  id,
			Name:     "tool_edit",
			Detail:   "failure detail",
			Terminal: agent.Terminal{Outcome: agent.OutcomeError},
		},
	} {
		m.registry.applyTool(ev)
	}

	row := m.registry.byID[string(id)]
	if row == nil {
		t.Fatalf("subagent row = %v, want non-nil", row)
	}
	activity := tailActivityLines(row.activity, activityMax, true)
	if len(activity) != 3 {
		t.Fatalf("preview activity count = %d, want one line for each of 3 calls", len(activity))
	}
	if got, want := activity[0], "→ bash still running"; got != want {
		t.Errorf("pending activity = %q, want unstyled %q", got, want)
	}

	rendered := m.renderSubagentBox(row)
	for _, want := range []string{
		styleToolHead.Foreground(success).Render("✓ read") + " success detail",
		styleToolHeadErr.Render("✗ edit") + " failure detail",
	} {
		if got := strings.Contains(rendered, want); !got {
			t.Errorf("preview contains %q = %t, want true; rendered %q", want, got, rendered)
		}
	}
}

func TestTailActivityLinesDropsTerminalNewline(t *testing.T) {
	activity := []activityEntry{{kind: activityProgress, line: "processed batch 1/75\n"}}
	if got, want := tailActivityLines(activity, 2, true), []string{"processed batch 1/75"}; !slices.Equal(got, want) {
		t.Errorf("tailActivityLines() = %q, want %q", got, want)
	}
}

func TestTaskBoxPinsCommandAddsPaddingAndShowsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestModel(t)
		m.width = 80
		m.height = 15
		m.registry.applyTool(agent.ToolEvent{
			Phase:     agent.ToolStart,
			CallID:    "task",
			TaskSlug:  "root-task",
			Name:      "tool_bash",
			Detail:    "for i in {1..75}",
			StartedAt: time.Now().Add(-17500 * time.Millisecond),
			Timeout:   90 * time.Second,
		})
		for i := 1; i <= activityMax+1; i++ {
			m.registry.applyTool(agent.ToolEvent{
				Phase:    agent.ToolProgress,
				CallID:   "task",
				TaskSlug: "root-task",
				Output:   fmt.Sprintf("processed batch %d/75", i),
			})
		}
		m.registry.updateSubagentElapsed(time.Now())
		row := m.registry.byID["task:task"]
		if row == nil {
			t.Fatalf("task row = nil, want active task")
		}
		if got, want := len(row.activity), activityMax; got != want {
			t.Fatalf("retained activity = %d, want %d", got, want)
		}
		if got, want := row.activity[1].line, "processed batch 3/75"; got != want {
			t.Errorf("oldest retained progress = %q, want %q", got, want)
		}
		if got, want := len(row.activityIDs), 1; got != want {
			t.Errorf("activity IDs = %d, want %d", got, want)
		}
		if got, ok := row.activityIDs["task"]; !ok || got != 0 {
			t.Errorf("command activity index = %d (present %t), want 0 (present true)", got, ok)
		}

		lines := strings.Split(ansi.Strip(m.renderSubagentBox(row)), "\n")
		if got, want := len(lines), 15; got != want {
			t.Fatalf("rendered line count = %d, want %d", got, want)
		}
		if got, want := strings.Contains(lines[0], "◇ root-task · elapsed 17s · 1m30s timeout"), true; got != want {
			t.Errorf("title = %q, contains elapsed and timeout = %t, want %t", lines[0], got, want)
		}
		for _, i := range []int{1, len(lines) - 2} {
			if got, want := strings.Trim(lines[i], " │"), ""; got != want {
				t.Errorf("padding line %d = %q, want %q", i, got, want)
			}
		}
		if got, want := strings.Contains(lines[2], "→ bash for i in {1..75}"), true; got != want {
			t.Errorf("first activity line = %q, contains command = %t, want %t", lines[2], got, want)
		}
		if got, want := strings.Contains(strings.Join(lines, "\n"), "processed batch 29/75"), true; got != want {
			t.Errorf("rendered box retains oldest fitting progress = %t, want %t", got, want)
		}
		if got, want := strings.Contains(strings.Join(lines, "\n"), "processed batch 28/75"), false; got != want {
			t.Errorf("rendered box retains clipped progress = %t, want %t", got, want)
		}
	})
}

func TestSubagentBoxKeepsInvocationAcrossMultilineProgress(t *testing.T) {
	m := newTestModel(t)
	m.width = 40
	r := newRegistry()
	id := string("child")
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	}, time.Time{})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  "bash",
		AgentID: id,
		Name:    "tool_bash",
	})
	r.applyTool(agent.ToolEvent{
		Phase:   agent.ToolProgress,
		CallID:  "bash",
		AgentID: id,
		Name:    "tool_bash",
		Output:  "one\ntwo\nthree\nfour",
	})
	row := r.byID[string(id)]
	if row == nil {
		t.Fatalf("subagent row = nil, want non-nil")
	}
	rendered := ansi.Strip(m.renderSubagentBox(row))
	if got, want := strings.Contains(rendered, "→ bash"), true; got != want {
		t.Errorf("preview contains invocation = %t, want %t", got, want)
	}
	for _, progress := range []string{"one", "two", "three", "four"} {
		if got, want := strings.Contains(rendered, progress), false; got != want {
			t.Errorf("preview contains progress %q = %t, want %t", progress, got, want)
		}
	}
}

func TestRenderStyledBorderedBoxKeepsRightHeaderAtNarrowWidth(t *testing.T) {
	const inner = 20
	rendered := ansi.Strip(renderStyledBorderedBox(" a very long title ", " 2 tool calls ", "body", "", "", inner))
	top, _, _ := strings.Cut(rendered, string(rune(10)))
	if got, want := lipgloss.Width(top), inner+4; got != want {
		t.Errorf("top width = %d, want %d", got, want)
	}
	if got, want := strings.HasSuffix(top, " 2 tool calls ─╮"), true; got != want {
		t.Errorf("top = %q retains right header = %t, want %t", top, got, want)
	}
}

func TestSubagentResumeReopensRowWithAbsoluteTelemetry(t *testing.T) {
	m := newTestModel(t)
	id := string("stable-dispatch")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: id, Slug: "child",
		Stats: agent.SubagentStats{State: agent.SubagentQueued},
	})
	row := m.registry.byID[string(id)]
	if row == nil {
		t.Fatalf("started row = nil, want non-nil")
	}
	m, _ = updateModel(m, agent.ToolEvent{
		Phase: agent.ToolStart, AgentID: id, CallID: "first-tool", Name: "tool_read",
		Stats: agent.SubagentStats{
			ContextPct: 0.5, TokPerSec: 12, ElapsedSec: 10, Compactions: 2,
			State: agent.SubagentToolExecution,
		},
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentFinished, ID: id,
		Stats: agent.SubagentStats{
			ElapsedSec: 11, Compactions: 2, State: agent.SubagentFinalizing,
			TerminalReason: agent.SubagentTerminalCancellation,
		},
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentUpdated, ID: id,
		Stats: agent.SubagentStats{State: agent.SubagentInference, Compactions: 99},
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: id, Slug: "child",
		Stats: agent.SubagentStats{State: agent.SubagentQueued},
	})

	resumed := m.registry.byID[string(id)]
	if resumed == nil {
		t.Fatalf("resumed row = nil, want non-nil")
	}
	if got, want := resumed, row; got != want {
		t.Errorf("resumed row = %p, want original %p", got, want)
	}
	if got, want := len(m.registry.rows), 2; got != want {
		t.Errorf("row count = %d, want %d", got, want)
	}
	if got, want := resumed.toolCalls, 1; got != want {
		t.Errorf("tool calls after resume = %d, want %d", got, want)
	}
	if got, want := resumed.compactions, 0; got != want {
		t.Errorf("compactions after resume = %d, want %d", got, want)
	}
	if got, want := resumed.elapsedSec, 0.0; got != want {
		t.Errorf("elapsed seconds after resume = %v, want %v", got, want)
	}
	if got, want := resumed.state, agent.SubagentQueued; got != want {
		t.Errorf("state after resume = %q, want %q", got, want)
	}
	if got, want := resumed.contextPct, 0.0; got != want {
		t.Errorf("context percentage after resume = %v, want %v", got, want)
	}
	if got, want := resumed.tokPerSec, 0.0; got != want {
		t.Errorf("decode rate after resume = %v, want %v", got, want)
	}

	m, _ = updateModel(m, agent.ToolEvent{
		Phase: agent.ToolStart, AgentID: id, CallID: "resumed-tool", Name: "tool_bash",
		Stats: agent.SubagentStats{
			ContextPct: 0.75, TokPerSec: 20, ElapsedSec: 1, Compactions: 1,
			State: agent.SubagentToolExecution,
		},
	})
	if got, want := resumed.toolCalls, 2; got != want {
		t.Errorf("continued tool calls = %d, want %d", got, want)
	}
	if got, want := resumed.compactions, 1; got != want {
		t.Errorf("continued compactions = %d, want %d", got, want)
	}
	if got, want := resumed.elapsedSec, 1.0; got != want {
		t.Errorf("continued elapsed seconds = %v, want %v", got, want)
	}
	if got, want := resumed.state, agent.SubagentToolExecution; got != want {
		t.Errorf("continued state = %q, want %q", got, want)
	}
	if got, want := resumed.contextPct, 0.75; got != want {
		t.Errorf("continued context percentage = %v, want %v", got, want)
	}
	if got, want := resumed.tokPerSec, 20.0; got != want {
		t.Errorf("continued decode rate = %v, want %v", got, want)
	}

	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentUpdated, ID: id,
		Stats: agent.SubagentStats{
			State: agent.SubagentToolExecution, Compactions: 1,
		},
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentCompacted, ID: id, Compactions: 1,
	})
	if got, want := resumed.compactions, 1; got != want {
		t.Errorf("repeated compactions = %d, want %d", got, want)
	}
}

func TestSubagentResumeCompactedEventUsesAbsoluteTotal(t *testing.T) {
	r := newRegistry()
	id := string("stable-dispatch")
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	}, time.Time{})
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentFinished, ID: id,
		Stats: agent.SubagentStats{Compactions: 2},
	}, time.Time{})
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	}, time.Time{})
	r.applySubagent(agent.SubagentEvent{
		Phase:       agent.SubagentCompacted,
		ID:          id,
		Compactions: 1,
	}, time.Time{})
	r.applySubagent(agent.SubagentEvent{
		Phase:       agent.SubagentCompacted,
		ID:          id,
		Compactions: 1,
	}, time.Time{})

	row := r.byID[string(id)]
	if row == nil {
		t.Fatalf("resumed row = nil, want non-nil")
	}
	if got, want := row.compactions, 1; got != want {
		t.Errorf("compactions after repeated compacted event = %d, want %d", got, want)
	}
}

func TestSubagentPreviewShortHeightKeepsNewestActivity(t *testing.T) {
	cases := []struct {
		name           string
		height         int
		state          agent.SubagentState
		terminalReason agent.SubagentTerminalReason
		newest         string
	}{
		{
			name:   "Live",
			height: 5,
			state:  agent.SubagentInference,
			newest: "newest live activity",
		},
		{
			name:           "Terminal",
			height:         6,
			state:          agent.SubagentFinalizing,
			terminalReason: agent.SubagentTerminalNormalCompletion,
			newest:         "final terminal activity",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			m.height = tc.height
			row := &agentRow{
				label: "child", kind: kindAgent, state: tc.state,
				terminalReason: tc.terminalReason,
				activity: []activityEntry{
					{kind: activitySummary, line: "oldest activity"},
					{kind: activitySummary, line: "middle activity"},
					{kind: activitySummary, line: tc.newest},
				},
			}
			rendered := ansi.Strip(m.renderSubagentBox(row))
			if got, want := strings.Contains(rendered, tc.newest), true; got != want {
				t.Errorf("preview contains newest activity = %t, want %t", got, want)
			}
			if got, want := strings.Contains(rendered, "oldest activity"), false; got != want {
				t.Errorf("preview contains oldest activity = %t, want %t", got, want)
			}
			if got, want := strings.Contains(rendered, string(tc.state)), true; got != want {
				t.Errorf("preview contains state = %t, want %t", got, want)
			}
			if tc.terminalReason != "" {
				if got, want := strings.Contains(rendered, "terminal normal completion"), true; got != want {
					t.Errorf("preview contains terminal reason = %t, want %t", got, want)
				}
			}
		})
	}
}

func TestSubagentPreviewShortAndNarrow(t *testing.T) {
	m := newTestModel(t)
	m.width = 18
	m.height = 3
	row := &agentRow{
		label: "child-with-long-label", kind: kindAgent,
		state: agent.SubagentFinalizing, terminalReason: agent.SubagentTerminalStreamFailure,
		activity: []activityEntry{{kind: activitySummary, line: "activity must be clipped first"}},
	}
	rendered := ansi.Strip(m.renderSubagentBox(row))
	if got, want := strings.Contains(rendered, "terminal"), true; got != want {
		t.Errorf("short preview contains terminal reason = %t, want %t", got, want)
	}
	if got, want := strings.Contains(rendered, "activity must"), false; got != want {
		t.Errorf("short preview contains activity = %t, want %t", got, want)
	}
	for i, line := range strings.Split(rendered, "\n") {
		if got, want := lipgloss.Width(line) <= m.width, true; got != want {
			t.Errorf("line %d width bounded = %t, want %t; line %q", i, got, want, line)
		}
	}
}

func TestSubagentPreviewClipsAndNormalizesBody(t *testing.T) {
	const inner = 8
	m := newTestModel(t)
	m.width = inner + 4
	body := "abcdefghijklmnop" + string([]byte{13, 9, 27}) + "[2Junsafe" + string(rune(10)) + "qrstuvwxyz"
	row := &agentRow{
		label: "abcdefghijklmnop", kind: kindAgent,
		state:    agent.SubagentFinalizing,
		activity: []activityEntry{{kind: activitySummary, line: body}},
	}
	rendered := ansi.Strip(m.renderSubagentBox(row))
	if got, want := strings.ContainsAny(rendered, string([]byte{13, 9})), false; got != want {
		t.Errorf("rendered box contains control characters = %t, want %t", got, want)
	}
	if got, want := strings.Contains(rendered, "[2J"), false; got != want {
		t.Errorf("rendered box contains escape payload = %t, want %t", got, want)
	}
	for i, line := range strings.Split(rendered, string(rune(10))) {
		if got, want := lipgloss.Width(line) <= inner+4, true; got != want {
			t.Errorf("line %d width bounded = %t, want %t; line %q", i, got, want, line)
		}
	}
}
func TestSubagentActivityUsesExactDispatchID(t *testing.T) {
	m := newTestModel(t)
	first := string("first")
	second := string("second")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    first,
		Slug:  "dup",
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    second,
		Slug:  "dup",
	})
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  "exec",
		AgentID: second,
		Name:    "tool_bash",
	})
	if got, want := len(m.registry.byID[string(first)].activity), 0; got != want {
		t.Errorf("first activity = %d, want %d", got, want)
	}
	if got, want := len(m.registry.byID[string(second)].activity), 1; got != want {
		t.Errorf("second activity = %d, want %d", got, want)
	}
}

func TestSubagentToolDoneUpgradesExactStart(t *testing.T) {
	m := newTestModel(t)
	id := string("child")
	exec := string("exec")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	})
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  exec,
		AgentID: id,
		Name:    "tool_bash",
	})
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:   agent.ToolProgress,
		CallID:  exec,
		AgentID: id,
		Name:    "tool_bash",
		Output:  "output",
	})
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:    agent.ToolDone,
		CallID:   exec,
		AgentID:  id,
		Name:     "tool_bash",
		Terminal: agent.Terminal{Outcome: agent.OutcomeError},
	})
	row := m.registry.byID[string(id)]
	if got, want := len(row.activity), 1; got != want {
		t.Fatalf("activity = %d, want %d", got, want)
	}
	if got, want := row.activity[0].line, "✗ bash"; got != want {
		t.Errorf("activity = %q, want %q", got, want)
	}
	if got, want := row.activity[0].kind, activitySummary; got != want {
		t.Errorf("completed activity kind = %d, want %d", got, want)
	}
}

func TestSubagentFinishRemovesWithoutToolDone(t *testing.T) {
	m := newTestModel(t)
	id := string("child")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	})
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:   agent.ToolStart,
		CallID:  "exec",
		AgentID: id,
		Name:    "tool_bash",
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentFinished,
		ID:    id,
		Slug:  "child",
	})
	if got := m.registry.byID[string(id)]; got != nil {
		t.Errorf("row = %v, want nil", got)
	}
}

func TestFocusReleasedWhenFocusedRowsFinish(t *testing.T) {
	m := newTestModel(t)
	id := string("child")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    id,
		Slug:  "child",
	})
	m.panelFocus = 1
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentFinished,
		ID:    id,
		Slug:  "child",
	})
	if got, want := m.panelFocus, -1; got != want {
		t.Errorf("panel focus = %d, want %d", got, want)
	}
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   "task",
		TaskSlug: "task",
		Name:     "tool_bash",
	})
	m.panelFocus = 1
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:    agent.ToolDone,
		CallID:   "task",
		TaskSlug: "task",
		Name:     "tool_bash",
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	})
	if got, want := m.panelFocus, -1; got != want {
		t.Errorf("panel focus = %d, want %d", got, want)
	}
}

func TestFocusStaysOnRowAfterEarlierRemoval(t *testing.T) {
	m := newTestModel(t)
	first := string("first")
	second := string("second")
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    first,
		Slug:  "first",
	})
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    second,
		Slug:  "second",
	})
	m.panelFocus = 2
	m, _ = updateModel(m, agent.SubagentEvent{
		Phase: agent.SubagentFinished,
		ID:    first,
		Slug:  "first",
	})
	if got, want := m.panelFocus, 1; got != want {
		t.Errorf("panel focus = %d, want %d", got, want)
	}
	if got, want := m.registry.rows[m.panelFocus].key, string(second); got != want {
		t.Errorf("focused row = %q, want %q", got, want)
	}
}

func TestSubagentUsesSlugIdentity(t *testing.T) {
	m := newTestModel(t)
	m.width = 120
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: "child", Slug: "chosen-worker",
		EffectiveEffort: llm.EffortLow,
	}, time.Time{})
	row := m.registry.byID["child"]
	if row == nil {
		t.Fatalf("child row = nil, want non-nil")
	}
	panel := ansi.Strip(m.subPanel())
	if got, want := strings.Contains(panel, "chosen-worker (low)"), true; got != want {
		t.Errorf("panel contains slug and effort = %t, want %t", got, want)
	}
	if got, want := strings.Count(panel, "\n"), len(m.registry.rows); got != want {
		t.Errorf("panel newline count = %d, want %d", got, want)
	}
	box := ansi.Strip(m.renderSubagentBox(row))
	top, _, _ := strings.Cut(box, "\n")
	if got, want := strings.Contains(top, "chosen-worker"), true; got != want {
		t.Errorf("box title contains slug = %t, want %t", got, want)
	}
	for i, line := range strings.Split(box, "\n") {
		if got, want := lipgloss.Width(line), m.width; got > want {
			t.Errorf("box line %d width = %d, want <= %d", i, got, want)
		}
	}
}

func TestRegistryPreparingSubagentBecomesExecutingInPlace(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })

	r := newRegistry()
	accepted := time.Unix(100, 0)
	executing := accepted.Add(time.Minute)
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted, ID: "dispatch", Slug: "worker", StartedAt: accepted,
		EffectiveEffort: llm.EffortLow, Stats: agent.SubagentStats{State: agent.SubagentPreparing},
	}, accepted)
	row := r.byID["dispatch"]
	if row == nil {
		t.Fatalf("accepted row = nil, want non-nil")
	}
	if got, want := rowCells(row).model, "waiting..."; got != want {
		t.Errorf("preparing cell = %q, want %q", got, want)
	}
	r.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentUpdated, ID: "dispatch", StartedAt: executing, EffectiveEffort: llm.EffortHigh, Recursive: true,
		Stats: agent.SubagentStats{State: agent.SubagentQueued, ModelName: "child-model"},
	}, executing)
	if got, want := r.byID["dispatch"], row; got != want {
		t.Errorf("execution row = %p, want %p", got, want)
	}
	if got, want := len(r.rows), 2; got != want {
		t.Errorf("rows including main = %d, want %d", got, want)
	}
	if got, want := rowCells(row).model, "child-model"; got != want {
		t.Errorf("executing cell = %q, want %q", got, want)
	}
	if got, want := row.startedAt, executing; !got.Equal(want) {
		t.Errorf("execution start = %v, want %v", got, want)
	}
	if got, want := row.effort, "high"; got != want {
		t.Errorf("execution effort = %q, want %q", got, want)
	}
	panel := (model{
		registry:   r,
		width:      80,
		panelFocus: 0,
	}).subPanel()
	if want := styleAgentLabel.Bold(true).Render("worker (high)"); !strings.Contains(panel, want) {
		t.Errorf("panel = %q, want bold label %q", panel, want)
	}
}

func TestUnregisteredToolInChildPreviews(t *testing.T) {
	m := newTestModel(t)
	m.tools = map[string]tools.Display{"tool_subagent": {Verb: "subagent"}}
	for _, id := range []string{"native", "child"} {
		m, _ = updateModel(m, agent.SubagentEvent{
			Phase: agent.SubagentStarted,
			ID:    id,
			Slug:  id,
		})
	}
	m, _ = updateModel(m, agent.ToolEvent{
		Phase:   agent.ToolStart,
		AgentID: "native",
		Name:    "Bash",
	})
	ev := agent.ToolEvent{
		Phase:        agent.ToolStart,
		AgentID:      "child",
		CallID:       "call",
		Name:         "tool_subagent",
		Unregistered: true,
	}
	m, _ = updateModel(m, ev)
	rows := m.live().Rows
	if got, want := rows[1].Preview, "→ Bash"; got != want {
		t.Errorf("native preview = %q, want %q", got, want)
	}
	if got, want := rows[2].Preview, `→ unregistered tool: "tool_subagent"`; got != want {
		t.Errorf("child preview on start = %q, want %q", got, want)
	}
	ev.Phase, ev.Terminal.Outcome = agent.ToolDone, agent.OutcomeError
	m, _ = updateModel(m, ev)
	if got, want := m.live().Rows[2].Preview, `✗ unregistered tool: "tool_subagent"`; got != want {
		t.Errorf("child preview on done = %q, want %q", got, want)
	}
}

func TestLiveRowPreviews(t *testing.T) {
	m := newTestModel(t)
	for _, id := range []string{"a", "b"} {
		m.registry.applySubagent(agent.SubagentEvent{
			Phase: agent.SubagentStarted,
			ID:    id,
			Slug:  "dup",
		}, time.Time{})
	}
	for _, ev := range []agent.ToolEvent{
		{Phase: agent.ToolStart, Name: "main-only"},
		{
			Phase:   agent.ToolStart,
			AgentID: "b",
			Name:    "read",
			Detail:  "child-only",
		},
		{
			Phase:    agent.ToolStart,
			AgentID:  "b",
			TaskSlug: "job",
			CallID:   "c",
			Name:     "bash",
			Detail:   "run",
		},
		{
			Phase:    agent.ToolProgress,
			AgentID:  "b",
			TaskSlug: "job",
			CallID:   "c",
			Output:   strings.Repeat("old\n", activityPreviewMax) + strings.Repeat("界", 10000) + "\n\x1b[31mnew\x1b[0m\tline\n",
		},
	} {
		m.registry.applyTool(ev)
	}
	rows := m.live().Rows
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	for i, want := range []string{"", "a", "b", "task:c"} {
		if rows[i].Key != want {
			t.Errorf("row %d key = %q, want %q", i, rows[i].Key, want)
		}
	}
	for i, want := range []string{"", "", "→ read child-only"} {
		if rows[i].Preview != want {
			t.Errorf("row %d preview = %q, want %q", i, rows[i].Preview, want)
		}
	}
	lines := strings.Split(rows[3].Preview, "\n")
	if len(lines) != activityPreviewMax-2 || lines[0] != "→ bash run" || lines[len(lines)-1] != "new line" {
		t.Fatalf("unexpected task preview: %q", lines)
	}
	if line := lines[len(lines)-2]; line != strings.Repeat("界", activityLineBytes/len("界")) || !utf8.ValidString(line) {
		t.Errorf("multibyte line = %q", line)
	}
}
