package cancel

import (
	"context"
	"os"
	x "os/exec"
)

type command = x.Cmd

func afterStart(ctx context.Context) error {
	var cmd *command = x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		if nil == (cmd).Process { // want "redundant Process nil check"
			return os.ErrProcessDone
		}
		return nil
	}
	return cmd.Run()
}

func otherReceiver(ctx context.Context) error {
	cmd := x.CommandContext(ctx, "unused")
	other := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		if other.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	return cmd.Run()
}

func lookalike() {
	var cmd struct {
		Process *os.Process
		Cancel  func() error
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
}

func shadowedCancel(ctx context.Context) {
	cmd := struct {
		*x.Cmd
		Cancel func() error
	}{Cmd: x.CommandContext(ctx, "unused")}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
}

func shadowedProcess(ctx context.Context) {
	cmd := struct {
		*x.Cmd
		Process *os.Process
	}{Cmd: x.CommandContext(ctx, "unused")}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
}

func directCall(ctx context.Context) error {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	return cmd.Cancel()
}

func escaped(ctx context.Context, consume func(*x.Cmd)) {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	consume(cmd)
}

func rebind(ctx context.Context) error {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	cmd = x.CommandContext(ctx, "other")
	return cmd.Run()
}

func resetProcess(ctx context.Context) error {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		cmd.Process = nil
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	return cmd.Run()
}

func addressOfProcess(ctx context.Context, reset func(**os.Process)) error {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		reset(&cmd.Process)
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return nil
	}
	return cmd.Run()
}

func nestedClosure(ctx context.Context, save func(func() bool)) error {
	cmd := x.CommandContext(ctx, "unused")
	cmd.Cancel = func() error {
		save(func() bool { return cmd.Process == nil })
		return nil
	}
	return cmd.Run()
}
