package drs

import (
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

func parseAndAddRemote(cfg *Config, subsectionName string, remoteType string, endpoint string, project string, bucket string, organization string, storagePrefix string, auth string, mode string, hubEndpoint string) {
	if !strings.HasPrefix(subsectionName, remoteSubsectionPrefix) {
		return
	}

	remoteName := Remote(strings.TrimPrefix(subsectionName, remoteSubsectionPrefix))
	rs := RemoteSelect{}

	if remoteType == "gen3" || remoteType == "" {
		rs.Gen3 = &Gen3Remote{
			Endpoint:      endpoint,
			ProjectID:     project,
			Bucket:        bucket,
			Organization:  organization,
			StoragePrefix: storagePrefix,
		}
	} else if remoteType == "terra" {
		rs.Terra = &TerraRemote{
			Endpoint:    endpoint,
			HubEndpoint: hubEndpoint,
			Auth:        auth,
			Mode:        mode,
		}
	} else if remoteType == "local" {
		rs.Local = &LocalRemote{
			BaseURL:       endpoint,
			ProjectID:     project,
			Bucket:        bucket,
			Organization:  organization,
			StoragePrefix: storagePrefix,
		}
	}

	cfg.Remotes[remoteName] = rs
}

func addGenericRemote(cfg *Config, name Remote, opts map[string]string) {
	version, _ := strconv.Atoi(opts["preset-version"])
	cfg.Remotes[name] = RemoteSelect{AccessMethod: opts["access-method"], Generic: &GenericRemote{
		Endpoint: opts["endpoint"], HubEndpoint: opts["hub-endpoint"], Provider: opts["provider"], Auth: opts["auth"],
		Credential: opts["credential"], Scope: opts["scope"], Storage: opts["storage"],
		Checkout: opts["checkout"], Preset: opts["preset"], PresetVersion: version,
		RegistryServiceID: opts["registry-service-id"],
	}}
}

func withGenericEndpoint(remote RemoteSelect, endpoint string) RemoteSelect {
	generic := *remote.Generic
	generic.Endpoint = endpoint
	remote.Generic = &generic
	return remote
}

func withGenericHubEndpoint(remote RemoteSelect, endpoint string) RemoteSelect {
	generic := *remote.Generic
	generic.HubEndpoint = endpoint
	remote.Generic = &generic
	return remote
}

func configMapEntries(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+values[key])
	}
	return out
}

func parseConfigMap(option string, values []string) (map[string]string, error) {
	out := make(map[string]string, len(values))
	for _, value := range values {
		if strings.Count(value, "=") != 1 {
			return nil, fmt.Errorf("invalid %s value %q; expected <collection-id>=<value>", option, value)
		}
		key, mapped, ok := strings.Cut(strings.TrimSpace(value), "=")
		key, mapped = strings.ToLower(strings.TrimSpace(key)), strings.TrimSpace(mapped)
		if !ok || key == "" || mapped == "" {
			return nil, fmt.Errorf("invalid %s value %q; expected <collection-id>=<value>", option, value)
		}
		if previous, exists := out[key]; exists && previous != mapped {
			return nil, fmt.Errorf("conflicting %s values for %q", option, key)
		}
		out[key] = mapped
	}
	return out, nil
}

func applyRemotePolicy(remote *RemoteSelect, accessMethod, defaultDestination string, collections, destinationPaths []string) error {
	if accessMethod = strings.TrimSpace(accessMethod); accessMethod != "" {
		remote.AccessMethod = accessMethod
	}
	remote.GlobusDefaultDestination = strings.TrimSpace(defaultDestination)
	var err error
	remote.GlobusCollections, err = parseConfigMap("globus-collection", collections)
	if err != nil {
		return err
	}
	remote.GlobusDestinationPaths, err = parseConfigMap("globus-destination-path", destinationPaths)
	return err
}

func last(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

func loadGitConfigOverrides(cfg *Config) error {
	cmd := exec.Command("git", "config", "--local", "--get-regexp", `^drs\.`)
	out, err := cmd.Output()
	if err != nil {
		// git config exits non-zero when no matching keys exist. In that case,
		// the go-git result above is still the complete repository-local config.
		return nil
	}

	remoteOptions := make(map[Remote]map[string][]string)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if key == "drs.default-remote" {
			cfg.DefaultRemote = Remote(value)
			continue
		}
		const prefix = "drs.remote."
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		rest := strings.TrimPrefix(key, prefix)
		idx := strings.LastIndex(rest, ".")
		if idx <= 0 || idx == len(rest)-1 {
			continue
		}
		name := Remote(rest[:idx])
		option := rest[idx+1:]
		if remoteOptions[name] == nil {
			remoteOptions[name] = make(map[string][]string)
		}
		remoteOptions[name][option] = append(remoteOptions[name][option], value)
	}

	for name, opts := range remoteOptions {
		scalars := make(map[string]string, len(opts))
		for key, values := range opts {
			scalars[key] = last(values)
		}
		shared := cfg.Remotes[name]
		localEndpoint := scalars["type"] != "" || scalars["endpoint"] != ""
		if scalars["type"] == "ga4gh" {
			addGenericRemote(cfg, name, scalars)
		} else if scalars["type"] == "" && shared.Generic != nil && (scalars["endpoint"] != "" || scalars["hub-endpoint"] != "") {
			cfg.Remotes[name] = shared
			if scalars["endpoint"] != "" {
				cfg.Remotes[name] = withGenericEndpoint(cfg.Remotes[name], scalars["endpoint"])
			}
			if scalars["hub-endpoint"] != "" {
				cfg.Remotes[name] = withGenericHubEndpoint(cfg.Remotes[name], scalars["hub-endpoint"])
			}
		} else if scalars["type"] != "" || scalars["endpoint"] != "" || scalars["hub-endpoint"] != "" {
			parseAndAddRemote(
				cfg,
				remoteSubsectionPrefix+string(name),
				scalars["type"],
				scalars["endpoint"],
				scalars["project"],
				scalars["bucket"],
				scalars["organization"],
				scalars["storage-prefix"],
				scalars["auth"],
				scalars["mode"],
				scalars["hub-endpoint"],
			)
		}
		remote := cfg.Remotes[name]
		if remote.Gen3 == nil && remote.Local == nil && remote.Terra == nil && remote.Generic == nil {
			remote.Gen3, remote.Local, remote.Terra, remote.Generic = shared.Gen3, shared.Local, shared.Terra, shared.Generic
		}
		if remote.AccessMethod == "" {
			remote.AccessMethod = shared.AccessMethod
		}
		remote.AllowedGlobusSources = shared.AllowedGlobusSources
		remote.FromSharedPolicy = shared.FromSharedPolicy
		if localEndpoint {
			remote.EndpointFromShared = false
		}
		if _, ok := opts["sha256-lookup"]; ok {
			remote.SHA256Lookup = scalars["sha256-lookup"]
		} else {
			remote.SHA256Lookup = shared.SHA256Lookup
		}
		if _, ok := opts["drs-prefix"]; ok {
			remote.DRSPrefix = scalars["drs-prefix"]
		} else {
			remote.DRSPrefix = shared.DRSPrefix
		}
		if err := applyRemotePolicy(&remote, scalars["access-method"], scalars["globus-default-destination"], opts["globus-collection"], opts["globus-destination-path"]); err != nil {
			return fmt.Errorf("remote %q: %w", name, err)
		}
		cfg.Remotes[name] = remote
	}
	return nil
}

// LoadConfig loads configuration using go-git
