package config

import (
	"context"

	gitpaths "github.com/calypr/git-drs/pkg/gitrepo/paths"

	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const sharedPolicyPath = ".git-drs/drs-policies.yaml"

type sharedPolicy struct {
	Version int                           `yaml:"version"`
	Remotes map[string]sharedRemotePolicy `yaml:"remotes"`
}

type sharedRemotePolicy struct {
	Endpoint  string `yaml:"endpoint"`
	Provider  string `yaml:"provider"`
	Auth      string `yaml:"auth"`
	Scope     string `yaml:"scope"`
	Selection struct {
		AccessMethod string `yaml:"access_method"`
	} `yaml:"selection"`
	Transfer struct {
		Globus struct {
			AllowedSourceCollections *[]string `yaml:"allowed_source_collections"`
		} `yaml:"globus"`
	} `yaml:"transfer"`
}

func loadSharedPolicy(cfg *Config) error {
	root, err := gitpaths.WorktreeRoot(context.Background())
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(root, sharedPolicyPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var policy sharedPolicy
	if err := decoder.Decode(&policy); err != nil {
		return fmt.Errorf("%s: %w", sharedPolicyPath, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("%s: multiple YAML documents are not supported", sharedPolicyPath)
		}
		return fmt.Errorf("%s: %w", sharedPolicyPath, err)
	}
	if policy.Version != 1 {
		return fmt.Errorf("%s: unsupported version %d", sharedPolicyPath, policy.Version)
	}
	for name, shared := range policy.Remotes {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%s: remote name must not be empty", sharedPolicyPath)
		}
		remote := RemoteSelect{AccessMethod: strings.TrimSpace(shared.Selection.AccessMethod), FromSharedPolicy: true}
		if remote.AccessMethod != "" {
			if _, err := parseSharedAccessPolicy(remote.AccessMethod); err != nil {
				return fmt.Errorf("%s: remotes.%s.selection.access_method: %w", sharedPolicyPath, name, err)
			}
		}
		endpoint := strings.TrimSpace(shared.Endpoint)
		provider := strings.TrimSpace(shared.Provider)
		if endpoint != "" || provider != "" {
			if endpoint == "" || provider == "" {
				return fmt.Errorf("%s: remotes.%s endpoint and provider must be set together", sharedPolicyPath, name)
			}
			u, err := url.ParseRequestURI(endpoint)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return fmt.Errorf("%s: remotes.%s.endpoint must be an HTTPS URL without credentials", sharedPolicyPath, name)
			}
			remote.Generic = &GenericRemote{Endpoint: endpoint, Provider: provider, Auth: strings.TrimSpace(shared.Auth), Scope: strings.TrimSpace(shared.Scope)}
			remote.EndpointFromShared = true
		}
		if values := shared.Transfer.Globus.AllowedSourceCollections; values != nil {
			remote.AllowedGlobusSources = make([]string, 0, len(*values))
			seen := map[string]bool{}
			for _, value := range *values {
				value = strings.ToLower(strings.TrimSpace(value))
				if value == "" {
					return fmt.Errorf("%s: remotes.%s.transfer.globus.allowed_source_collections contains an empty collection ID", sharedPolicyPath, name)
				}
				if !seen[value] {
					seen[value] = true
					remote.AllowedGlobusSources = append(remote.AllowedGlobusSources, value)
				}
			}
		}
		cfg.Remotes[Remote(name)] = remote
	}
	if len(cfg.Remotes) == 1 {
		cfg.DefaultRemote = firstRemote(cfg)
	}
	return nil
}

func parseSharedAccessPolicy(raw string) (string, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "auto" {
		return raw, nil
	}
	mode, method, ok := strings.Cut(raw, ":")
	if !ok || (mode != "prefer" && mode != "require") || (method != "https" && method != "globus") {
		return "", fmt.Errorf("invalid value %q; use auto, prefer:https, prefer:globus, require:https, or require:globus", raw)
	}
	return raw, nil
}

// Config holds the overall config structure
