package promptstats

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"unicode"
)

type completionKey struct{}

// Limit usage capture per JSON body or SSE event.
const maxUsageCapture = 1 << 20

type providerUsage struct {
	InputTokens *int64 `json:"input_tokens"`
	Details     struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// Completion observes upstream bytes with a bounded capture for usage.
// A complete SSE terminal event establishes success even if the client closes
// the connection before the upstream body reaches EOF.
type Completion struct {
	stream, eof, terminal, failed bool
	line                          [192]byte
	length                        int
	event                         streamEvent
	dataLine, overflow            bool
	capture                       []byte
	usage                         providerUsage
	jsonSuccessful                bool
	onSuccess                     func()
	// OnResponseID is opt-in; ordinary calls never decode provider IDs.
	OnResponseID func(string)
}

type streamEvent uint8

const (
	noEvent streamEvent = iota
	nonterminalEvent
	successEvent
	failureEvent
)

func WithCompletion(ctx context.Context, onSuccess func()) (context.Context, *Completion) {
	c := &Completion{onSuccess: onSuccess}
	return context.WithValue(ctx, completionKey{}, c), c
}

// ObserveResponse attaches only when a measured Responses route asks for it.
func ObserveResponse(r *http.Response) {
	if r.Request == nil || r.StatusCode < 200 || r.StatusCode >= 300 || r.Body == nil || r.Body == http.NoBody {
		return
	}
	c, _ := r.Request.Context().Value(completionKey{}).(*Completion)
	if c == nil {
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	c.stream = media == "text/event-stream"
	r.Body = &observedBody{ReadCloser: r.Body, completion: c}
}

func (c *Completion) Successful() bool {
	if c.stream {
		return c.terminal && !c.failed
	}
	return c.eof
}

// Attributable requires a completed provider response. Compatible JSON relays
// can omit status, while malformed or oversized responses remain unclassified.
func (c *Completion) Attributable() bool {
	return c.Successful() && (c.stream || c.jsonSuccessful)
}

// ProviderUsage returns nil for counts that are missing or negative.
func (c *Completion) ProviderUsage() (inputTokens, cachedTokens *int64) {
	return validTokenCount(c.usage.InputTokens), validTokenCount(c.usage.Details.CachedTokens)
}

func validTokenCount(count *int64) *int64 {
	if count != nil && *count < 0 {
		return nil
	}
	return count
}

type observedBody struct {
	io.ReadCloser
	completion *Completion
}

func (r *observedBody) Read(buf []byte) (int, error) {
	n, err := r.ReadCloser.Read(buf)
	c := r.completion
	if n != 0 {
		if c.stream {
			c.consume(buf[:n])
		} else {
			c.captureBytes(buf[:n])
		}
	}
	if err == io.EOF {
		c.eof = true
		if !c.stream {
			c.readUsage()
			c.capture = nil
		}
	}
	// A client can immediately compact after reading the terminal event.
	if c.onSuccess != nil && c.Successful() {
		onSuccess := c.onSuccess
		c.onSuccess = nil
		onSuccess()
	}
	return n, err
}

func (c *Completion) consume(buf []byte) {
	for len(buf) != 0 {
		part, rest, complete := bytes.Cut(buf, []byte{'\n'})
		previous := c.length
		n := copy(c.line[previous:], part)
		c.length += n
		if previous < len(c.line) && (complete || c.length == len(c.line)) {
			c.startLine(c.line[:c.length])
		}
		if c.dataLine {
			c.captureBytes(part[n:])
		}
		if !complete {
			return
		}
		if c.length == 0 || c.length == 1 && c.line[0] == '\r' {
			c.finishEvent()
		}
		c.dataLine = false
		c.length = 0
		buf = rest
	}
}

func (c *Completion) startLine(prefix []byte) {
	line := bytes.TrimLeftFunc(prefix, unicode.IsSpace)
	if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		c.event = eventKind(bytes.TrimSpace(name))
		return
	}
	if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		if c.event == noEvent || c.event == nonterminalEvent {
			if kind := dataEvent(bytes.TrimSpace(data)); kind != noEvent {
				c.event = kind
			}
		}
		if !c.terminal && !c.failed && (c.event == noEvent || c.event == successEvent) {
			c.dataLine = true
			if len(c.capture) != 0 {
				c.captureBytes([]byte{'\n'})
			}
			c.captureBytes(data)
		}
	}
}

func (c *Completion) finishEvent() {
	if c.event == successEvent && !c.terminal && !c.failed {
		c.readUsage()
	}
	c.terminal = c.terminal || c.event == successEvent
	c.failed = c.failed || c.event == failureEvent
	c.event = noEvent
	if c.terminal || c.failed {
		c.capture = nil
	} else {
		c.capture = c.capture[:0]
	}
	c.overflow = false
}

func (c *Completion) captureBytes(part []byte) {
	if c.overflow {
		return
	}
	if len(part) > maxUsageCapture-len(c.capture) {
		c.overflow = true
		return
	}
	c.capture = append(c.capture, part...)
}

func (c *Completion) readUsage() {
	if c.overflow || len(c.capture) == 0 {
		return
	}
	if c.stream {
		var event struct {
			Response struct {
				ID    json.RawMessage `json:"id"`
				Usage providerUsage   `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal(c.capture, &event) == nil {
			c.usage = event.Response.Usage
			c.identify(event.Response.ID)
		}
		return
	}
	var response struct {
		ID     json.RawMessage `json:"id"`
		Status json.RawMessage `json:"status"`
		Error  json.RawMessage `json:"error"`
		Usage  providerUsage   `json:"usage"`
	}
	if json.Unmarshal(c.capture, &response) == nil {
		c.usage = response.Usage
		c.identify(response.ID)
		var status string
		statusOK := len(response.Status) == 0 || json.Unmarshal(response.Status, &status) == nil
		noError := len(response.Error) == 0 || bytes.Equal(response.Error, []byte("null"))
		c.jsonSuccessful = statusOK && noError && (status == "" || status == "completed") &&
			bytes.HasPrefix(bytes.TrimSpace(c.capture), []byte{'{'})
	}
}

func (c *Completion) identify(raw json.RawMessage) {
	var id string
	if c.OnResponseID != nil && len(raw) != 0 && json.Unmarshal(raw, &id) == nil {
		c.OnResponseID(id)
	}
}

// Some compatible relays omit the event line and emit type first in data.
func dataEvent(data []byte) streamEvent {
	if len(data) == 0 || data[0] != '{' {
		return noEvent
	}
	key, value, found := bytes.Cut(data[1:], []byte{':'})
	if !found || !bytes.Equal(bytes.TrimSpace(key), []byte(`"type"`)) {
		return noEvent
	}
	value = bytes.TrimSpace(value)
	if len(value) == 0 || value[0] != '"' {
		return noEvent
	}
	name, _, found := bytes.Cut(value[1:], []byte{'"'})
	if !found {
		return noEvent
	}
	return eventKind(name)
}

func eventKind(name []byte) streamEvent {
	switch string(name) {
	case "response.completed":
		return successEvent
	case "response.failed", "response.incomplete", "response.cancelled", "error":
		return failureEvent
	default:
		if bytes.HasPrefix(name, []byte("response.")) {
			return nonterminalEvent
		}
		return noEvent
	}
}
