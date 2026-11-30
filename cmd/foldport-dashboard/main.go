package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"time"
)

//go:embed web/*
var assets embed.FS

func main() {
	state := flag.String("state", ".state", "Foldport state directory")
	listen := flag.String("listen", "127.0.0.1:18645", "loopback dashboard address")
	omp := flag.String("omp-agent", "", "optional OMP agent directory for titles and open sessions")
	routes := flag.String("omp-routes", "", "optional OMP Foldport route receipt directory")
	health := flag.String("health", "http://127.0.0.1:18643/_foldport/health", "Foldport health URL (empty disables the probe)")
	flag.Parse()
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		log.Fatal("-listen must use a loopback IP address")
	}
	if *health != "" {
		u, err := url.Parse(*health)
		if err != nil || u.Scheme != "http" || u.User != nil || !loopback(u.Host) {
			log.Fatal("-health must be a loopback HTTP URL")
		}
	}
	web, err := fs.Sub(assets, "web")
	if err != nil {
		log.Fatal(err)
	}
	d := &dashboard{state: *state, omp: *omp, routes: *routes, health: *health}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", http.FileServerFS(web))
	for _, name := range []string{"app.js", "style.css"} {
		mux.Handle("GET /"+name, http.FileServerFS(web))
	}
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, d.snapshot())
	})
	mux.HandleFunc("GET /api/sessions/{key}", d.serveDetail)
	server := &http.Server{
		Addr: *listen, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 15 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !loopback(r.Host) {
				http.Error(w, "loopback host required", http.StatusForbidden)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			mux.ServeHTTP(w, r.WithContext(ctx))
		}),
	}
	log.Printf("Foldport dashboard listening on http://%s", *listen)
	log.Fatal(server.ListenAndServe())
}

func loopback(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if host == "localhost" {
		return true
	}
	return net.ParseIP(host).IsLoopback()
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("dashboard response: %v", err)
	}
}
