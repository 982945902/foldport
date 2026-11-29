package gateway

import (
	"encoding/json"
	"errors"
	"io"
)

// Proxy mounts only the routes named in this plugin instance. Each instance can
// select its own upstream while sharing the standard streaming transport.
func Proxy(m *Mount, raw json.RawMessage) (io.Closer, error) {
	var cfg struct {
		Routes   []string `json:"routes"`
		Upstream string   `json:"upstream,omitempty"`
	}
	if err := Decode(raw, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.Routes) == 0 {
		return nil, errors.New("proxy needs at least one route")
	}
	h := m.Relay
	if cfg.Upstream != "" {
		relay, err := NewRelay(cfg.Upstream)
		if err != nil {
			return nil, err
		}
		h = relay
	}
	for _, route := range cfg.Routes {
		if err := m.Handle(route, h); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
