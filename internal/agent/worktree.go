package agent

import "context"

type CancellationScope uint8

const (
	CancelAllTasks CancellationScope = iota + 1
	CancelAllSubagents
	CancelEverything
)

type WorkCounts struct {
	Tasks     int
	Subagents int
}

type CancellationResult struct {
	Attempted WorkCounts
	Succeeded WorkCounts
}

type bulkOwnerResponse struct {
	result     CancellationResult
	children   []*Agent
	background []*backgroundChild
}

// WorkTree is a small context-bound
// TUI-facing handle for tree-wide
// inspection and cancellation, built on
// Ask.
type WorkTree struct{ root *Agent }

func NewWorkTree(root *Agent) *WorkTree { return &WorkTree{root: root} }

func (w *WorkTree) LiveWork(ctx context.Context) WorkCounts {
	return liveWork(ctx, w.root)
}

func liveWork(ctx context.Context, a *Agent) WorkCounts {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return WorkCounts{}
	}
	current := <-response
	counts := WorkCounts{
		Tasks:     current.tasks,
		Subagents: len(current.children) + len(current.background),
	}
	for _, child := range current.children {
		nested := liveWork(ctx, child)
		counts.Tasks += nested.Tasks
		counts.Subagents += nested.Subagents
	}
	return counts
}

func (w *WorkTree) CancelWork(ctx context.Context, scope CancellationScope) CancellationResult {
	return cancelWork(ctx, w.root, scope)
}

func cancelWork(ctx context.Context, a *Agent, scope CancellationScope) CancellationResult {
	request := &cancelScopeRequest{
		response: make(chan bulkOwnerResponse, 1),
		scope:    scope,
	}
	if err := a.Ask(ctx, request); err != nil {
		return CancellationResult{}
	}
	response := <-request.response
	if scope != CancelAllTasks {
		for _, child := range response.background {
			response.result.Attempted.Subagents++
			child.cancel(errSubagentCancelled)
			response.result.Succeeded.Subagents++
		}
	}
	for _, child := range response.children {
		nested := cancelWork(ctx, child, scope)
		response.result.Attempted.Tasks += nested.Attempted.Tasks
		response.result.Attempted.Subagents += nested.Attempted.Subagents
		response.result.Succeeded.Tasks += nested.Succeeded.Tasks
		response.result.Succeeded.Subagents += nested.Succeeded.Subagents
		if scope != CancelAllTasks {
			response.result.Attempted.Subagents++
			if requestCanceling(ctx, child, errSubagentCancelled) {
				response.result.Succeeded.Subagents++
			}
		}
	}
	return response.result
}

func (w *WorkTree) CancelID(ctx context.Context, id string) bool {
	return cancelWorkID(ctx, w.root, id)
}

// CancelTask accepts cancellation for the matching owner and tool call.
func (w *WorkTree) CancelTask(ctx context.Context, agentID, id string) bool {
	if id == "" {
		return false
	}
	return cancelTaskID(ctx, w.root, agentID, id)
}

func cancelTaskID(ctx context.Context, root *Agent, agentID, id string) bool {
	if root.id == agentID {
		request := &cancelTaskRequest{
			response: make(chan bool, 1),
			id:       id,
		}
		if err := root.Ask(ctx, request); err != nil {
			return false
		}
		return <-request.response
	}
	response := make(chan work, 1)
	if err := root.Ask(ctx, &workRequest{response: response}); err != nil {
		return false
	}
	for _, child := range (<-response).children {
		if cancelTaskID(ctx, child, agentID, id) {
			return true
		}
	}
	return false
}

func cancelWorkID(ctx context.Context, root *Agent, id string) bool {
	response := make(chan work, 1)
	if err := root.Ask(ctx, &workRequest{response: response}); err != nil {
		return false
	}
	current := <-response
	for _, child := range current.background {
		if child.id == id {
			child.cancel(errSubagentCancelled)
			return true
		}
	}
	for _, child := range current.children {
		if child.id == id {
			return requestCanceling(ctx, child, errSubagentCancelled)
		}
		if cancelWorkID(ctx, child, id) {
			return true
		}
	}
	return false
}
