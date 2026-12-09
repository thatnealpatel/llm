package koa

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
)

func (k *koa) retrieve(ctx context.Context, noun, path, subcommand string, args []string) error {
	query := strings.Join(args, " ")
	var req any
	switch path {
	case security.PathOeis:
		req = supermarket.OeisRequest{Subcommand: subcommand, Query: query}
	case security.PathErdos:
		req = supermarket.ErdosRequest{Subcommand: subcommand, Query: query}
	case security.PathWikipedia:
		req = supermarket.WikiRequest{Subcommand: subcommand, Query: query}
	}
	list := path == security.PathErdos && subcommand == supermarket.ErdosList
	switch {
	case list && query != "":
		return fmt.Errorf("koa %s %s takes no arguments", noun, subcommand)
	case !list && query == "":
		return fmt.Errorf("koa %s %s requires an argument", noun, subcommand)
	}
	base, err := k.base(ctx, security.TagSupermarket)
	if err != nil {
		return err
	}
	data, _, err := k.do(ctx, http.MethodPost, base+path, "*/*", req)
	if err != nil {
		return err
	}
	_, err = k.env.Stdout.Write(data)
	return err
}
