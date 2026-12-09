// yah is yet another harness that has terminal
// and web inferfaces with support for TeX out
// of the box.
//
// # Design
//
// TODO(nealpatel): Fill this in.
//
// # Security
//
// yah should only be used inside of VM sandboxes
// in the manner described in SECURITY.md.
//
// The internal/chat package does not promise to
// protect against an adversarial agent loop when
// viewed in the browser.
package main

import (
	"context"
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
		fmt.Fprintln(os.Stderr, "yah: "+err.Error())
		os.Exit(1)
	}
}
