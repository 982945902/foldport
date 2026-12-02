// Package scoped binds the storage service to the current invocation's owner and group.
package scoped

import (
	"errors"
	"net/http"
	"time"

	"foldport/internal/archive"
	"foldport/internal/pluginrt"
)

const Service = "archive.store"

type Archive struct {
	Groups      *archive.Groups
	TTL         time.Duration
	PromoteLive bool
}

func (a *Archive) Store(c *pluginrt.Call) (*archive.Store, error) {
	if c.Session == "" {
		return nil, pluginrt.Errorf(http.StatusBadRequest, "archive access requires a conversation ID")
	}
	if c.ExclusiveArchive {
		store, err := a.Groups.Exclusive(c.Group, c.Session)
		if err != nil {
			return nil, pluginrt.Errorf(http.StatusServiceUnavailable, "exclusive session archive unavailable: %v", err)
		}
		return store, nil
	}
	s, ok := a.Groups.Store(c.Group)
	if !ok {
		return nil, pluginrt.Errorf(http.StatusConflict, "storage group unavailable")
	}
	return s, nil
}

func Resolve(h pluginrt.Host) (*Archive, error) {
	a, ok := h.Service(Service).(*Archive)
	if !ok || a == nil {
		return nil, errors.New("archive.store service unavailable")
	}
	return a, nil
}
