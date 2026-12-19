// Command mirror serves tagged yah module releases.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"patel.codes/llm/internal/mirror"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Printf("mirror %s\n", security.BuildVersion())
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "mirror: "+err.Error())
		os.Exit(1)
	}
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home directory: %w", err)
	}
	root := flag.String("root", filepath.Join(home, ".mirror"), "module artifact root")
	flag.Parse()

	ctx := context.Background()
	localClient := new(local.Client)
	ip, _, err := security.Self(ctx, localClient)
	if err != nil {
		return fmt.Errorf("resolve tailscale IP: %w", err)
	}
	host := ip.String()
	readAddr := net.JoinHostPort(host, strconv.Itoa(security.UntrustedPort))
	trustedAddr := net.JoinHostPort(host, strconv.Itoa(security.TrustedPort))
	errorsChannel := make(chan error, 2)
	read := yetwork.RequirePeer(localClient, mirror.New(*root))
	go func() { errorsChannel <- http.ListenAndServe(readAddr, read) }()
	go func() { errorsChannel <- http.ListenAndServe(trustedAddr, mirror.UploadHandler(*root)) }()
	return <-errorsChannel
}
