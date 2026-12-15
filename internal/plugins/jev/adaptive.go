package jev

import (
	"encoding/json"

	"foldport/internal/frame"
	firstview "foldport/internal/jev"
	"foldport/internal/ompwire"
	"foldport/internal/pluginrt"
)

const adaptiveService = "history.adaptive"

var AdaptiveHistory = pluginrt.Plugin{
	ID: "adaptive_history", API: pluginrt.APIVersion,
	Requires: []string{"archive.expand", "archive.retrieve"}, Provides: []string{adaptiveService},
	Setup: func(h pluginrt.Host, raw json.RawMessage) error {
		if err := pluginrt.Decode(raw, &struct{}{}); err != nil {
			return err
		}
		return h.Provide(adaptiveService, true)
	},
}

func adaptiveOwner(c *pluginrt.Call) bool {
	branch, ok := ompwire.HandoffBranch(c.Header, c.Session)
	return ok && branch.Lineage != "" && ompwire.MainRequest(c.Header)
}

func applyFeedback(f *frame.Frame, feedback *firstview.RetrievalFeedback) {
	f.EarlyOffers = feedback.Early
	f.Header.Set("X-Foldport-Retrieval", feedback.Reason)
	for _, index := range feedback.Protected {
		if f.MemoryItems == nil {
			f.MemoryItems = make(map[int]ompwire.NoteKinds)
		}
		f.MemoryItems[index] |= ompwire.Open
	}
}
