package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

type PeerLinkStore struct {
	exec dbExecutor
}

const peerLinkColumns = `name, environment_id, label, transport, ssh_target, remote_home, binary_url,
	candidate_urls_json, active_url, granted_scope, token_secret_ref, remote_token_id,
	tls_fingerprint, insecure_skip_verify, status, last_probed_at, last_error, linked_at, updated_at`

func (s *PeerLinkStore) Upsert(ctx context.Context, link domain.PeerLink) error {
	name := strings.TrimSpace(link.Name)
	if name == "" {
		return fmt.Errorf("peer link store upsert: name is required")
	}
	transport := link.EffectiveTransport()
	sshTarget := strings.TrimSpace(link.SSHTarget)
	if transport == domain.PeerLinkTransportSSH {
		if sshTarget == "" {
			return fmt.Errorf("peer link store upsert: ssh_target is required for ssh transport")
		}
	} else {
		if strings.TrimSpace(string(link.TokenSecretRef)) == "" {
			return fmt.Errorf("peer link store upsert: token_secret_ref is required")
		}
		if len(link.CandidateURLs) == 0 {
			return fmt.Errorf("peer link store upsert: at least one candidate URL is required")
		}
	}
	candidateURLs := link.CandidateURLs
	if candidateURLs == nil {
		candidateURLs = []string{}
	}
	urlsJSON, err := json.Marshal(candidateURLs)
	if err != nil {
		return fmt.Errorf("peer link store upsert: marshal candidate urls: %w", err)
	}
	linkedAt := nowOrUTC(link.LinkedAt)
	updatedAt := nowOrUTC(link.UpdatedAt)
	status := link.Status
	if status == "" {
		status = domain.PeerLinkStatusUnverified
	}
	_, err = s.exec.ExecContext(
		ctx,
		`INSERT INTO peer_links (
			name, environment_id, label, transport, ssh_target, remote_home, binary_url,
			candidate_urls_json, active_url, granted_scope, token_secret_ref, remote_token_id,
			tls_fingerprint, insecure_skip_verify, status, last_probed_at, last_error, linked_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			environment_id = excluded.environment_id,
			label = excluded.label,
			transport = excluded.transport,
			ssh_target = excluded.ssh_target,
			remote_home = excluded.remote_home,
			binary_url = excluded.binary_url,
			candidate_urls_json = excluded.candidate_urls_json,
			active_url = excluded.active_url,
			granted_scope = excluded.granted_scope,
			token_secret_ref = excluded.token_secret_ref,
			remote_token_id = excluded.remote_token_id,
			tls_fingerprint = excluded.tls_fingerprint,
			insecure_skip_verify = excluded.insecure_skip_verify,
			status = excluded.status,
			last_probed_at = excluded.last_probed_at,
			last_error = excluded.last_error,
			updated_at = excluded.updated_at`,
		name,
		strings.TrimSpace(string(link.EnvironmentID)),
		strings.TrimSpace(link.Label),
		string(transport),
		sshTarget,
		strings.TrimSpace(link.RemoteHome),
		strings.TrimSpace(link.BinaryURL),
		string(urlsJSON),
		strings.TrimSpace(link.ActiveURL),
		strings.TrimSpace(link.GrantedScope),
		strings.TrimSpace(string(link.TokenSecretRef)),
		strings.TrimSpace(link.RemoteTokenID),
		strings.TrimSpace(link.TLSFingerprint),
		boolToInt(link.InsecureSkipVerify),
		string(status),
		formatNullTime(link.LastProbedAt),
		link.LastError,
		formatTime(linkedAt),
		formatTime(updatedAt),
	)
	if err != nil {
		return fmt.Errorf("peer link store upsert: %w", err)
	}
	return nil
}

func (s *PeerLinkStore) GetByName(ctx context.Context, name string) (domain.PeerLink, bool, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return domain.PeerLink{}, false, nil
	}
	return queryOne(
		ctx, s.exec, "peer link store get by name",
		scanPeerLink,
		`SELECT `+peerLinkColumns+` FROM peer_links WHERE name = ?`,
		trimmed,
	)
}

func (s *PeerLinkStore) GetByEnvironmentID(ctx context.Context, envID domain.EnvironmentID) (domain.PeerLink, bool, error) {
	trimmed := strings.TrimSpace(string(envID))
	if trimmed == "" {
		return domain.PeerLink{}, false, nil
	}
	return queryOne(
		ctx, s.exec, "peer link store get by environment_id",
		scanPeerLink,
		`SELECT `+peerLinkColumns+` FROM peer_links WHERE environment_id = ?`,
		trimmed,
	)
}

