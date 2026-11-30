// Package archive mounts the storage groups and captures a turn's originals.
package archive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	storage "foldport/internal/archive"
	"foldport/internal/pluginrt"
	"foldport/internal/projection"
	"foldport/internal/scoped"
	"foldport/internal/workflow"
)

var Plugin = pluginrt.Plugin{ID: "archive", API: pluginrt.APIVersion, Provides: []string{scoped.Service}, Setup: setup}

func setup(h pluginrt.Host, raw json.RawMessage) error {
	var cfg struct {
		Retention   string `json:"retention"`
		PromoteLive bool   `json:"promote_live,omitempty"`
	}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	ttl, err := time.ParseDuration(cfg.Retention)
	if err != nil || ttl < 0 {
		return errors.New("set retention to a duration such as 48h or 0s for permanent storage")
	}
	if cfg.PromoteLive && ttl != 0 {
		return errors.New("promote_live requires permanent retention")
	}
	pool, err := h.Shared(scoped.Service, func() (io.Closer, error) {
		return storage.OpenGroups(h.StateDir(), h.Groups(), h.SQLiteGroups())
	})
	if err != nil {
		return err
	}
	a := &scoped.Archive{Groups: pool.(*storage.Groups), TTL: ttl, PromoteLive: cfg.PromoteLive}
	if err := h.Provide(scoped.Service, a); err != nil {
		return err
	}
	return h.Kernel(pluginrt.Kernel{
		Name: "archive.capture", Description: "Capture the original Responses items for this conversation.", WritesTurn: true,
		Run: func(ctx context.Context, c *pluginrt.Call, _ json.RawMessage, _ workflow.Inputs) (json.RawMessage, error) {
			store, err := a.Store(c)
			if err != nil {
				return nil, err
			}
			if a.PromoteLive {
				if err := store.Promote(ctx, c.Session); err != nil {
					log.Printf("archive in group %s: %v", c.Group, err)
					return nil, pluginrt.Errorf(http.StatusServiceUnavailable, "archive commit failed")
				}
			}
			if err := projection.Capture(ctx, c, store, a.TTL); err != nil {
				return nil, err
			}
			return json.RawMessage(`{}`), nil
		},
	})
}
