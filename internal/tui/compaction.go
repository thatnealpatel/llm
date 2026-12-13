package tui

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"patel.codes/llm/internal/agent"
)

func (m *model) autocompactCommand(args []string) tea.Cmd {
	if len(args) != 1 {
		return m.printBlock(hintBlock{"usage: /autocompact <token count>"})
	}
	setting, err := parseAutocompact(args[0])
	if err != nil {
		return m.printBlock(errorBlock{fmt.Sprintf("autocompact: invalid token count %q: %v", args[0], err)})
	}
	return m.setCompaction(setting)
}

func parseAutocompact(text string) (int, error) {
	const kilo = 1000
	scaled := strings.HasSuffix(text, "k") || strings.HasSuffix(text, "K")
	if scaled {
		text = text[:len(text)-1]
	}
	count, err := strconv.Atoi(strings.ReplaceAll(text, ",", ""))
	if err != nil {
		return 0, err
	}
	if scaled {
		if count < math.MinInt/kilo || count > math.MaxInt/kilo {
			return 0, strconv.ErrRange
		}
		count *= kilo
	}
	return count, nil
}

type compactionSettingResultMsg struct {
	setting int
	err     error
}

func (m *model) setCompaction(setting int) tea.Cmd {
	if m.compactionInFlight {
		m.compactionLatest = new(setting)
		return nil
	}
	// Keep forks blocked through the result,
	// which may submit a newer setting.
	m.compactionInFlight = true
	a := m.agent
	return m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.CompactionSettingRequest{Setting: setting, Response: make(chan error, 1)}
		err := a.Ask(ctx, request)
		if err == nil {
			err = <-request.Response
		}
		return compactionSettingResultMsg{setting: setting, err: err}
	})
}

func (m *model) compactionSettingResult(msg compactionSettingResultMsg) tea.Cmd {
	m.compactionInFlight = false
	var next tea.Cmd
	if setting := m.compactionLatest; setting != nil {
		m.compactionLatest = nil
		next = m.setCompaction(*setting)
	}
	if msg.err != nil {
		return tea.Batch(m.printBlock(errorBlock{"autocompact: " + msg.err.Error()}), next)
	}
	return tea.Batch(m.printBlock(hintBlock{fmt.Sprintf("autocompact set to %d (ctx %d%%)", msg.setting, m.contextFillPercent())}), next)
}

func (m model) contextFillPercent() int {
	fill := min(max(m.runtimeStatus.ContextFill, 0), 1)
	return int(fill*100 + 0.5)
}

type compactionVisual uint8

const (
	compactionIdle compactionVisual = iota
	compactionWorking
	compactionSuccess
	compactionFailure
)

const compactionSuccessDuration = 10 * time.Second

type compactionExpiryMsg struct {
	compactions int
}

func compactionExpiryCmd(compactions int) tea.Cmd {
	return tea.Tick(compactionSuccessDuration, func(time.Time) tea.Msg {
		return compactionExpiryMsg{compactions: compactions}
	})
}

func (m *model) handleContextEvent(event agent.ContextEvent) tea.Cmd {
	if event.AgentID != "" {
		return m.listen()
	}
	status := event.Status
	m.runtimeStatus.Compaction = status
	m.runtimeStatus.Compactions = event.Compactions
	if !status.Running && status.Outcome == agent.ContextOutcomeCommitted &&
		event.Compactions > m.compactionExpiryScheduled {
		m.compactionExpiryScheduled = event.Compactions
		return tea.Batch(m.listen(), compactionExpiryCmd(event.Compactions))
	}
	return m.listen()
}

func (m *model) handleCompactionExpiry(compactions int) {
	status := m.runtimeStatus.Compaction
	if m.runtimeStatus.Compactions == compactions && !status.Running && status.Outcome == agent.ContextOutcomeCommitted {
		m.compactionExpiredThrough = max(m.compactionExpiredThrough, compactions)
	}
}

func compactionVisualFor(snapshot agent.RuntimeStatus, expiredThrough int) compactionVisual {
	status := snapshot.Compaction
	switch {
	case status.Running:
		return compactionWorking
	case status.Outcome == agent.ContextOutcomeCommitted:
		if snapshot.Compactions > expiredThrough {
			return compactionSuccess
		}
		return compactionIdle
	case status.Outcome == agent.ContextOutcomeBelow:
		return compactionIdle
	case status.Outcome != "":
		return compactionFailure
	default:
		return compactionIdle
	}
}

func (m model) compactionSegment() string {
	snapshot := m.runtimeStatus
	text := fmt.Sprintf("compact %d", snapshot.Compactions)
	switch compactionVisualFor(snapshot, m.compactionExpiredThrough) {
	case compactionWorking:
		return styleDotWorking.Render(text)
	case compactionSuccess:
		return styleDotDone.Render(text)
	case compactionFailure:
		return styleDotError.Render(text)
	default:
		return statusField("compact", fmt.Sprint(snapshot.Compactions))
	}
}
