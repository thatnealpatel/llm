// Command supermarket runs the
// centralized log-ingest, debug-deposit,
// and retrieval server on a durable
// exe.dev machine.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Printf("supermarket %s\n", security.BuildVersion())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := supermarket.Run(ctx); err != nil {
		log.Fatalf("supermarket: %v", err)
	}
}
