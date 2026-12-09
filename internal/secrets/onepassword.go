package secrets

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/proc"
)

const (
	onePasswordReadTimeout = 45 * time.Second
	onePasswordScheme      = "op://"
	onePasswordName        = `([A-Za-z0-9._-](?:[A-Za-z0-9 ._-]*[A-Za-z0-9._-])?)`
)

var onePasswordRefPattern = regexp.MustCompile(
	`^` + onePasswordScheme + onePasswordName + `/` + onePasswordName + `/(?:` + onePasswordName + `/)?` + onePasswordName + `$`,
)

type onePasswordRef struct {
	raw     string
	vault   string
	item    string
	section string
	field   string
}

func isOnePasswordRef(value string) bool {
	return strings.HasPrefix(value, onePasswordScheme)
}

func parseOnePasswordRef(raw string) (onePasswordRef, error) {
	match := onePasswordRefPattern.FindStringSubmatch(raw)
	if match == nil {
		return onePasswordRef{}, errors.New("an answer starting with op:// must be a 1Password reference like op://vault/item/field or op://vault/item/section/field")
	}
	return onePasswordRef{raw: raw, vault: match[1], item: match[2], section: match[3], field: match[4]}, nil
}

type OnePassword interface {
	read(ctx context.Context, ref onePasswordRef) (string, error)
}

func NewOnePassword(getenv func(string) string) OnePassword {
	host, token := getenv("OP_CONNECT_HOST"), getenv("OP_CONNECT_TOKEN")
	if host == "" || token == "" {
		return onePasswordCLI{binary: "op"}
	}
	return onePasswordConnect{host: host, token: token}
}

type onePasswordCLI struct {
	binary string
}

func (c onePasswordCLI) read(ctx context.Context, ref onePasswordRef) (string, error) {
	cmd := exec.CommandContext(ctx, c.binary, "--cache=false", "read", "--no-newline", ref.raw)
	proc.KillGroupOnCancel(cmd)
	var stdout bytes.Buffer
	stderr := proc.CappedBuffer{Limit: 4 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("install the 1Password CLI (op), or set OP_CONNECT_HOST and OP_CONNECT_TOKEN to use 1Password Connect")
	case err != nil:
		return "", fmt.Errorf("op read: %s", cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return stdout.String(), nil
}

type onePasswordConnect struct {
	host  string
	token string
}

type connectVault struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type connectItem struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type connectSection struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type connectField struct {
	ID      string          `json:"id"`
	Label   string          `json:"label"`
	Value   string          `json:"value"`
	Section *connectSection `json:"section"`
}

type connectFullItem struct {
	Sections []connectSection `json:"sections"`
	Fields   []connectField   `json:"fields"`
}

func (c onePasswordConnect) read(ctx context.Context, ref onePasswordRef) (string, error) {
	vaults, err := connectGet[[]connectVault](ctx, c, "vaults")
	if err != nil {
		return "", err
	}
	vault, err := pickNamed("vault", ref.vault, vaults, func(v connectVault) (string, string) { return v.ID, v.Name })
	if err != nil {
		return "", err
	}
	items, err := connectGet[[]connectItem](ctx, c, "vaults", vault.ID, "items")
	if err != nil {
		return "", err
	}
	item, err := pickNamed("item", ref.item, items, func(i connectItem) (string, string) { return i.ID, i.Title })
	if err != nil {
		return "", err
	}
	full, err := connectGet[connectFullItem](ctx, c, "vaults", vault.ID, "items", item.ID)
	if err != nil {
		return "", err
	}
	fields, err := fieldsInSection(full, ref.section)
	if err != nil {
		return "", err
	}
	field, err := pickNamed("field", ref.field, fields, func(f connectField) (string, string) { return f.ID, f.Label })
	if err != nil {
		return "", err
	}
	return field.Value, nil
}

func fieldsInSection(item connectFullItem, section string) ([]connectField, error) {
	if section == "" {
		return item.Fields, nil
	}
	found, err := pickNamed("section", section, item.Sections, func(s connectSection) (string, string) { return s.ID, s.Label })
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(item.Fields), func(f connectField) bool {
		return f.Section == nil || f.Section.ID != found.ID
	}), nil
}

func pickNamed[T any](kind, name string, candidates []T, names func(T) (id, label string)) (T, error) {
	matches := slices.DeleteFunc(slices.Clone(candidates), func(candidate T) bool {
		id, label := names(candidate)
		return !strings.EqualFold(id, name) && !strings.EqualFold(label, name)
	})
	var none T
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return none, fmt.Errorf("no %s named %q", kind, name)
	default:
		return none, fmt.Errorf("%d %ss are named %q, so use the %s's ID instead", len(matches), kind, name, kind)
	}
}

func connectGet[T any](ctx context.Context, c onePasswordConnect, path ...string) (T, error) {
	var out T
	endpoint, err := url.JoinPath(c.host, append([]string{"v1"}, path...)...)
	if err != nil {
		return out, fmt.Errorf("OP_CONNECT_HOST: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return out, fmt.Errorf("1Password Connect: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return out, fmt.Errorf("1Password Connect: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Message string `json:"message"`
		}
		if json.NewDecoder(resp.Body).Decode(&failure) != nil || failure.Message == "" {
			return out, fmt.Errorf("1Password Connect answered %s", resp.Status)
		}
		return out, fmt.Errorf("1Password Connect answered %s: %s", resp.Status, failure.Message)
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return out, fmt.Errorf("1Password Connect: %w", err)
	}
	return out, nil
}
