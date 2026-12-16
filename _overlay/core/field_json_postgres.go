//go:build postgres

package core

import (
	"crypto/sha256"
	"maps"

	"github.com/pocketbase/pocketbase/tools/types"
)

// snapshotLoadedJSON hashes database-loaded JSON fields whose rendered jsonb
// text exceeds MaxSize, so untouched values still save while in-place slice
// mutations cannot bypass the size check.
func (m *Record) snapshotLoadedJSON() {
	m.loadedJSONDigests = nil
	if m.collection == nil {
		return
	}
	for _, field := range m.collection.Fields {
		jf, ok := field.(*JSONField)
		if !ok {
			continue
		}
		raw, ok := m.originalData[jf.Name].(types.JSONRaw)
		if !ok || int64(len(raw)) <= jf.CalculateMaxBodySize() {
			continue
		}
		if m.loadedJSONDigests == nil {
			m.loadedJSONDigests = make(map[string][32]byte, 1)
		}
		m.loadedJSONDigests[jf.Name] = sha256.Sum256(raw)
	}
}

func (m *Record) cloneLoadedJSON(dst *Record) {
	if len(m.loadedJSONDigests) > 0 {
		dst.loadedJSONDigests = maps.Clone(m.loadedJSONDigests)
	}
}

func (m *Record) matchesLoadedJSON(name string, raw types.JSONRaw) bool {
	if m.IsNew() || len(m.loadedJSONDigests) == 0 {
		return false
	}
	want, ok := m.loadedJSONDigests[name]
	if !ok {
		return false
	}
	return sha256.Sum256(raw) == want
}
