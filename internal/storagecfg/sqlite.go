// Package storagecfg defines storage options shared by the gateway and archive plugin.
package storagecfg

import "errors"

// SQLite configures each connection in one archive group's pool.
type SQLite struct {
	Synchronous string `json:"synchronous,omitempty"`
	CacheKiB    int    `json:"cache_kib,omitempty"`
}

func (s SQLite) Validate() error {
	switch s.Synchronous {
	case "", "FULL", "NORMAL":
	default:
		return errors.New("synchronous must be FULL or NORMAL")
	}
	if s.CacheKiB < 0 || s.CacheKiB > 1<<31-1 {
		return errors.New("cache_kib must be zero or a positive signed 32-bit value")
	}
	return nil
}
