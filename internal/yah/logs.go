package yah

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yogs"
	"tailscale.com/client/local"
)

func logQueryFlags(q *supermarket.LogQuery) *flag.FlagSet {
	flags := flag.NewFlagSet("logs query", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&q.Host, "host", "", "exact host to match")
	flags.StringVar(&q.HostMatch, "hostmatch", "", "Go regexp matched against host")
	flags.StringVar(&q.Level, "level", "", "minimum level: DEBUG, INFO, WARN, or ERROR")
	flags.Int64Var(&q.After, "after", 0, "inclusive lower source-time bound in Unix milliseconds")
	flags.Int64Var(&q.Before, "before", 0, "inclusive upper source-time bound in Unix milliseconds")
	flags.IntVar(&q.Limit, "limit", 0, "maximum results (default 100, maximum 500)")
	return flags
}

func parseLogQuery(args []string) (supermarket.LogQuery, error) {
	var q supermarket.LogQuery
	if len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return q, errors.New("usage: yah logs query <regexp> [query flags]")
	}
	q.Match = args[0]
	flags := logQueryFlags(&q)
	if err := flags.Parse(args[1:]); err != nil {
		return q, err
	}
	if flags.NArg() != 0 {
		return q, fmt.Errorf("logs query: unexpected operand %q", flags.Arg(0))
	}
	return q, nil
}

func runLogs(ctx context.Context, args []string, w io.Writer) error {
	switch {
	case len(args) == 0:
		return commandHelp(w, "logs", false)
	case len(args) == 1 && args[0] == "follow":
		addr, err := yetwork.ResolveService(ctx, new(local.Client), security.TagSupermarket, security.TrustedPort)
		if err != nil {
			return err
		}
		return yogs.Follow(ctx, addr, w)
	case args[0] == "query":
		q, err := parseLogQuery(args[1:])
		if err != nil {
			return err
		}
		addr, err := yetwork.ResolveService(ctx, new(local.Client), security.TagSupermarket, security.UntrustedPort)
		if err != nil {
			return err
		}
		return yogs.Query(ctx, addr, q, w)
	default:
		return errors.New("run 'yah help logs' for details")
	}
}
