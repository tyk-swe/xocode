package domain

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"
)

type ThreadMoveDirection int

const (
	ThreadMoveUp   ThreadMoveDirection = -1
	ThreadMoveDown ThreadMoveDirection = 1
)

type ThreadOrder struct {
	ThreadID ThreadID
	Order    int64
}

func (s ThreadShell) IsListed() bool {
	return s.DeletedAt == nil && !s.Lineage.SideChat && (IsListedThreadLineage(s.Lineage) || s.PendingRuntimeRequest != nil)
}

func (s ThreadShell) listSection() int {
	switch {
	case s.ArchivedAt != nil:
		return 3
	case s.Settled:
		return 2
	case s.Pinned:
		return 0
	default:
		return 1
	}
}

func (s ThreadShell) recency() time.Time {
	if s.Pinned && s.PinnedAt != nil {
		return *s.PinnedAt
	}
	return s.UpdatedAt
}

func SortThreadShells(shells []ThreadShell) []ThreadShell {
	return slices.SortedStableFunc(slices.Values(shells), func(a, b ThreadShell) int {
		return cmp.Or(
			cmp.Compare(a.listSection(), b.listSection()),
			cmp.Compare(a.ManualOrder, b.ManualOrder),
			b.recency().Compare(a.recency()),
			b.UpdatedAt.Compare(a.UpdatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
}

func PlanThreadMove(shells []ThreadShell, id ThreadID, direction ThreadMoveDirection) ([]ThreadOrder, error) {
	target := slices.IndexFunc(shells, func(s ThreadShell) bool { return s.ID == id && s.IsListed() })
	if target < 0 {
		return nil, fmt.Errorf("thread %s not found", id)
	}
	targetSection := shells[target].listSection()
	section := SortThreadShells(slices.DeleteFunc(slices.Clone(shells), func(s ThreadShell) bool {
		return !s.IsListed() || s.listSection() != targetSection
	}))
	from := slices.IndexFunc(section, func(s ThreadShell) bool { return s.ID == id })
	to := from + int(direction)
	if to < 0 || to >= len(section) {
		return nil, errors.New("thread cannot move any further")
	}
	at := func(i int) ThreadShell {
		switch i {
		case from:
			return section[to]
		case to:
			return section[from]
		default:
			return section[i]
		}
	}
	var orders []ThreadOrder
	for i := range section {
		if shell := at(i); shell.ManualOrder != int64(i+1) {
			orders = append(orders, ThreadOrder{ThreadID: shell.ID, Order: int64(i + 1)})
		}
	}
	return orders, nil
}
