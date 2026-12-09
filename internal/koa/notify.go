package koa

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"patel.codes/llm/internal/security"
)

func (k *koa) notify(ctx context.Context, args []string) error {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" || !utf8.ValidString(args[0]) {
		return errors.New("usage: koa notify MARKDOWN (one nonblank UTF-8 argument)")
	}
	base, err := k.base(ctx, security.TagProxy)
	if err != nil {
		return err
	}
	payload := map[string]string{"text": args[0]}
	if session := os.Getenv("YAH_SESSION"); session != "" {
		payload["session"] = session
	}
	_, _, err = k.do(ctx, http.MethodPost, base+"/notify", "application/json", payload)
	return err
}
