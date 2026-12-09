package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yogs"
	"tailscale.com/client/local"
)

func help(w io.Writer, flags *flag.FlagSet) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  yogs follow")
	fmt.Fprintln(w, "  yogs query regexp [query flags]")
	fmt.Fprintln(w, "  yogs help")
	fmt.Fprintln(w, "\nQuery predicates are ANDed. The regexp and -hostmatch use Go regular expressions.")
	fmt.Fprintln(w, "-after and -before are inclusive Unix-millisecond bounds.")
	fmt.Fprintln(w, "\nExamples:")
	fmt.Fprintln(w, `  yogs query 'timeout|deadline' -level WARN`)
	fmt.Fprintln(w, `  yogs query 'session=' -hostmatch '^yah-forge' -after 1786492800000 -limit 200`)
	fmt.Fprintln(w)
	flags.SetOutput(w)
	flags.PrintDefaults()
}

func main() {
	flags := flag.NewFlagSet("yogs", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	flags.Usage = func() {}
	host := flags.String("host", "", "exact host to match")
	hostMatch := flags.String("hostmatch", "", "Go regexp matched against host")
	level := flags.String("level", "", "minimum level: DEBUG, INFO, WARN, or ERROR")
	after := flags.Int64("after", 0, "inclusive lower source-time bound in Unix milliseconds")
	before := flags.Int64("before", 0, "inclusive upper source-time bound in Unix milliseconds")
	limit := flags.Int("limit", 0, "maximum results (default 100, maximum 500)")
	misuse := func() {
		help(os.Stderr, flags)
		os.Exit(2)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	switch {
	case len(os.Args) == 2 && os.Args[1] == "help":
		help(os.Stdout, flags)
		return
	case len(os.Args) == 2 && os.Args[1] == "follow":
		var address string
		address, err = yetwork.ResolveService(ctx, new(local.Client), security.TagSupermarket, security.TrustedPort)
		if err == nil {
			err = yogs.Follow(ctx, address, os.Stdout)
		}
	case len(os.Args) >= 3 && os.Args[1] == "query":
		if os.Args[2] == "" || os.Args[2][0] == '-' ||
			flags.Parse(os.Args[3:]) != nil || flags.NArg() != 0 {
			misuse()
		}
		address, resolveErr := yetwork.ResolveService(ctx, new(local.Client), security.TagSupermarket, security.UntrustedPort)
		if resolveErr != nil {
			err = resolveErr
			break
		}
		err = yogs.Query(ctx, address, supermarket.LogQuery{
			Host:      *host,
			HostMatch: *hostMatch,
			Level:     *level,
			After:     *after,
			Before:    *before,
			Match:     os.Args[2],
			Limit:     *limit,
		}, os.Stdout)
	default:
		misuse()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "yogs: "+err.Error())
		os.Exit(1)
	}
}
