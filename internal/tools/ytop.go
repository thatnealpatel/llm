package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"patel.codes/llm/internal/machine"
)

const (
	ytopName        = "tool_ytop"
	ytopDescription = `Report machine capacity, CPU utilization sampled over 100 milliseconds, and current memory utilization as JSON.`
)

var ytopSchema = Parameters{}

func YtopTool() *Function {
	return NewFunction(&Definition{
		Name: ytopName, Description: ytopDescription, Schema: ytopSchema,
		Verb: "ytop",
	}, runYtop)
}

func runYtop(_ context.Context, input jsontext.Value) Result {
	if _, err := Unmarshal[struct{}](ytopSchema, input); err != nil {
		return Result{Error: fmt.Errorf("invalid ytop input: %w", err)}
	}
	usage, err := machine.Snapshot()
	if err != nil {
		return Result{Error: fmt.Errorf("ytop: %w", err)}
	}
	body, err := json.Marshal(usage)
	if err != nil {
		return Result{Error: fmt.Errorf("ytop: marshal: %w", err)}
	}
	return Result{Output: string(body)}
}
