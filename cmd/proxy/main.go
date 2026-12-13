// Command proxy runs the gas-station
// proxy: the security boundary on a
// fixed tailnet node.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/security"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Printf("proxy %s\n", security.BuildVersion())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := proxy.Run(ctx); err != nil {
		log.Fatalf("proxy: %v", err)
	}
}
