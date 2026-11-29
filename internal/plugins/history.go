package plugins

import (
	"encoding/json"
	"errors"
	"io"

	"foldport/internal/gateway"
	"foldport/internal/history"
)

func mountHistory(m *gateway.Mount, raw json.RawMessage) (io.Closer, error) {
	p := history.DefaultPolicy()
	if err := gateway.Decode(raw, &p); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	m.OnReady(func() error {
		if m.Lookup(archiveKey) == nil {
			return errors.New("history requires the archive plugin")
		}
		return nil
	})
	return nil, m.Provide("history", &p)
}
