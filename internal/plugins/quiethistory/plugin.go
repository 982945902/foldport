// Package quiethistory opts one profile into receipt-aware history prompts.
package quiethistory

import (
	"encoding/json"

	"foldport/internal/pluginrt"
	"foldport/internal/toolresult"
)

var Plugin = pluginrt.Plugin{
	ID: "quiet_history", API: pluginrt.APIVersion,
	Provides: []string{toolresult.QuietService},
	Setup: func(h pluginrt.Host, cfg json.RawMessage) error {
		if err := pluginrt.Decode(cfg, &struct{}{}); err != nil {
			return err
		}
		return h.Provide(toolresult.QuietService, struct{}{})
	},
}
