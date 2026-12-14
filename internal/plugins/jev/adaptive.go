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
	kinds := c.Header.Values("X-Foldport-Request-Kind")
	branch, ok := ompwire.HandoffBranch(c.Header, c.Session)
	return ok && branch.Lineage != "" && len(kinds) == 1 && kinds[0] == "main" &&
		len(c.Header.Values("X-Foldport-Stateless")) == 0 && len(c.Header.Values("X-Foldport-Parent-Session")) == 0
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
