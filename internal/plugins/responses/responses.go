// Package responses binds a Responses request workflow to the streaming relay.
package responses

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"foldport/internal/frame"
	"foldport/internal/native"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/promptstats"
	"foldport/internal/provider"
	"foldport/internal/scoped"
)

var Plugin = pluginrt.Plugin{ID: "responses", API: pluginrt.APIVersion, Optional: []string{scoped.Service}, Setup: setup}

const metricsWriteTimeout = 2 * time.Second

type handler struct {
	route            pluginrt.Route
	contextTokens    int
	maxBodyBytes     int64
	metrics          *promptstats.Store
	prefix           *prefixTrace
	previews         bool
	maxOutboundBytes int64
	archive          *scoped.Archive
	recoveryRelay    http.Handler
	contextReplay    bool
	replaySession    string
}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	cfg := struct {
		ContextTokens    int    `json:"context_tokens"`
		MaxBodyBytes     int64  `json:"max_body_bytes"`
		PrefixSession    string `json:"prefix_trace_session"`
		Previews         bool   `json:"context_previews"`
		MaxOutboundBytes int64  `json:"max_outbound_bytes"`
		ContextReplay    bool   `json:"context_replay"`
		ReplaySession    string `json:"context_replay_session"`
	}{ContextTokens: 131072, MaxBodyBytes: 64 << 20}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	if cfg.ContextTokens <= 0 || cfg.MaxBodyBytes <= 0 {
		return errors.New("responses requires positive context_tokens and max_body_bytes")
	}
	if cfg.ReplaySession != "" && !ompwire.ValidEntryID(cfg.ReplaySession) {
		return errors.New("context_replay_session requires an OMP session ID")
	}
	if cfg.MaxOutboundBytes < 0 {
		return errors.New("responses max_outbound_bytes must be nonnegative")
	}
	archive, _ := scoped.Resolve(h)
	shared, err := h.Shared(promptstats.Resource, func() (io.Closer, error) {
		return promptstats.Open(filepath.Join(h.StateDir(), promptstats.Filename))
	})
	var metrics *promptstats.Store
	if err != nil {
		log.Printf("context metrics unavailable: %v", err)
	} else {
		metrics = shared.(*promptstats.Store)
	}
	var prefix *prefixTrace
	if cfg.PrefixSession != "" {
		if cfg.PrefixSession != "*" && !ompwire.ValidEntryID(cfg.PrefixSession) {
			return errors.New("prefix_trace_session requires an OMP session ID or *")
		}
		prefix = &prefixTrace{session: cfg.PrefixSession}
	}
	return h.Endpoint("responses", func(route pluginrt.Route) (http.Handler, error) {
		return &handler{
			route: route, contextTokens: cfg.ContextTokens, maxBodyBytes: cfg.MaxBodyBytes,
			metrics: metrics, prefix: prefix, previews: cfg.Previews, maxOutboundBytes: cfg.MaxOutboundBytes,
			archive: archive, recoveryRelay: payloadRelay(route.Relay), contextReplay: cfg.ContextReplay,
			replaySession: cfg.ReplaySession,
		}, nil
	})
}

