//go:build !postgres

package core

import "github.com/pocketbase/pocketbase/tools/types"

func (m *Record) snapshotLoadedJSON() {}

func (m *Record) cloneLoadedJSON(dst *Record) {}

func (m *Record) matchesLoadedJSON(name string, raw types.JSONRaw) bool {
	return false
}
