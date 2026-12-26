package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"

	"foldport/internal/archive"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
	"foldport/internal/promptstats"
	"foldport/internal/scoped"
)

const minPayloadOutput = 1024

var errRetryPayload = errors.New("retry oversized Responses request")

type payloadRetryKey struct{}

// Perform the retry decision before ReverseProxy can copy headers or stream data.
func payloadRelay(relay http.Handler) http.Handler {
	base, ok := relay.(*httputil.ReverseProxy)
	if !ok {
		return relay
	}
	proxy := *base
	proxy.ModifyResponse = func(resp *http.Response) error {
		if base.ModifyResponse != nil {
			if err := base.ModifyResponse(resp); err != nil {
				return err
			}
		}
		if resp.StatusCode == http.StatusRequestEntityTooLarge && resp.Request != nil {
			if reduce, ok := resp.Request.Context().Value(payloadRetryKey{}).(func() bool); ok && reduce() {
				return errRetryPayload
			}
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if err == errRetryPayload {
			return
		}
		if base.ErrorHandler != nil {
			base.ErrorHandler(w, r, err)
			return
		}
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	return &proxy
}

func rejectPayload(w http.ResponseWriter) {
	http.Error(w, "outbound request exceeds max_outbound_bytes", http.StatusRequestEntityTooLarge)
}

func guardPassthrough(w http.ResponseWriter, r *http.Request, limit int64) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	defer r.Body.Close()
	if r.ContentLength > limit {
		rejectPayload(w)
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			rejectPayload(w)
		} else {
			http.Error(w, "invalid request body", http.StatusBadRequest)
		}
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = nil
	w.Header().Set("X-Foldport-Forwarded-Bytes", strconv.Itoa(len(body)))
	return true
}

func (h *handler) sendPayload(ctx context.Context, w http.ResponseWriter, r *http.Request, body *[]byte, a *scoped.Archive, call *pluginrt.Call) {
	setPayload(w, r, *body)
	if a == nil || r.Method != http.MethodPost {
		h.route.Relay.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	var retry []byte
	retryCtx := context.WithValue(ctx, payloadRetryKey{}, func() bool {
		retry = shrinkPayload(ctx, a, call, *body, 0)
		return retry != nil
	})
	h.recoveryRelay.ServeHTTP(w, r.WithContext(retryCtx))
	if retry == nil || ctx.Err() != nil {
		return
	}
	*body = retry
	setPayload(w, r, retry)
	h.route.Relay.ServeHTTP(w, r.WithContext(ctx))
}

func setPayload(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("X-Foldport-Forwarded-Bytes", strconv.Itoa(len(body)))
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = nil
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	for _, k := range [...]string{"Content-Length", "Content-Encoding", "Content-MD5", "Content-Digest", "Digest"} {
		r.Header.Del(k)
	}
}

type payloadOutput struct {
	at      int
	raw     []byte
	callID  string
	ref     string
	pointer []byte
}

func payloadOutputs(body []byte) []payloadOutput {
	var outputs []payloadOutput
	var inputs, tools int
	var retrieve bool
	valid := ompwire.Children(body, '{', func(key string, start int, raw []byte) {
		switch key {
		case "tools":
			tools++
			ompwire.Children(raw, '[', func(_ string, _ int, tool []byte) {
				var decl struct{ Type, Name string }
				if json.Unmarshal(tool, &decl) == nil && decl.Type == "function" && decl.Name == "foldport_retrieve" {
					retrieve = true
				}
			})
		case "input":
			inputs++
			ompwire.Children(raw, '[', func(_ string, at int, item []byte) {
				if len(item) < minPayloadOutput {
					return
				}
				var kind string
				var types, ids, count int
				var output payloadOutput
				ompwire.Children(item, '{', func(key string, offset int, field []byte) {
					switch key {
					case "type":
						types++
						_ = json.Unmarshal(field, &kind)
					case "call_id":
						ids++
						_ = json.Unmarshal(field, &output.callID)
					case "output":
						count++
						output.at, output.raw = start+at+offset, field
					}
				})
				if types == 1 && ids == 1 && output.callID != "" && count == 1 && len(output.raw) >= minPayloadOutput && (output.raw[0] == '"' || output.raw[0] == '[') &&
					(kind == "function_call_output" || kind == "custom_tool_call_output") {
					outputs = append(outputs, output)
				}
			})
		}
	})
	if !valid || !retrieve || tools != 1 || inputs != 1 {
		return nil
	}
	return outputs
}

// limit == 0 selects every eligible output for the single upstream retry.
func shrinkPayload(ctx context.Context, a *scoped.Archive, call *pluginrt.Call, body []byte, limit int64) []byte {
	if a == nil || call == nil || ctx.Err() != nil {
		return nil
	}
	bodyJSON := bytes.TrimLeft(body, " \t\n\r")
	offset := len(body) - len(bodyJSON)
	outputs := payloadOutputs(bodyJSON)
	if len(outputs) == 0 {
		return nil
	}
	store, err := a.Store(call)
	if err != nil {
		return nil
	}
	slices.SortStableFunc(outputs, func(a, b payloadOutput) int { return len(b.raw) - len(a.raw) })
	receipt := func(ref string) []byte {
		data, _ := json.Marshal(archive.ToolExcerpt(ref, "foldport_retrieve", ""))
		return data
	}
	pointerBytes := len(receipt("fp_0000000000000000000000"))
	size := len(body)
	var selected []payloadOutput
	var entries []archive.Original
	for _, output := range outputs {
		kind := "tool_parts"
		var text string
		if output.raw[0] == '"' {
			kind = "tool"
			if json.Unmarshal(output.raw, &text) != nil || archive.IncompleteToolOutput(text) {
				continue
			}
		} else {
			text = string(output.raw)
			if archive.ArchivedToolIncomplete(kind, text) {
				continue
			}
		}
		entries = append(entries, archive.Original{Kind: kind, Text: text})
		selected = append(selected, output)
		size -= len(output.raw) - pointerBytes
		if limit > 0 && int64(size) <= limit {
			break
		}
	}
	if len(selected) == 0 || limit > 0 && int64(size) > limit {
		return nil
	}
	refs, err := store.PutBatch(ctx, call.Session, entries, a.TTL)
	if err != nil {
		log.Printf("archive oversized tool outputs for request %s: %v", call.RequestID, err)
		return nil
	}
	for i := range selected {
		selected[i].ref = refs[i]
		selected[i].pointer = receipt(refs[i])
	}
	slices.SortFunc(selected, func(a, b payloadOutput) int { return a.at - b.at })
	out := make([]byte, 0, size)
	previous := 0
	for _, output := range selected {
		at := output.at + offset
		out = append(out, body[previous:at]...)
		out = append(out, output.pointer...)
		previous = at + len(output.raw)
	}
	out = append(out, body[previous:]...)
	if limit > 0 && int64(len(out)) > limit {
		return nil
	}
	store.RememberArchiveRefs(ctx, call.Session, refs)
	if trace := promptstats.From(ctx); trace != nil {
		for _, output := range selected {
			trace.RecordPointer(output.callID, "output", output.ref, output.raw, output.pointer)
		}
	}
	return out
}
