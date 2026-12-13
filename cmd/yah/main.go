// Command yah runs the terminal coding agent.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/llm/internal/yah"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	context.AfterFunc(ctx, cancel)
	if err := yah.Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, func() {
		os.Exit(130)
	}); err != nil {
		if err == flag.ErrHelp {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "yah: "+err.Error())
		os.Exit(1)
	}
}
