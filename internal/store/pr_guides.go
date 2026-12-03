package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type PRGuideRecord struct {
	Host       string                            `json:"host"`
	Repository string                            `json:"repository"`
	Number     int                               `json:"number"`
	HeadSHA    string                            `json:"headSha"`
	Guide      *domain.PullRequestReviewGuide    `json:"guide,omitempty"`
	Run        *domain.PullRequestReviewGuideRun `json:"run,omitempty"`
	UpdatedAt  time.Time                         `json:"updatedAt"`
}

type PRGuideStore struct {
	exec dbExecutor
}

func (s *PRGuideStore) Upsert(ctx context.Context, rec PRGuideRecord) error {
	var guideRaw, runRaw sql.NullString
	if rec.Guide != nil {
		b, err := json.Marshal(rec.Guide)
		if err != nil {
			return fmt.Errorf("pr guide store marshal guide: %w", err)
		}
		guideRaw = sql.NullString{String: string(b), Valid: true}
	}
	if rec.Run != nil {
		b, err := json.Marshal(rec.Run)
		if err != nil {
			return fmt.Errorf("pr guide store marshal run: %w", err)
		}
		runRaw = sql.NullString{String: string(b), Valid: true}
	}
	updated := nowOrUTC(rec.UpdatedAt)
	_, err := s.exec.ExecContext(
		ctx,
		`INSERT INTO pr_review_guides (host, repository, number, head_sha, guide_json, run_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(host, repository, number) DO UPDATE SET
			head_sha = excluded.head_sha,
			guide_json = COALESCE(excluded.guide_json, pr_review_guides.guide_json),
			run_json = excluded.run_json,
			updated_at = excluded.updated_at`,
		rec.Host, rec.Repository, rec.Number, rec.HeadSHA, guideRaw, runRaw, formatTime(updated),
	)
	if err != nil {
		return fmt.Errorf("pr guide store upsert (%s/%s#%d): %w", rec.Host, rec.Repository, rec.Number, err)
	}
	return nil
}

func (s *PRGuideStore) Get(ctx context.Context, host, repository string, number int) (PRGuideRecord, bool, error) {
	return queryOne(
		ctx, s.exec, fmt.Sprintf("pr guide store get (%s/%s#%d)", host, repository, number),
		func(r rowScanner) (PRGuideRecord, error) {
			var (
				rec        PRGuideRecord
				guideRaw   sql.NullString
				runRaw     sql.NullString
				updatedRaw string
			)
			if err := r.Scan(&rec.Host, &rec.Repository, &rec.Number, &rec.HeadSHA, &guideRaw, &runRaw, &updatedRaw); err != nil {
				return PRGuideRecord{}, err
			}
			if guideRaw.Valid && guideRaw.String != "" {
				var g domain.PullRequestReviewGuide
				if err := json.Unmarshal([]byte(guideRaw.String), &g); err != nil {
					return PRGuideRecord{}, err
				}
				rec.Guide = &g
			}
			if runRaw.Valid && runRaw.String != "" {
				var run domain.PullRequestReviewGuideRun
				if err := json.Unmarshal([]byte(runRaw.String), &run); err != nil {
					return PRGuideRecord{}, err
				}
				rec.Run = &run
			}
			if ts, err := parseTime(updatedRaw); err == nil {
				rec.UpdatedAt = ts
			}
			return rec, nil
		},
		`SELECT host, repository, number, head_sha, guide_json, run_json, updated_at
		FROM pr_review_guides WHERE host = ? AND repository = ? AND number = ?`,
		host, repository, number,
	)
}
