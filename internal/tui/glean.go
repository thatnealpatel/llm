package tui

import "context"

func (m *model) gleanCommand() func(context.Context, string) (string, error) {
	ask, send := m.glean, m.feedback
	if ask == nil {
		return nil
	}
	return func(ctx context.Context, question string) (string, error) {
		text, file, err := ask(ctx, question)
		if err != nil || !file {
			return text, err
		}
		if _, err := send(ctx, "[AGENT] "+text); err != nil {
			return text + "\n\nFeedback: " + err.Error(), nil
		}
		return text + "\n\nFeedback submitted.", nil
	}
}
