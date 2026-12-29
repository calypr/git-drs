package credentialhelper

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/calypr/git-drs/pkg/drs/config"

	"github.com/calypr/git-drs/pkg/drs/connection"
	"github.com/calypr/git-drs/pkg/gitrepo"
	"github.com/calypr/git-drs/pkg/logger"
	syconf "github.com/calypr/syfon/client/config"
	"github.com/spf13/cobra"
)

// Cmd implements a git credential helper bridge for git-drs over HTTP.
var Cmd = &cobra.Command{
	Use:    "credential-helper <get|store|erase>",
	Hidden: true,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return fmt.Errorf("expected exactly one action: get, store, or erase")
		}
		switch args[0] {
		case "get", "store", "erase":
			return nil
		default:
			return fmt.Errorf("unsupported action: %s", args[0])
		}
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		action := args[0]
		if action != "get" {
			// Stateless helper: no-op for store/erase.
			return nil
		}

		req, err := readCredentialRequest(os.Stdin)
		if err != nil {
			return nil
		}

		logg := logger.GetLogger()
		remoteName, endpoint, err := resolveRemote()
		if err != nil {
			return nil
		}
		if !requestMatchesEndpointHost(req, endpoint) {
			return nil
		}

		// Local/basic-auth remotes: prefer explicit repo credentials.
		if username, password, err := config.GetRemoteBasicAuth(remoteName); err == nil && username != "" && password != "" {
			if _, err := fmt.Fprintf(os.Stdout, "username=%s\npassword=%s\n\n", username, password); err != nil {
				return fmt.Errorf("write credential helper response: %w", err)
			}
			if err := config.SetRemoteLFSURL(remoteName, endpoint); err != nil {
				return fmt.Errorf("sync LFS URL for remote %q: %w", remoteName, err)
			}
			return nil
		}

		token := ""
		// Prefer repo-local token first to keep git-drs local and deterministic.
		if repoToken, err := config.GetRemoteToken(remoteName); err == nil && strings.TrimSpace(repoToken) != "" {
			token = strings.TrimSpace(repoToken)
		}

		// Try global profile to refresh/validate; fall back to repo token if unavailable.
		manager := syconf.NewConfigure(logg)
		cred, err := manager.Load(remoteName)
		if err == nil && cred != nil {
			cred.APIEndpoint = endpoint
			if token != "" {
				cred.AccessToken = token
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			ensureErr := connection.EnsureValidCredential(ctx, cred, logg)
			cancel()
			if ensureErr == nil {
				if err := manager.Save(cred); err != nil {
					return fmt.Errorf("save refreshed credential for remote %q: %w", remoteName, err)
				}
				token = strings.TrimSpace(cred.AccessToken)
			}
		}

		if token == "" {
			return nil
		}

		// Username can be arbitrary for token-based Basic auth; server reads password token.
		if _, err := fmt.Fprintf(os.Stdout, "username=oauth2\npassword=%s\n\n", token); err != nil {
			return fmt.Errorf("write credential helper response: %w", err)
		}

		// Keep lfsurl synced for this remote.
		if err := config.SetRemoteLFSURL(remoteName, endpoint); err != nil {
			return fmt.Errorf("sync LFS URL for remote %q: %w", remoteName, err)
		}
		return nil
	},
}

type credentialRequest struct {
	Protocol string
	Host     string
	Path     string
}

func readCredentialRequest(in io.Reader) (credentialRequest, error) {
	req := credentialRequest{}
	s := bufio.NewScanner(in)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" {
			break
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		switch key {
		case "protocol":
			req.Protocol = val
		case "host":
			req.Host = val
		case "path":
			req.Path = val
		}
	}
	return req, s.Err()
}

func resolveRemote() (string, string, error) {
	remoteName, err := gitrepo.GetGitConfigString("drs.default-remote")
	if err != nil {
		return "", "", err
	}
	remoteName = strings.TrimSpace(remoteName)
	if remoteName == "" {
		return "", "", fmt.Errorf("no default remote configured")
	}
	endpoint, err := gitrepo.GetGitConfigString(fmt.Sprintf("drs.remote.%s.endpoint", remoteName))
	if err != nil {
		return "", "", err
	}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "", "", fmt.Errorf("remote %q endpoint not found", remoteName)
	}
	return remoteName, endpoint, nil
}

func requestMatchesEndpointHost(req credentialRequest, endpoint string) bool {
	if strings.TrimSpace(req.Protocol) == "" || strings.TrimSpace(req.Host) == "" {
		return false
	}

	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return false
	}

	return strings.EqualFold(req.Protocol, parsed.Scheme) && strings.EqualFold(req.Host, parsed.Host)
}
