package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/adaptor"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/http1"
	"github.com/cloudwego/hertz/pkg/protocol/http1/factory"
	"github.com/cloudwego/hertz/pkg/protocol/suite"
)

const shutdownTimeout = 20 * time.Second

type httpFrontend interface {
	Run() error
	Shutdown(context.Context) error
	Close() error
}

type netHTTPServer struct {
	*http.Server
	listener net.Listener
}

func (s netHTTPServer) Run() error { return s.Serve(s.listener) }

func newHTTPServer(name string, ln net.Listener, handler http.Handler, requests context.Context) (httpFrontend, error) {
	std := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return requests },
	}
	switch name {
	case "net/http":
		return netHTTPServer{std, ln}, nil
	case "hertz":
		// ReverseProxy uses ServerContextKey to abort a truncated upstream stream.
		base := context.WithValue(requests, http.ServerContextKey, std)
		h := server.New(
			server.WithListener(ln),
			server.WithSenseClientDisconnection(true),
			server.WithOnAccept(func(net.Conn) context.Context { return base }),
			server.WithOnConnect(func(ctx context.Context, conn network.Conn) context.Context {
				// Netpoll stops accepting at shutdown but leaves busy connections
				// open at the deadline. Release a handler blocked in Flush as well.
				context.AfterFunc(ctx, func() {
					if requests.Err() != nil {
						_ = conn.Close()
					}
				})
				return ctx
			}),
			server.WithExitWaitTime(shutdownTimeout),
		)
		if h.GetTransporterName() != "netpoll" {
			return nil, fmt.Errorf("the hertz backend needs netpoll for client cancellation (active transport %q)", h.GetTransporterName())
		}
		opts := h.GetOptions()
		protocolFactory := factory.NewServerFactory(&http1.Option{
			StreamRequestBody:            true,
			DisablePreParseMultipartForm: true,
			NoDefaultServerHeader:        true,
			// In streaming mode this sets the pre-read threshold. The plugin
			// applies its own body limit while reading the request.
			MaxRequestBodySize: opts.MaxRequestBodySize,
			MaxHeaderBytes:     http.DefaultMaxHeaderBytes,
			ReadTimeout:        opts.ReadTimeout,
			IdleTimeout:        opts.IdleTimeout,
		})
		h.AddProtocol(suite.HTTP1, gatewayHTTP1{protocolFactory, adaptor.HertzHandler(handler)})
		return h, nil
	default:
		return nil, fmt.Errorf("unknown -http-server %q (choose net/http or hertz)", name)
	}
}

// Dispatch all methods and paths to the generation-pinned Go ServeMux. Hertz's
// NoRoute handler otherwise owns 404 bodies, even after an upstream wrote one.
type gatewayHTTP1 struct {
	suite.ServerFactory
	handle app.HandlerFunc
}

func (f gatewayHTTP1) New(core suite.Core) (protocol.Server, error) {
	return f.ServerFactory.New(gatewayDispatch{core, f.handle})
}

type gatewayDispatch struct {
	suite.Core
	handle app.HandlerFunc
}

func (d gatewayDispatch) ServeHTTP(ctx context.Context, c *app.RequestContext) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			// Closing before Hertz finalizes the response preserves a broken SSE stream on the wire.
			_ = c.GetConn().Close()
			if p != http.ErrAbortHandler {
				log.Printf("HTTP handler panic: %v\n%s", p, debug.Stack())
			}
		}
	}()
	if c.Request.Header.IsHTTP11() && len(c.Request.Host()) == 0 && string(c.Method()) != http.MethodConnect {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	c.Request.URI().DisablePathNormalizing = true
	d.handle(ctx, c)
}
