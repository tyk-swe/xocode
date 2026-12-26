package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func newPairCmd(st *rootState) *cobra.Command {
	var (
		scopeFlag string
		labelFlag string
		ttlFlag   time.Duration
		urlFlag   string
	)
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Create and manage scoped pairing tokens for remote clients",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				created, err := a.CreatePairingToken(ctx, app.CreatePairingTokenInput{
					Scope: scopeFlag,
					Label: labelFlag,
					TTL:   ttlFlag,
				})
				if err != nil {
					return err
				}
				ep := a.Endpoint()
				baseURL := strings.TrimSpace(urlFlag)
				if baseURL == "" {
					baseURL = fmt.Sprintf("%s://%s:%d", ep.EffectiveScheme(), ep.DialHost(), ep.Port)
				}
				linkCmd := fmt.Sprintf("xocode environment link %s --url %s --token %s",
					cmp.Or(created.EnvLabel, "remote"), baseURL, created.Token)
				if ep.TLSFingerprint != "" {
					linkCmd += " --fingerprint " + ep.TLSFingerprint
				}
				payload := map[string]any{
					"id":             created.Record.ID,
					"scope":          created.Record.Scope,
					"label":          created.Record.Label,
					"token":          created.Token,
					"url":            baseURL,
					"tlsFingerprint": ep.TLSFingerprint,
					"expiresAt":      created.Record.ExpiresAt,
					"linkCommand":    linkCmd,
				}
				if st.asJSON {
					return st.writeJSON(cmd, payload)
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "Pairing Token ID: %s\n", created.Record.ID)
				fmt.Fprintf(out, "Scope:            %s\n", created.Record.Scope)
				fmt.Fprintf(out, "Token:            %s\n", created.Token)
				fmt.Fprintf(out, "Server URL:       %s\n", baseURL)
				if ep.TLSFingerprint != "" {
					fmt.Fprintf(out, "TLS Fingerprint:  %s\n", ep.TLSFingerprint)
				}
				fmt.Fprintf(out, "\nLink from another machine:\n  %s\n", linkCmd)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&scopeFlag, "scope", config.PairingScopeOperate, "Token scope (read-only, operate, full-access)")
	cmd.Flags().StringVar(&labelFlag, "label", "", "Optional label for this pairing token")
	cmd.Flags().DurationVar(&ttlFlag, "ttl", 0, "Optional token lifetime (e.g. 24h, 720h)")
	cmd.Flags().StringVar(&urlFlag, "url", "", "Override advertised server URL in pairing output")

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List configured pairing tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				tokens, err := a.ListPairingTokens(ctx)
				if err != nil {
					return err
				}
				return writeList(st, cmd, tokens, "No pairing tokens.", "ID\tSCOPE\tLABEL\tCREATED\tEXPIRES", func(w io.Writer, t config.PairingToken) {
					exp := "never"
					if t.ExpiresAt != nil {
						exp = t.ExpiresAt.Format(time.RFC3339)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.Scope, valueOrDash(t.Label), t.CreatedAt.Format(time.RFC3339), exp)
				})
			})
		},
	}
	revokeCmd := &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a pairing token by ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				removed, err := a.RevokePairingToken(ctx, args[0])
				if err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("pairing token %q not found", args[0])
				}
				return st.writeResult(cmd, map[string]any{"id": args[0], "revoked": true}, "Revoked pairing token %s\n", args[0])
			})
		},
	}

	cmd.AddCommand(listCmd, revokeCmd)
	return cmd
}

