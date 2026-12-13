// Command koa is the agent client for fleet services
// on the untrusted port.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/llm/internal/koa"
	"tailscale.com/client/local"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	args := os.Args[1:]
	var (
		tag string
		err error
	)
	if len(args) == 0 || args[0] != "notify" {
		tag, err = koa.SessionTag()
	}
	if err == nil {
		err = koa.Run(ctx, &koa.Env{
			Tailscale:  new(local.Client),
			Client:     http.DefaultClient,
			Stdout:     os.Stdout,
			Stderr:     os.Stderr,
			SessionTag: tag,
			Gerrit:     os.Getenv("KOA_GERRIT"),
		}, args)
	}
	if err == flag.ErrHelp {
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "koa: "+err.Error())
		os.Exit(1)
	}
}
