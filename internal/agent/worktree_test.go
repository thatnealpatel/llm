package agent

import (
	"context"
	"sync"
	"testing"

	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

type laneTreeAgent struct {
	*laneRunningAgent
	parent     *Agent
	id         string
	finishOnce sync.Once
}

func admitLaneChild(t *testing.T, parent *Agent, id string, toolsList []tools.Tool, sink func(Event)) *laneTreeAgent {
	t.Helper()
	child, err := New(t.Context(), &Params{
		Settings:   &store.Runtime{Inference: *laneInference("child")},
		Models:     laneModels(t),
		Tools:      toolsList,
		ID:         id,
		Slug:       id,
		Root:       t.TempDir(),
		Parent:     parent,
		Catalog:    parent.catalog,
		Sink:       sink,
		HTTPClient: testClient(t, &fixtureRouter{primary: scriptHandler{complete: (&laneProvider{}).respond}}),
	})
	if err != nil {
		t.Fatalf("new child %q: %v", id, err)
	}
	running := &laneRunningAgent{agent: child, done: make(chan error, 1)}
	wrapped := &laneTreeAgent{
		laneRunningAgent: running,
		parent:           parent,
		id:               id,
	}
	admission := &childAdmission{
		id: id, child: child, response: make(chan error, 1),
		start: func(ctx context.Context) { running.done <- child.Run(ctx) },
	}
	if err := parent.Ask(t.Context(), admission); err != nil {
		t.Fatalf("admit child %q: %v", id, err)
	}
	if err := <-admission.response; err != nil {
		t.Fatalf("admit child %q: %v", id, err)
	}
	t.Cleanup(func() { wrapped.finish(t) })
	return wrapped
}

func (a *laneTreeAgent) finish(t *testing.T) {
	t.Helper()
	a.finishOnce.Do(func() {
		a.stop(t, true)
		if err := a.parent.Ask(context.WithoutCancel(t.Context()), childFinished{id: a.id, message: BusMessage{Content: a.id + " finished"}}); err != nil {
			t.Errorf("finish child %q: %v", a.id, err)
		}
	})
}
