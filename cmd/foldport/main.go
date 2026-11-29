package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"foldport/internal/gateway"
	"foldport/internal/plugins"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	config := flag.String("config", "foldport.json", "path to the configuration file")
	state := flag.String("state", ".state", "session and storage group directory")
	listen := flag.String("listen", "127.0.0.1:18643", "local listen address")
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	gatewayServer, err := gateway.Open(*config, *state, plugins.Registry())
	if err != nil {
		return err
	}
	defer gatewayServer.Close()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	srv := &http.Server{Handler: gatewayServer, ReadHeaderTimeout: 10 * time.Second}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	log.Printf("Foldport listening on %s", ln.Addr())
	for {
		select {
		case err := <-done:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				if err := gatewayServer.Reload(); err != nil {
					log.Printf("reload rejected: %v", err)
				} else {
					log.Print("configuration reloaded")
				}
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := srv.Shutdown(ctx)
			cancel()
			if err != nil {
				srv.Close()
				return fmt.Errorf("shutdown: %w", err)
			}
			return nil
		}
	}
}
