// Package frame carries one Responses projection through an explicitly ordered workflow.
package frame

import (
	"context"
	"errors"
	"net/http"

	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
)

const SummaryStatusHeader = "X-Foldport-Summary"

type key struct{}

// Body writers run in graph order. Original is the envelope after transport sidebands are stripped.
type Frame struct {
	Original          []byte
	Body              []byte
	ContextTokens     int
	HistoryBudget     int // optional trigger window below the model context window
	OnProviderUsage   func(model string, input, cached *int64, historySaved int)
	Memory            *ompwire.Memory
	MemoryItems       map[int]ompwire.NoteKinds // exact matches against captured original input, before projection
	ToolSavings       map[int]int               // original input index -> planned token reduction, zero reserves a conditional view
	PreserveTools     bool
	EarlyOffers       bool // validated retrieval evidence on this input branch
	HistoryOffers     bool // the projection appended a structured history offer
	StableHistoryTool bool // keep the structured declaration across offer transitions
	Header            http.Header
	Recover           func(context.Context, error) bool
	cleanup           []func()
}

func Attach(call *pluginrt.Call, body []byte, tokens int) *Frame {
	f := &Frame{Original: body, Body: body, ContextTokens: tokens, Header: make(http.Header)}
	call.Set(key{}, f)
	return f
}

func From(c *pluginrt.Call) (*Frame, error) {
	f, _ := c.Get(key{}).(*Frame)
	if f == nil {
		return nil, errors.New("kernel requires a Responses turn")
	}
	return f, nil
}

func (f *Frame) OnDone(fn func()) { f.cleanup = append(f.cleanup, fn) }

// Finish releases preparation gates before the HTTP relay begins streaming.
func (f *Frame) Finish() {
	for i := len(f.cleanup) - 1; i >= 0; i-- {
		f.cleanup[i]()
	}
	f.cleanup = nil
}