func newEnvironmentCmd(st *rootState) *cobra.Command {
	group := &cobra.Command{
		Use:     "environment",
		Aliases: []string{"env"},
		Short:   "Manage linked remote xocode peer environments",
	}

	var (
		urlFlags        []string
		tokenFlag       string
		fingerprintFlag string
		scopeFlag       string
		insecureFlag    bool
		skipVerifyFlag  bool
		sshFlag         string
		remoteHomeFlag  string
		binaryURLFlag   string
	)
	linkCmd := &cobra.Command{
		Use:   "link <name>",
		Short: "Link a remote xocode server via pairing token or SSH",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return fmt.Errorf("environment name is required")
			}
			sshTarget := strings.TrimSpace(sshFlag)
			isSSH := sshTarget != ""
			hasURL := slices.ContainsFunc(urlFlags, func(s string) bool { return strings.TrimSpace(s) != "" })
			if isSSH {
				if hasURL || strings.TrimSpace(tokenFlag) != "" ||
					strings.TrimSpace(fingerprintFlag) != "" || insecureFlag {
					return fmt.Errorf("--ssh cannot be combined with --url, --token, --fingerprint, or --insecure")
				}
				home, err := st.localHomeDir()
				if err != nil {
					return err
				}
				peer := config.PeerEnvironment{
					Name:       name,
					Scope:      strings.TrimSpace(scopeFlag),
					SSHTarget:  sshTarget,
					RemoteHome: strings.TrimSpace(remoteHomeFlag),
					BinaryURL:  strings.TrimSpace(binaryURLFlag),
					LinkedAt:   time.Now().UTC(),
				}
				if !skipVerifyFlag {
					remote, err := client.DialRemote(cmd.Context(), peer)
					if err != nil {
						return err
					}
					if info, err := remote.PeerInfo(cmd.Context()); err == nil {
						peer.EnvironmentID = info.EnvironmentID
					}
					remote.Close()
				}
				if _, err := config.Update(home, func(cfg *config.Config) error {
					if cfg.Peers == nil {
						cfg.Peers = make(map[string]config.PeerEnvironment)
					}
					cfg.Peers[name] = peer
					return nil
				}); err != nil {
					return err
				}
				return st.writeResult(cmd, peer, "Linked environment %s (%s)\n", name, "ssh://"+peer.SSHTarget)
			}
			if strings.TrimSpace(remoteHomeFlag) != "" || strings.TrimSpace(binaryURLFlag) != "" {
				return fmt.Errorf("--remote-home and --binary-url require --ssh")
			}
			if !hasURL || strings.TrimSpace(tokenFlag) == "" {
				return fmt.Errorf("--url and --token are required (or pass --ssh <target>)")
			}
			return st.withLocalClient(cmd, func(ctx context.Context, a *client.Client) error {
				link, err := a.AddPeerLink(ctx, domain.PeerLinkAddInput{
					Name:               name,
					CandidateURLs:      urlFlags,
					Token:              strings.TrimSpace(tokenFlag),
					Scope:              strings.TrimSpace(scopeFlag),
					TLSFingerprint:     strings.TrimSpace(fingerprintFlag),
					InsecureSkipVerify: insecureFlag,
					SkipVerify:         skipVerifyFlag,
				})
				if err != nil {
					return err
				}
				displayURL := cmp.Or(link.ActiveURL, firstOrEmpty(link.CandidateURLs))
				return st.writeResult(cmd, link, "Linked environment %s (%s)\n", link.Name, displayURL)
			})
		},
	}
	linkCmd.Flags().StringArrayVar(&urlFlags, "url", nil, "Remote xocode server URL (repeatable for multi-URL probing, e.g. https://host:7420)")
	linkCmd.Flags().StringVar(&tokenFlag, "token", "", "Scoped pairing token from `xocode pair`")
	linkCmd.Flags().StringVar(&fingerprintFlag, "fingerprint", "", "Expected SHA-256 TLS certificate fingerprint")
	linkCmd.Flags().StringVar(&scopeFlag, "scope", "", "Optional expected token scope")
	linkCmd.Flags().BoolVar(&insecureFlag, "insecure", false, "Skip TLS certificate verification")
	linkCmd.Flags().BoolVar(&skipVerifyFlag, "no-verify", false, "Save peer metadata without probing the remote server")
	linkCmd.Flags().StringVar(&sshFlag, "ssh", "", "SSH target or ~/.ssh/config host alias for zero-config tunneled connection")
	linkCmd.Flags().StringVar(&remoteHomeFlag, "remote-home", "", "Optional remote xocode home directory (default ~/.xocode)")
	linkCmd.Flags().StringVar(&binaryURLFlag, "binary-url", "", "Optional release base URL or archive URL override for remote bootstrap")

	var probeListFlag bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List linked peer environments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := st.localHomeDir()
			if err != nil {
				return err
			}
			cfg, err := config.LoadFromDir(home)
			if err != nil {
				return err
			}
			return st.withLocalClient(cmd, func(ctx context.Context, a *client.Client) error {
				peers, err := a.ListPeerLinks(ctx, probeListFlag)
				if err != nil {
					return err
				}
				seen := make(map[string]struct{}, len(peers))
				for _, p := range peers {
					seen[p.Name] = struct{}{}
				}
				for _, name := range slices.Sorted(maps.Keys(cfg.Peers)) {
					if _, exists := seen[name]; exists {
						continue
					}
					p := cfg.Peers[name]
					target := p.URL
					if p.IsSSH() {
						target = "ssh://" + p.SSHTarget
					}
					var urls []string
					if target != "" {
						urls = []string{target}
					}
					peers = append(peers, domain.PeerLink{
						EnvironmentID: p.EnvironmentID,
						Name:          p.Name,
						Label:         p.Name,
						CandidateURLs: urls,
						ActiveURL:     target,
						GrantedScope:  p.Scope,
						Status:        domain.PeerLinkStatusUnverified,
						LinkedAt:      p.LinkedAt,
						UpdatedAt:     p.LinkedAt,
					})
				}
				slices.SortFunc(peers, func(a, b domain.PeerLink) int {
					return cmp.Compare(a.Name, b.Name)
				})
				return writeList(st, cmd, peers, "No linked environments.", "NAME\tSTATUS\tURL\tSCOPE\tENV ID", func(w io.Writer, p domain.PeerLink) {
					displayURL := cmp.Or(p.ActiveURL, firstOrEmpty(p.CandidateURLs))
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.Name, valueOrDash(string(p.Status)), valueOrDash(displayURL), valueOrDash(p.GrantedScope), valueOrDash(string(p.EnvironmentID)))
				})
			})
		},
	}
	listCmd.Flags().BoolVar(&probeListFlag, "probe", false, "Probe each linked peer to refresh reachability status")

	probeCmd := &cobra.Command{
		Use:   "probe <name-or-env-id>",
		Short: "Probe candidate URLs for a linked peer environment",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := strings.TrimSpace(args[0])
			return st.withLocalClient(cmd, func(ctx context.Context, a *client.Client) error {
				link, err := a.ProbePeerLink(ctx, target)
				if err != nil {
					return err
				}
				displayURL := cmp.Or(link.ActiveURL, firstOrEmpty(link.CandidateURLs))
				return st.writeResult(cmd, link, "Peer %s: status=%s url=%s scope=%s\n", link.Name, link.Status, valueOrDash(displayURL), valueOrDash(link.GrantedScope))
			})
		},
	}

	unlinkCmd := &cobra.Command{
		Use:   "unlink <name-or-env-id>",
		Short: "Remove a linked peer environment and revoke its remote pairing token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := strings.TrimSpace(args[0])
			home, err := st.localHomeDir()
			if err != nil {
				return err
			}
			return st.withLocalClient(cmd, func(ctx context.Context, a *client.Client) error {
				res, err := a.RemovePeerLink(ctx, target)
				if err != nil {
					return err
				}
				if res.Removed {
					return st.writeResult(cmd, res, "Unlinked environment %s (remoteRevoked=%t)\n", cmp.Or(res.Name, target), res.RemoteRevoked)
				}
				removed := false
				if _, err := config.Update(home, func(cfg *config.Config) error {
					if _, ok := cfg.Peers[target]; ok {
						delete(cfg.Peers, target)
						removed = true
					}
					return nil
				}); err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("linked environment %q not found", target)
				}
				return st.writeResult(cmd, domain.PeerLinkRemoveResult{Removed: true, Name: target}, "Unlinked environment %s\n", target)
			})
		},
	}

	group.AddCommand(linkCmd, listCmd, probeCmd, unlinkCmd)
	return group
}

func firstOrEmpty(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}
