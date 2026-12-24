package server

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/rpc"
)

type TailscaleInfo struct {
	IP      string
	DNSName string
}

type TailscaleResolver func(ctx context.Context) (TailscaleInfo, error)

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" || h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func resolveBindHost(ctx context.Context, rawHost string, tsResolver TailscaleResolver) (bindHost string, advertiseHost string, tailscaleDNS string, err error) {
	h := strings.TrimSpace(rawHost)
	switch strings.ToLower(h) {
	case "", "127.0.0.1", "localhost":
		return "127.0.0.1", "127.0.0.1", "", nil
	case "lan":
		return "0.0.0.0", firstLANIP(), "", nil
	case "tailscale":
		resolver := tsResolver
		if resolver == nil {
			resolver = defaultTailscaleResolver
		}
		info, err := resolver(ctx)
		if err != nil {
			return "", "", "", fmt.Errorf("resolve tailscale host: %w", err)
		}
		bind := cmp.Or(strings.TrimSpace(info.IP), "0.0.0.0")
		adv := cmp.Or(strings.TrimSuffix(strings.TrimSpace(info.DNSName), "."), bind)
		return bind, adv, strings.TrimSuffix(strings.TrimSpace(info.DNSName), "."), nil
	default:
		return h, h, "", nil
	}
}

func defaultTailscaleResolver(ctx context.Context) (TailscaleInfo, error) {
	path, err := exec.LookPath("tailscale")
	if err != nil {
		return TailscaleInfo{}, fmt.Errorf("tailscale binary not found in PATH: %w", err)
	}
	out, err := exec.CommandContext(ctx, path, "status", "--json").Output()
	if err != nil {
		return TailscaleInfo{}, fmt.Errorf("tailscale status --json: %w", err)
	}
	var status struct {
		Self struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return TailscaleInfo{}, fmt.Errorf("parse tailscale status: %w", err)
	}
	var ip string
	for _, candidate := range status.Self.TailscaleIPs {
		if parsed := net.ParseIP(candidate); parsed != nil && parsed.To4() != nil {
			ip = candidate
			break
		}
	}
	if ip == "" && len(status.Self.TailscaleIPs) > 0 {
		ip = status.Self.TailscaleIPs[0]
	}
	if ip == "" {
		return TailscaleInfo{}, fmt.Errorf("tailscale reported no IP addresses for this host")
	}
	return TailscaleInfo{
		IP:      ip,
		DNSName: strings.TrimSuffix(strings.TrimSpace(status.Self.DNSName), "."),
	}, nil
}

func loadOrCreateTLSConfig(ctx context.Context, home, certFile, keyFile, bindHost, advertiseHost, tailscaleDNS string) (*tls.Config, string, error) {
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, "", fmt.Errorf("load TLS keypair: %w", err)
		}
		fp, err := certificateFingerprint(cert)
		if err != nil {
			return nil, "", err
		}
		return &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}, fp, nil
	}

	tlsDir := rpc.RunPath(home, "tls")
	if err := os.MkdirAll(tlsDir, 0o700); err != nil {
		return nil, "", err
	}
	autoCert := filepath.Join(tlsDir, "server.crt")
	autoKey := filepath.Join(tlsDir, "server.key")

	if tailscaleDNS != "" {
		if tsPath, err := exec.LookPath("tailscale"); err == nil {
			if err := exec.CommandContext(ctx, tsPath, "cert", "--cert-file", autoCert, "--key-file", autoKey, tailscaleDNS).Run(); err == nil {
				if cert, loadErr := tls.LoadX509KeyPair(autoCert, autoKey); loadErr == nil {
					if fp, fpErr := certificateFingerprint(cert); fpErr == nil {
						return &tls.Config{
							MinVersion:   tls.VersionTLS12,
							Certificates: []tls.Certificate{cert},
						}, fp, nil
					}
				}
			}
		}
	}

	if cert, err := tls.LoadX509KeyPair(autoCert, autoKey); err == nil {
		if fp, fpErr := certificateFingerprint(cert); fpErr == nil {
			return &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{cert},
			}, fp, nil
		}
	}

	cert, err := generateSelfSignedCert(autoCert, autoKey, bindHost, advertiseHost, tailscaleDNS)
	if err != nil {
		return nil, "", err
	}
	fp, err := certificateFingerprint(cert)
	if err != nil {
		return nil, "", err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, fp, nil
}

func generateSelfSignedCert(certPath, keyPath, bindHost, advertiseHost, tailscaleDNS string) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "xocode-server"},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	addHostSAN := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" || h == "0.0.0.0" || h == "::" {
			return
		}
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	addHostSAN(bindHost)
	addHostSAN(advertiseHost)
	addHostSAN(tailscaleDNS)
	if hostname, err := os.Hostname(); err == nil {
		addHostSAN(hostname)
	}
	for _, ip := range localNonLoopbackIPs() {
		tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}

func certificateFingerprint(cert tls.Certificate) (string, error) {
	if len(cert.Certificate) == 0 {
		return "", fmt.Errorf("empty TLS certificate chain")
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:]), nil
}

func firstLANIP() string {
	ips := localNonLoopbackIPs()
	if len(ips) > 0 {
		return ips[0].String()
	}
	return "127.0.0.1"
}

func localNonLoopbackIPs() []net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			out = append(out, v4)
		}
	}
	return out
}
