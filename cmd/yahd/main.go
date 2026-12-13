package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yahd"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Printf("yahd %s\n", security.BuildVersion())
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "yahd: "+err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if err := security.InitializePaths(); err != nil {
		return err
	}
	defaultPath, err := yahd.ConfigPath()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("yahd", flag.ContinueOnError)
	path := flags.String("config", defaultPath, "host configuration")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: yahd [-config path]")
	}
	config, err := yahd.LoadConfig(*path)
	if err != nil {
		return err
	}
	client := new(local.Client)
	status, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if status.Self == nil || status.Self.Tags == nil {
		return errors.New("local host has no recognized yah role tags")
	}
	var roles []string
	for _, tag := range status.Self.Tags.AsSlice() {
		if role, found := strings.CutPrefix(tag, "tag:yah-"); found && yahd.RecognizedRole(role) {
			roles = append(roles, role)
		}
	}
	slices.Sort(roles)
	configured := slices.Clone(config.Roles)
	slices.Sort(configured)
	if !slices.Equal(roles, configured) {
		return fmt.Errorf("configured roles %v do not match local tailnet roles %v", configured, roles)
	}
	ip, _, err := yetwork.Self(ctx, client)
	if err != nil {
		return err
	}
	binDir, err := yahd.GoBinDir(ctx)
	if err != nil {
		return err
	}
	executor := &yahd.Executor{
		Config:     config,
		BinDir:     binDir,
		Host:       ip.String(),
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
	}
	handler := yahd.New(executor, security.BuildVersion())
	defer handler.Close()
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), fmt.Sprint(security.YahdPort)))
	if err != nil {
		return err
	}
	defer listener.Close()

	var sweep sync.WaitGroup
	defer sweep.Wait()
	sweepCtx, stopSweep := context.WithCancel(ctx)
	defer stopSweep()
	sweep.Go(func() {
		yahd.RunDiskSweeps(sweepCtx, binDir)
	})
	if slices.Contains(roles, "sandbox") {
		sweep.Go(func() {
			yahd.RunYFS(sweepCtx, security.HomeDir, client)
		})
	}
	sweep.Go(func() {
		yahd.RunCorpusSweeps(sweepCtx, client, debug.CorpusPaths{
			Sessions:  security.SessionsDir,
			Downloads: security.DownloadsDir,
		})
	})

	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	select {
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)
	closeErr := server.Close()
	serveErr := <-result
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(shutdownErr, closeErr, serveErr)
}
