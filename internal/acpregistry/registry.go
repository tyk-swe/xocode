package acpregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"time"
)

const (
	DefaultIndexURL = "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json"

	maxIndexBytes = 4 << 20
	maxRedirects  = 10
	indexTimeout  = 30 * time.Second
)

type Index struct {
	Version string  `json:"version"`
	Agents  []Agent `json:"agents"`
}

func (idx Index) Agent(id string) (Agent, bool) {
	i := slices.IndexFunc(idx.Agents, func(a Agent) bool { return a.ID == id })
	if i < 0 {
		return Agent{}, false
	}
	return idx.Agents[i], true
}

type Agent struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Version      string       `json:"version"`
	Description  string       `json:"description"`
	Distribution Distribution `json:"distribution"`
}

type Distribution struct {
	Binary map[Platform]BinaryTarget `json:"binary,omitempty"`
	NPX    *PackageTarget            `json:"npx,omitempty"`
	UVX    *PackageTarget            `json:"uvx,omitempty"`
}

type BinaryTarget struct {
	Archive string            `json:"archive"`
	SHA256  string            `json:"sha256,omitempty"`
	Cmd     string            `json:"cmd"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type PackageTarget struct {
	Package string            `json:"package"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type Platform string

type Kind string

const (
	KindBinary Kind = "binary"
	KindNPX    Kind = "npx"
	KindUVX    Kind = "uvx"
)

func (a Agent) Kind(platform Platform) (Kind, bool) {
	if _, ok := a.Distribution.Binary[platform]; ok && platform != "" {
		return KindBinary, true
	}
	if a.Distribution.NPX != nil {
		return KindNPX, true
	}
	if a.Distribution.UVX != nil {
		return KindUVX, true
	}
	return "", false
}

func HostPlatform() Platform {
	return platformFor(runtime.GOOS, runtime.GOARCH, runtime.GOOS == "linux" && usesMusl(os.DirFS("/")))
}

func platformFor(goos, goarch string, musl bool) Platform {
	osName, osOK := map[string]string{"darwin": "darwin", "linux": "linux", "windows": "windows"}[goos]
	arch, archOK := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[goarch]
	if !osOK || !archOK {
		return ""
	}
	if musl {
		return Platform(osName + "-" + arch + "-musl")
	}
	return Platform(osName + "-" + arch)
}

func usesMusl(root fs.FS) bool {
	if ldd, err := fs.ReadFile(root, "usr/bin/ldd"); err == nil {
		return bytes.Contains(ldd, []byte("musl"))
	}
	loaders, _ := fs.Glob(root, "lib/ld-musl-*.so.1")
	return len(loaders) > 0
}

type Client struct {
	HTTP     *http.Client
	IndexURL string
}

func (c Client) Index(ctx context.Context) (Index, error) {
	ctx, cancel := context.WithTimeout(ctx, indexTimeout)
	defer cancel()
	resp, err := c.get(ctx, c.IndexURL)
	if err != nil {
		return Index{}, fmt.Errorf("acp registry: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes+1))
	if err != nil {
		return Index{}, fmt.Errorf("acp registry: read index: %w", err)
	}
	if len(body) > maxIndexBytes {
		return Index{}, fmt.Errorf("acp registry: index is larger than %d bytes", maxIndexBytes)
	}
	var idx Index
	if err := json.Unmarshal(body, &idx); err != nil {
		return Index{}, fmt.Errorf("acp registry: decode index: %w", err)
	}
	return idx, nil
}

func (c Client) get(ctx context.Context, rawURL string) (*http.Response, error) {
	if u, err := url.Parse(rawURL); err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("%q does not use https", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	client := *c.HTTP
	client.CheckRedirect = httpsRedirectsOnly
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%s answered %s", rawURL, resp.Status)
	}
	return resp, nil
}

func httpsRedirectsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirected to %s, which does not use https", req.URL.Redacted())
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	return nil
}
