package tools

import (
	"context"
	"io"
)

type progressKey struct{}

func WithProgress(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, progressKey{}, report)
}

// ProgressWriter copies output to the underlying writer and reports
// complete lines when a progress callback is present.
func ProgressWriter(ctx context.Context, output io.Writer) io.Writer {
	report, _ := ctx.Value(progressKey{}).(func(string))
	if report == nil {
		return output
	}
	return &progressWriter{out: output, progress: report}
}
