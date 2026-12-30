package server

import (
	"context"
	"io"
	"net/http"

	"specter.dev/specter/internal/secret"
)

func setSecret(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	k.Kind = "Secret"
	value, err := io.ReadAll(http.MaxBytesReader(nil, c.Body, secret.MaxSize))
	if err != nil {
		return nil, invalid("the value could not be read, or is over 64 KiB")
	}
	return struct{}{}, c.control.SetSecret(ctx, c.by, k, c.PathValue("key"), value, c.URL.Query().Get("allowShort") == "true")
}

func checkSecret(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	k.Kind = "Secret"
	all, err := c.control.CheckSecret(ctx, k)
	return listOf(all), err
}
