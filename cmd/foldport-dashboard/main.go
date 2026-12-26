package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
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
	evalLog := flag.String("foldport-log", "", "optional Foldport launch log path for Eval attribution ('none' disables)")
	magpieUsage := flag.String("magpie-usage", "", "optional Magpie usage.jsonl path for Eval ROI & cache metrics ('none' disables)")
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
	d := &dashboard{state: *state, omp: *omp, routes: *routes, health: *health, evalLog: *evalLog, magpieUsage: *magpieUsage}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", http.FileServerFS(web))
	for _, name := range []string{"app.js", "style.css", "timeline.js", "timeline.css", "inspector.js", "inspector.css", "replay.js"} {
		mux.Handle("GET /"+name, http.FileServerFS(web))
	}
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, d.snapshot())
	})
	mux.HandleFunc("GET /api/sessions/{key}", d.serveDetail)
	mux.HandleFunc("GET /api/sessions/{key}/context", d.servePromptContext)
	mux.HandleFunc("GET /api/sessions/{key}/steps", d.serveSteps)
	mux.HandleFunc("GET /api/sessions/{key}/steps/{id}", d.serveSteps)
	mux.HandleFunc("GET /api/sessions/{key}/steps/{id}/replay", d.serveReplay)
	mux.HandleFunc("GET /api/eval", d.serveEval)
	mux.HandleFunc("POST /api/eval/refresh", d.serveEvalRefresh)
	mux.HandleFunc("POST /api/eval/run-l2", d.serveEvalRunL2)
	mux.HandleFunc("POST /api/eval/run-quality", d.serveEvalRunQuality)
	mux.HandleFunc("GET /api/profiles", d.serveProfiles)
	mux.HandleFunc("POST /api/profiles", d.serveProfiles)
	mux.HandleFunc("GET /api/tickets", d.serveTickets)
	mux.HandleFunc("POST /api/tickets", d.serveTickets)
	mux.HandleFunc("PATCH /api/tickets/{id}", d.serveTickets)
	server := &http.Server{
		Addr: *listen, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 12 * time.Second, WriteTimeout: 15 * time.Second,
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

var adminClient = http.Client{
	Timeout:       4 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (d *dashboard) serveProfiles(w http.ResponseWriter, r *http.Request) {
	if d.health == "" {
		http.Error(w, "proxy endpoint is disabled", http.StatusServiceUnavailable)
		return
	}
	var body io.Reader
	if r.Method == http.MethodPost {
		if r.Header.Get("Origin") != "http://"+r.Host {
			http.Error(w, "same-origin request required", http.StatusForbidden)
			return
		}
		body = http.MaxBytesReader(w, r.Body, 1024)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, d.adminURL("/_foldport/profiles", ""), body)
	if err != nil {
		http.Error(w, "invalid proxy endpoint", http.StatusServiceUnavailable)
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	}
	response, err := adminClient.Do(req)
	if err != nil {
		http.Error(w, "proxy settings unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode >= 300 && response.StatusCode < 400 {
		http.Error(w, "proxy settings unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func (d *dashboard) adminURL(path, query string) string {
	// The startup validation restricts the target to loopback HTTP.
	health, _ := url.Parse(d.health)
	return (&url.URL{Scheme: health.Scheme, Host: health.Host, Path: path, RawQuery: query}).String()
}

func (d *dashboard) serveTickets(w http.ResponseWriter, r *http.Request) {
	if d.health == "" {
		http.Error(w, "proxy endpoint is disabled", http.StatusServiceUnavailable)
		return
	}
	const endpoint = "/_foldport/tickets"
	path, query := endpoint, r.URL.RawQuery
	if len(query) > 4096 {
		http.Error(w, "ticket query is too long", http.StatusRequestURITooLong)
		return
	}
	var body io.Reader
	if r.Method != http.MethodGet {
		if r.Header.Get("Origin") != "http://"+r.Host {
			http.Error(w, "same-origin request required", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPatch {
			id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
			if err != nil || id <= 0 {
				http.Error(w, "invalid ticket ID", http.StatusBadRequest)
				return
			}
			path, query = endpoint+"/"+strconv.FormatInt(id, 10), ""
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "ticket update is too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "could not read ticket update", http.StatusBadRequest)
			return
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, d.adminURL(path, query), body)
	if err != nil {
		http.Error(w, "invalid ticket proxy request", http.StatusBadRequest)
		return
	}
	if body != nil {
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	}
	response, err := adminClient.Do(req)
	if err != nil {
		http.Error(w, "proxy tickets unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		http.Error(w, "proxy tickets unavailable", http.StatusBadGateway)
		return
	}
	contentType := "application/json"
	if response.StatusCode >= 400 {
		contentType = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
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
