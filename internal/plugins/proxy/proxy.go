// Package proxy exposes the streaming upstream transport as a route endpoint.
package proxy

import (
	"encoding/json"
	"errors"
	"net/http"

	"foldport/internal/gateway"
	"foldport/internal/pluginrt"
)

var Plugin = pluginrt.Plugin{ID: "proxy", API: pluginrt.APIVersion, Setup: setup}

func setup(host pluginrt.Host, raw json.RawMessage) error {
	var cfg struct {
		Upstream string `json:"upstream,omitempty"`
	}
	if err := pluginrt.Decode(raw, &cfg); err != nil {
		return err
	}
	var override http.Handler
	if cfg.Upstream != "" {
		relay, err := gateway.NewRelay(cfg.Upstream)
		if err != nil {
			return err
		}
		override = relay
	}
	return host.Endpoint("proxy", func(route pluginrt.Route) (http.Handler, error) {
		if route.Workflow != "" {
			return nil, errors.New("bind a workflow to a protocol endpoint")
		}
		if override != nil {
			if route.Provider != "" {
				return nil, errors.New("proxy upstream cannot override a named profile provider")
			}
			return override, nil
		}
		return route.Relay, nil
	})
}
