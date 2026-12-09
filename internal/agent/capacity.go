package agent

import (
	"context"
	"fmt"

	"patel.codes/llm/internal/llm"
)

type taskDeltaRequest struct {
	delta    int
	response chan struct{}
}

func (a *Agent) reportTaskDelta(delta int) {
	root := a.treeOwner()
	if root == a {
		a.applyTaskDelta(delta)
		return
	}
	request := &taskDeltaRequest{delta: delta, response: make(chan struct{}, 1)}
	if root.Ask(context.Background(), request) == nil {
		<-request.response
	}
}

func (a *Agent) applyTaskDelta(delta int) {
	a.liveTreeTasks += delta
	a.adviseCapacity()
}

func (a *Agent) adviseCapacity() {
	if a.activeSubagents < maxActiveSubagents && a.liveTreeTasks <= 16 {
		a.capacityAdvised = false
		return
	}
	if a.phase != ownerAccepting || a.capacityAdvised {
		return
	}
	a.capacityAdvised = true
	a.appendBus(BusMessage{Role: llm.RoleSystem, Content: llm.YahHarness(fmt.Sprintf(
		"Capacity advisory: %d subagent slots occupied and %d live background tool_task entries across the agent tree at trigger time. Inspect agents and tasks with tool_task and use tool_ytop to inspect host utilization. Steer agents or order work if needed. If this looks normal and nothing is negatively affected, do nothing and state why.",
		a.activeSubagents, a.liveTreeTasks))})
}
