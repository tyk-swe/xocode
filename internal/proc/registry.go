package proc

import (
	"maps"
	"sync"
)

type ProcessCategory string

const (
	CategoryServerChild  ProcessCategory = "server-child"
	CategoryProviderRoot ProcessCategory = "provider-root"
	CategoryTerminalRoot ProcessCategory = "terminal-root"
)

func (c ProcessCategory) Signalable() bool {
	switch c {
	case CategoryServerChild, CategoryProviderRoot, CategoryTerminalRoot:
		return true
	default:
		return false
	}
}

var (
	categoryMu  sync.RWMutex
	categoryMap = make(map[int]ProcessCategory)
)

func RegisterCategory(pid int, category ProcessCategory) {
	if pid <= 0 || category == "" {
		return
	}
	categoryMu.Lock()
	categoryMap[pid] = category
	categoryMu.Unlock()
}

func UnregisterCategory(pid int) {
	if pid <= 0 {
		return
	}
	categoryMu.Lock()
	delete(categoryMap, pid)
	categoryMu.Unlock()
}

func SnapshotCategories() map[int]ProcessCategory {
	categoryMu.RLock()
	defer categoryMu.RUnlock()
	if len(categoryMap) == 0 {
		return nil
	}
	return maps.Clone(categoryMap)
}
