package store

import (
	"context"
	"fmt"

	"github.com/tyk-swe/xocode/internal/domain"
)

type FavoriteModelStore struct {
	exec dbExecutor
}

func (s *FavoriteModelStore) List(ctx context.Context) ([]domain.ModelRef, error) {
	return queryRows(ctx, s.exec, "favorite models list", func(r rowScanner) (domain.ModelRef, error) {
		var ref domain.ModelRef
		err := r.Scan(&ref.InstanceID, &ref.Model)
		return ref, err
	}, "SELECT instance_id, model_id FROM favorite_models ORDER BY instance_id, model_id")
}

func (s *FavoriteModelStore) Set(ctx context.Context, ref domain.ModelRef, favorite bool) error {
	if ref.InstanceID == "" || ref.Model == "" {
		return fmt.Errorf("favorite models set: empty provider or model")
	}
	exec := func(query string, args ...any) error {
		if _, err := s.exec.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("favorite models set (%s/%s): %w", ref.InstanceID, ref.Model, err)
		}
		return nil
	}
	if !favorite {
		return exec("DELETE FROM favorite_models WHERE instance_id = ? AND model_id = ?", string(ref.InstanceID), ref.Model)
	}
	return exec("INSERT INTO favorite_models (instance_id, model_id) VALUES (?, ?) ON CONFLICT DO NOTHING", string(ref.InstanceID), ref.Model)
}
