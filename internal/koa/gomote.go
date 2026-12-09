package koa

import (
	"context"
	"errors"
	"net/http"

	"patel.codes/llm/internal/security"
)

func (k *koa) gomote(ctx context.Context, verb string, args []string) error {
	if verb == "create" && (len(args) != 1 || !security.ValidGomoteName(args[0])) {
		return errors.New("usage: koa gomote create BUILDER")
	}
	if verb == "builders" && len(args) != 0 {
		return errors.New("usage: koa gomote builders")
	}
	base, err := k.base(ctx, security.TagProxy)
	if err != nil {
		return err
	}
	method, path := http.MethodGet, security.PathGomoteBuilders
	var body any
	if verb == "create" {
		method, path = http.MethodPost, security.PathGomoteCreate
		body = map[string]string{"builder": args[0]}
	}
	data, _, err := k.do(ctx, method, base+path, "text/plain", body)
	if err != nil {
		return err
	}
	_, err = k.env.Stdout.Write(data)
	return err
}
