package export

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
)

const PortableSchemaVersion = 1

type PortableEnvelope struct {
	SchemaVersion int                     `json:"schemaVersion"`
	ExportedAt    time.Time               `json:"exportedAt"`
	Sanitized     bool                    `json:"sanitized"`
	Data          domain.ThreadProjection `json:"data"`
}

type JSONOptions struct {
	Sanitize bool
	HomeDir  string
	Now      time.Time
}

func DefaultJSONFilename(proj domain.ThreadProjection) string {
	return strings.TrimSuffix(DefaultFilename(proj), ".md") + ".json"
}

func MarshalPortableJSON(proj domain.ThreadProjection, opts JSONOptions) ([]byte, error) {
	data := proj
	if opts.Sanitize {
		sanitized, err := SanitizeProjection(proj, opts.HomeDir)
		if err != nil {
			return nil, err
		}
		data = sanitized
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	env := PortableEnvelope{
		SchemaVersion: PortableSchemaVersion,
		ExportedAt:    now,
		Sanitized:     opts.Sanitize,
		Data:          data,
	}
	encoded, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}
