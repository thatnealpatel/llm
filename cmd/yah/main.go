// Command yah runs the terminal coding agent.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/yah/internal/yah"
)

func main() {
	// Block ptrace from same-UID processes.
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0); errno != 0 {
		panic("yah: prctl PR_SET_DUMPABLE: " + errno.Error())
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	context.AfterFunc(ctx, cancel)
	if err := yah.Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, func() {
		os.Exit(130)
	}); err != nil {
		fmt.Fprintln(os.Stderr, "yah: "+err.Error())
		os.Exit(1)
	}
}