func (h *handler) serveStateless(w http.ResponseWriter, r *http.Request) {
	parent := r.Header.Get("X-Foldport-Parent-Session")
	purpose := ompwire.SidePurpose(r.Header.Get("X-Session-Id"))
	if h.metrics == nil || !ompwire.ValidEntryID(parent) || purpose == "" {
		h.route.Relay.ServeHTTP(w, r)
		return
	}
	at := time.Now().UTC()
	ctx, completion := promptstats.WithCompletion(r.Context(), nil)
	defer func() {
		var input, cached *int64
		if completion.Successful() {
			input, cached = completion.ProviderUsage()
		}
		native.Finished(ctx, completion.Attributable(), cached)
		storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metricsWriteTimeout)
		defer cancel()
		if err := h.metrics.RecordSide(storeCtx, parent, purpose, at, input, cached); err != nil {
			log.Printf("record OMP side metrics (%s): %v", purpose, err)
		}
	}()
	h.route.Relay.ServeHTTP(w, r.WithContext(ctx))
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	stateless := r.Header.Get("X-Foldport-Stateless") == "1"
	if (stateless || h.route.Workflow == "") && !ompwire.Native(r.Header) {
		if h.maxOutboundBytes > 0 && !guardPassthrough(w, r, h.maxOutboundBytes) {
			return
		}
		if stateless {
			h.serveStateless(w, r)
		} else {
			h.route.Relay.ServeHTTP(w, r)
		}
		return
	}
	body, ok := readRequest(w, r, h.maxBodyBytes)
	if !ok {
		return
	}
	inputBytes := len(body)
	body, host, err := ompwire.StripHost(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	call := pluginrt.FromContext(ctx)
	window := h.contextTokens
	var branch ompwire.Branch
	var captureFolds bool
	var lineage string
	owned := !stateless && call != nil && host.Owns(r.Header, call.Session)
	optedIn := owned && host.OptedIn(r.Header)
	captureReplay := h.contextReplay && optedIn && ompwire.MainRequest(r.Header) && (h.replaySession == "" || h.replaySession == call.Session)
	var trace *promptstats.Trace
	var sample *prefixSample
	if h.prefix != nil && owned && (h.prefix.session == "*" || call.Session == h.prefix.session) && ompwire.MainRequest(r.Header) && host.OptedIn(r.Header) {
		sample = &prefixSample{before: fingerprint(body), request: call.RequestID}
	}
	original := body
	if h.metrics != nil && !stateless && call != nil && call.Session != "" {
		branch, captureFolds = ompwire.HandoffBranch(r.Header, call.Session)
		if owned {
			lineage = branch.Lineage
		}
		ctx, trace = promptstats.WithTrace(ctx, lineage)
	}
	var onProviderUsage func(model string, input, cached *int64, historySaved int)
	offers := false
	if !stateless && h.route.Workflow != "" {
		host.Attach(call)
		if owned {
			if n, err := strconv.ParseInt(r.Header.Get("X-Foldport-Context-Tokens"), 10, 32); err == nil && n > 0 {
				window = int(n)
			}
		}
		f := frame.Attach(call, body, window)
		if owned {
			f.Memory = ompwire.BranchMemory(r.Header, call.Session)
			if n, err := strconv.ParseInt(r.Header.Get("X-Foldport-History-Budget-Tokens"), 10, 32); err == nil && n > 0 {
				f.HistoryBudget = int(n)
			}
		}
		func() {
			defer f.Finish()
			_, err = h.route.Profile.Invoke(ctx, call, h.route.Workflow, nil, nil)
			if err != nil && ctx.Err() == nil && f.Recover != nil && f.Recover(ctx, err) {
				f.HistoryOffers = false
				f.OnProviderUsage = nil
				f.Header.Del(ompwire.CandidatesHeader)
				if trace != nil {
					trace.Reset()
				}
				err = nil
			}
		}()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			var failure *pluginrt.HTTPError
			if errors.As(err, &failure) {
				http.Error(w, failure.Error(), failure.Status)
			} else {
				log.Printf("workflow for profile %s: %v", call.Profile, err)
				http.Error(w, "context workflow failed", http.StatusInternalServerError)
			}
			return
		}
		for k, values := range f.Header {
			for _, value := range values {
				w.Header().Add(k, value)
			}
		}
		body = f.Body
		offers = f.HistoryOffers || f.StableHistoryTool
		onProviderUsage = f.OnProviderUsage
	}
	if ctx.Err() != nil {
		return
	}
	body = filterHistoryTools(body, offers)
	w.Header().Set("X-Foldport-Input-Bytes", strconv.Itoa(inputBytes))
	var storage *scoped.Archive
	if optedIn {
		storage = h.archive
	}
	if h.maxOutboundBytes > 0 && int64(len(body)) > h.maxOutboundBytes {
		out := shrinkPayload(ctx, storage, call, body, h.maxOutboundBytes)
		if out == nil {
			rejectPayload(w)
			return
		}
		body = out
		onProviderUsage = nil
	}
	var inspector *promptInspector
	if trace != nil {
		inspector = newPromptInspector(call.RequestID, h.previews, branch.Boundary, r.Header)
	}
	ompwire.StripHeaders(r.Header)
	if trace == nil {
		h.sendPayload(ctx, w, r, &body, storage, call)
		return
	}
	defer trace.Finish()
	var snapshot promptstats.Snapshot
	at := time.Now().UTC()
	var completion *promptstats.Completion
	onSuccess := func() {
		var folds []promptstats.HandoffFold
		snapshot, folds = snapshotPrompt(original, body, window, trace, captureFolds, inspector)
		snapshot.At = at
		if onProviderUsage != nil && completion.Attributable() {
			input, cached := completion.ProviderUsage()
			onProviderUsage(snapshot.Model, input, cached, snapshot.FoldTokens)
		}
		switch kind := r.Header.Get("X-Foldport-Request-Kind"); kind {
		case "main", "advisor":
			snapshot.RequestKind = kind
		}
		if captureReplay {
			snapshot.SentContext = body
		}
		if sample != nil {
			sample.sent = sample.before
			if len(original) != len(body) || len(body) != 0 && &original[0] != &body[0] {
				sample.sent = fingerprint(body)
			}
			sample.branch = branch
			sample.at = snapshot.At
		}
		if captureFolds {
			storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			source := promptstats.HandoffSource{Tip: branch.Tip, Folds: folds}
			if err := h.metrics.RecordHandoffSource(storeCtx, call.Group, call.Session, branch.Boundary, snapshot.At, source); err != nil {
				log.Printf("record OMP handoff source for request %s: %v", call.RequestID, err)
			}
		}
	}
	var model string
	wireValue{raw: body}.children('{', func(key string, value wireValue) {
		if key == "model" {
			model = value.text()
		}
	})
	ctx, completion = promptstats.WithCompletion(provider.WithRelayModel(ctx, model), onSuccess)
	if sample != nil {
		completion.OnResponseID = sample.identify
	}
	// ReverseProxy can abort when a client closes after the terminal event.
	// Preserve a completed sample even if stream cleanup panics with ErrAbortHandler.
	defer func() {
		if !completion.Successful() {
			native.Finished(ctx, false, nil)
			return
		}
		snapshot.ProviderInputTokens, snapshot.ProviderCachedTokens = completion.ProviderUsage()
		native.Finished(ctx, completion.Attributable(), snapshot.ProviderCachedTokens)
		if sample != nil && completion.Attributable() {
			h.prefix.record(call.Group, call.Session, sample, snapshot)
		}
		if !completion.Attributable() {
			snapshot.SentContext = nil
		}
		var recordedTrace *promptstats.Trace
		if completion.Attributable() {
			recordedTrace = trace
		}
		// Finish the write while the gateway still holds its session claim.
		storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), metricsWriteTimeout)
		defer cancel()
		if err := h.metrics.Record(storeCtx, call.Group, call.Session, snapshot, recordedTrace); err != nil {
			log.Printf("record context metrics for request %s: %v", call.RequestID, err)
		}
	}()
	h.sendPayload(ctx, w, r, &body, storage, call)
}

func readRequest(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	defer r.Body.Close()
	wire := http.MaxBytesReader(w, r.Body, limit)
	var input io.Reader = wire
	switch strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		reader, err := gzip.NewReader(wire)
		if err != nil {
			http.Error(w, "invalid gzip request", http.StatusBadRequest)
			return nil, false
		}
		defer reader.Close()
		input = http.MaxBytesReader(w, reader, limit)
	default:
		http.Error(w, "unsupported request content encoding", http.StatusUnsupportedMediaType)
		return nil, false
	}
	body, err := io.ReadAll(input)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "request body exceeds max_body_bytes", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid request body", http.StatusBadRequest)
		}
		return nil, false
	}
	return body, true
}