func (s *PeerLinkStore) Resolve(ctx context.Context, identifier string) (domain.PeerLink, bool, error) {
	trimmed := strings.TrimSpace(identifier)
	if trimmed == "" {
		return domain.PeerLink{}, false, nil
	}
	return queryOne(
		ctx, s.exec, "peer link store resolve",
		scanPeerLink,
		`SELECT `+peerLinkColumns+` FROM peer_links WHERE environment_id = ? OR name = ? LIMIT 1`,
		trimmed, trimmed,
	)
}

func (s *PeerLinkStore) List(ctx context.Context) ([]domain.PeerLink, error) {
	return queryRows(
		ctx, s.exec, "peer link store list",
		scanPeerLink,
		`SELECT `+peerLinkColumns+` FROM peer_links ORDER BY name ASC`,
	)
}

func (s *PeerLinkStore) UpdateProbeState(
	ctx context.Context,
	name string,
	envID domain.EnvironmentID,
	label string,
	activeURL string,
	grantedScope string,
	remoteTokenID string,
	status domain.PeerLinkStatus,
	probedAt time.Time,
	lastErr string,
) error {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return fmt.Errorf("peer link store update probe state: name is required")
	}
	now := nowOrUTC(probedAt)
	_, err := s.exec.ExecContext(
		ctx,
		`UPDATE peer_links SET
			environment_id = CASE WHEN ? != '' THEN ? ELSE environment_id END,
			label = CASE WHEN ? != '' THEN ? ELSE label END,
			active_url = CASE WHEN ? != '' THEN ? ELSE active_url END,
			granted_scope = CASE WHEN ? != '' THEN ? ELSE granted_scope END,
			remote_token_id = CASE WHEN ? != '' THEN ? ELSE remote_token_id END,
			status = ?,
			last_probed_at = ?,
			last_error = ?,
			updated_at = ?
		WHERE name = ?`,
		strings.TrimSpace(string(envID)), strings.TrimSpace(string(envID)),
		strings.TrimSpace(label), strings.TrimSpace(label),
		strings.TrimSpace(activeURL), strings.TrimSpace(activeURL),
		strings.TrimSpace(grantedScope), strings.TrimSpace(grantedScope),
		strings.TrimSpace(remoteTokenID), strings.TrimSpace(remoteTokenID),
		string(status),
		formatTime(now),
		lastErr,
		formatTime(now),
		trimmedName,
	)
	if err != nil {
		return fmt.Errorf("peer link store update probe state: %w", err)
	}
	return nil
}

func (s *PeerLinkStore) Delete(ctx context.Context, identifier string) (domain.PeerLink, bool, error) {
	existing, found, err := s.Resolve(ctx, identifier)
	if err != nil || !found {
		return domain.PeerLink{}, found, err
	}
	if _, err := s.exec.ExecContext(ctx, `DELETE FROM peer_links WHERE name = ?`, existing.Name); err != nil {
		return domain.PeerLink{}, false, fmt.Errorf("peer link store delete: %w", err)
	}
	return existing, true, nil
}

func scanPeerLink(r rowScanner) (domain.PeerLink, error) {
	var (
		link          domain.PeerLink
		envID         string
		transport     string
		urlsJSON      string
		secretRef     string
		insecureInt   int
		status        string
		lastProbedRaw sql.NullString
		linkedAtRaw   string
		updatedAtRaw  string
	)
	if err := r.Scan(
		&link.Name,
		&envID,
		&link.Label,
		&transport,
		&link.SSHTarget,
		&link.RemoteHome,
		&link.BinaryURL,
		&urlsJSON,
		&link.ActiveURL,
		&link.GrantedScope,
		&secretRef,
		&link.RemoteTokenID,
		&link.TLSFingerprint,
		&insecureInt,
		&status,
		&lastProbedRaw,
		&link.LastError,
		&linkedAtRaw,
		&updatedAtRaw,
	); err != nil {
		return domain.PeerLink{}, err
	}
	link.EnvironmentID = domain.EnvironmentID(envID)
	link.Transport = domain.PeerLinkTransport(transport)
	link.Transport = link.EffectiveTransport()
	link.TokenSecretRef = domain.SecretRef(secretRef)
	link.InsecureSkipVerify = insecureInt != 0
	link.Status = domain.PeerLinkStatus(status)
	if strings.TrimSpace(urlsJSON) != "" {
		if err := json.Unmarshal([]byte(urlsJSON), &link.CandidateURLs); err != nil {
			return domain.PeerLink{}, fmt.Errorf("decode candidate_urls_json: %w", err)
		}
	}
	if lastProbed, err := parseNullTime(lastProbedRaw); err != nil {
		return domain.PeerLink{}, err
	} else {
		link.LastProbedAt = lastProbed
	}
	var err error
	if link.LinkedAt, err = parseTime(linkedAtRaw); err != nil {
		return domain.PeerLink{}, err
	}
	if link.UpdatedAt, err = parseTime(updatedAtRaw); err != nil {
		return domain.PeerLink{}, err
	}
	return link, nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
