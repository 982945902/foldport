//go:build !agent_telemetry

// Package native provides optional shadow telemetry for the serving generation.
package native

import (
	"context"
	"time"
)

type Client struct{}

func New([]byte) Client { return Client{} }
func (Client) Close()   {}
func (Client) Request(ctx context.Context, _, _, _ string) context.Context {
	return ctx
}
func Background(_, child context.Context) context.Context { return child }

func Offers(context.Context, int)                                         {}
func Applied(context.Context, int, string)                                {}
func Provider(context.Context, string, string, string, string, time.Duration) {}
func Relay(context.Context, string, int)                                  {}
func Finished(context.Context, bool, *int64)                               {}
