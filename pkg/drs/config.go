package drs

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/calypr/git-drs/pkg/git"
)

// RemoteType represents the type of server being initialized
type RemoteType string
type Remote string

const (
	ORIGIN = "origin"

	DefaultMultipartThresholdMiB = 128

	Gen3ServerType  RemoteType = "gen3"
	LocalServerType RemoteType = "local"
	TerraServerType RemoteType = "terra"
	GA4GHServerType RemoteType = "ga4gh"

	configSection          = "drs"
	remoteSubsectionPrefix = "remote."
)

var ErrNoDefaultRemote = errors.New("no default remote configured")

type Config struct {
	DefaultRemote Remote
	Remotes       map[Remote]RemoteSelect
}

func (c Config) GetRemote(remote Remote) DRSRemote {
	x, ok := c.Remotes[remote]
	if !ok {
		return nil
	}
	if x.Gen3 != nil {
		return x.Gen3
	} else if x.Local != nil {
		return x.Local
	} else if x.Terra != nil {
		return x.Terra
	} else if x.Generic != nil {
		return x.Generic
	}
	return nil
}

// GetDefaultRemote returns the configured default remote with validation
func (c Config) GetDefaultRemote() (Remote, error) {
	if c.DefaultRemote == "" {
		return "", fmt.Errorf(
			"%w.\n"+
				"Set one with: git drs remote set <name>\n"+
				"Available remotes: %v\n"+
				"Config: %v\n",
			ErrNoDefaultRemote,
			c.listRemoteNames(),
			c,
		)
	}

	if _, ok := c.Remotes[c.DefaultRemote]; !ok {
		return "", fmt.Errorf(
			"default remote '%s' not found in configuration.\n"+
				"Available remotes: %v",
			c.DefaultRemote,
			c.listRemoteNames(),
		)
	}

	return c.DefaultRemote, nil
}

// GetRemoteOrDefault returns the specified remote if provided, otherwise returns the default remote
func (c Config) GetRemoteOrDefault(remote string) (Remote, error) {
	if remote != "" {
		return Remote(remote), nil
	}
	return c.GetDefaultRemote()
}

// listRemoteNames returns a slice of all remote names for error messages
func (c Config) listRemoteNames() []string {
	names := make([]string, 0, len(c.Remotes))
	for name := range c.Remotes {
		names = append(names, string(name))
	}
	return names
}

// updates and git adds a Git DRS config file
// this should handle three cases:
// 1. create a new config file if it does not exist / is empty
// 2. return an error if the config file is invalid
// 3. update the existing config file, making sure to combine the new serversMap with the existing one
// UpdateRemote updates and saves configuration using go-git
func firstRemote(cfg *Config) Remote {
	if cfg == nil || len(cfg.Remotes) == 0 {
		return ""
	}

	names := make([]string, 0, len(cfg.Remotes))
	for name := range cfg.Remotes {
		names = append(names, string(name))
	}
	sort.Strings(names)
	return Remote(names[0])
}

type DRSRemote interface {
	GetProjectId() string
	GetOrganization() string
	GetEndpoint() string
	GetBucketName() string
	GetStoragePrefix() string
}

type RemoteSelect struct {
	SHA256Lookup, DRSPrefix  string
	Gen3                     *Gen3Remote
	Local                    *LocalRemote
	Terra                    *TerraRemote
	Generic                  *GenericRemote
	AccessMethod             string
	GlobusDefaultDestination string
	GlobusCollections        map[string]string
	GlobusDestinationPaths   map[string]string
	// AllowedGlobusSources is nil when shared policy imposes no restriction.
	// A non-nil empty slice intentionally disables every Globus source.
	AllowedGlobusSources []string
	EndpointFromShared   bool
	FromSharedPolicy     bool
}

// GenericRemote is the compositional configuration produced by the unified
// remote-add command. Credential contains a source identifier, never a secret.
type GenericRemote struct {
	Endpoint, HubEndpoint, Provider, Auth, Credential, Scope, Storage, Checkout string
	Preset, RegistryServiceID                                                   string
	PresetVersion                                                               int
}

func (r GenericRemote) GetProjectId() string     { _, p, _ := strings.Cut(r.Scope, "/"); return p }
func (r GenericRemote) GetOrganization() string  { o, _, _ := strings.Cut(r.Scope, "/"); return o }
func (r GenericRemote) GetEndpoint() string      { return r.Endpoint }
func (r GenericRemote) GetBucketName() string    { b, _, _ := strings.Cut(r.Storage, "/"); return b }
func (r GenericRemote) GetStoragePrefix() string { _, p, _ := strings.Cut(r.Storage, "/"); return p }

type Gen3Remote struct {
	Endpoint      string `yaml:"endpoint"`
	ProjectID     string `yaml:"project_id"`
	Bucket        string `yaml:"bucket"`
	Organization  string `yaml:"organization"`
	StoragePrefix string `yaml:"storage_prefix"`
}

func (s Gen3Remote) GetProjectId() string     { return s.ProjectID }
func (s Gen3Remote) GetOrganization() string  { return s.Organization }
func (s Gen3Remote) GetEndpoint() string      { return s.Endpoint }
func (s Gen3Remote) GetBucketName() string    { return s.Bucket }
func (s Gen3Remote) GetStoragePrefix() string { return s.StoragePrefix }

type TerraRemote struct {
	Endpoint    string `yaml:"endpoint"`
	HubEndpoint string `yaml:"hub_endpoint"`
	Auth        string `yaml:"auth"`
	Mode        string `yaml:"mode"`
}

func (t TerraRemote) GetProjectId() string     { return "" }
func (t TerraRemote) GetOrganization() string  { return "" }
func (t TerraRemote) GetEndpoint() string      { return t.Endpoint }
func (t TerraRemote) GetBucketName() string    { return "" }
func (t TerraRemote) GetStoragePrefix() string { return "" }

type LocalRemote struct {
	BaseURL       string
	ProjectID     string
	Bucket        string
	Organization  string
	StoragePrefix string
	BasicUsername string
	BasicPassword string
}

func (l LocalRemote) GetProjectId() string {
	if l.ProjectID != "" {
		return l.ProjectID
	}
	return "local-project"
}

func (l LocalRemote) GetOrganization() string  { return l.Organization }
func (l LocalRemote) GetEndpoint() string      { return l.BaseURL }
func (l LocalRemote) GetBucketName() string    { return l.Bucket }
func (l LocalRemote) GetStoragePrefix() string { return l.StoragePrefix }

func UpdateRemote(name Remote, remote RemoteSelect) (*Config, error) {
	repo, err := git.OpenRepository()
	if err != nil {
		return nil, err
	}

	conf, err := repo.Config()
	if err != nil {
		return nil, err
	}

	// Update drs.remote.<name> subsection
	remoteSubsectionName := fmt.Sprintf("%s%s", remoteSubsectionPrefix, name)
	remoteSubsection := conf.Raw.Section(configSection).Subsection(remoteSubsectionName)
	if remote.SHA256Lookup != "" {
		remoteSubsection.SetOption("sha256-lookup", remote.SHA256Lookup)
	}
	if remote.DRSPrefix != "" {
		remoteSubsection.SetOption("drs-prefix", remote.DRSPrefix)
	}
	if remote.AccessMethod != "" {
		remoteSubsection.SetOption("access-method", remote.AccessMethod)
	}
	if remote.GlobusDefaultDestination != "" {
		remoteSubsection.SetOption("globus-default-destination", remote.GlobusDefaultDestination)
	}
	if len(remote.GlobusCollections) > 0 {
		remoteSubsection.SetOption("globus-collection", configMapEntries(remote.GlobusCollections)...)
	}
	if len(remote.GlobusDestinationPaths) > 0 {
		remoteSubsection.SetOption("globus-destination-path", configMapEntries(remote.GlobusDestinationPaths)...)
	}

	if remote.Gen3 != nil {
		remoteSubsection.SetOption("type", "gen3")
		remoteSubsection.SetOption("endpoint", remote.Gen3.Endpoint)
		remoteSubsection.SetOption("project", remote.Gen3.ProjectID)
		remoteSubsection.SetOption("bucket", remote.Gen3.Bucket)
		if remote.Gen3.Organization != "" {
			remoteSubsection.SetOption("organization", remote.Gen3.Organization)
		}
		if remote.Gen3.StoragePrefix != "" {
			remoteSubsection.SetOption("storage-prefix", remote.Gen3.StoragePrefix)
		}
	} else if remote.Terra != nil {
		remoteSubsection.SetOption("type", "terra")
		remoteSubsection.SetOption("endpoint", remote.Terra.Endpoint)
		if remote.Terra.HubEndpoint != "" {
			remoteSubsection.SetOption("hub-endpoint", remote.Terra.HubEndpoint)
		}
		if remote.Terra.Auth != "" {
			remoteSubsection.SetOption("auth", remote.Terra.Auth)
		}
		if remote.Terra.Mode != "" {
			remoteSubsection.SetOption("mode", remote.Terra.Mode)
		}
	} else if remote.Local != nil {
		remoteSubsection.SetOption("type", "local")
		remoteSubsection.SetOption("endpoint", remote.Local.BaseURL)
		if remote.Local.ProjectID != "" {
			remoteSubsection.SetOption("project", remote.Local.ProjectID)
		}
		if remote.Local.Bucket != "" {
			remoteSubsection.SetOption("bucket", remote.Local.Bucket)
		}
		if remote.Local.Organization != "" {
			remoteSubsection.SetOption("organization", remote.Local.Organization)
		}
		if remote.Local.StoragePrefix != "" {
			remoteSubsection.SetOption("storage-prefix", remote.Local.StoragePrefix)
		}
	} else if remote.Generic != nil {
		r := remote.Generic
		remoteSubsection.SetOption("type", "ga4gh")
		remoteSubsection.SetOption("endpoint", r.Endpoint)
		remoteSubsection.SetOption("provider", r.Provider)
		remoteSubsection.SetOption("auth", r.Auth)
		for key, value := range map[string]string{"hub-endpoint": r.HubEndpoint, "credential": r.Credential, "scope": r.Scope, "storage": r.Storage, "checkout": r.Checkout, "preset": r.Preset, "registry-service-id": r.RegistryServiceID} {
			if value != "" {
				remoteSubsection.SetOption(key, value)
			}
		}
		if r.PresetVersion > 0 {
			remoteSubsection.SetOption("preset-version", fmt.Sprint(r.PresetVersion))
		}
	}

	// Set default remote if not set
	configRoot := conf.Raw.Section(configSection)
	defaultRemote := configRoot.Option("default-remote")
	if defaultRemote == "" {
		configRoot.SetOption("default-remote", string(name))
	}

	// Save config
	if err := repo.Storer.SetConfig(conf); err != nil {
		return nil, err
	}

	return LoadConfig()
}

func LoadConfig() (*Config, error) {
	repo, err := git.OpenRepository()
	if err != nil {
		return nil, err
	}

	conf, err := repo.Config()
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		Remotes: make(map[Remote]RemoteSelect),
	}
	if err := loadSharedPolicy(cfg); err != nil {
		return nil, err
	}
	// Iterate over all sections to find 'drs' and its subsections
	for _, section := range conf.Raw.Sections {
		if section.Name != configSection {
			continue
		}

		// Check for default-remote in the section root.
		dr := section.Option("default-remote")
		if dr != "" {
			cfg.DefaultRemote = Remote(dr)
		}

		for _, subsection := range section.Subsections {
			if !strings.HasPrefix(subsection.Name, remoteSubsectionPrefix) {
				continue
			}
			name := Remote(strings.TrimPrefix(subsection.Name, remoteSubsectionPrefix))
			shared := cfg.Remotes[name]
			localEndpoint := subsection.Option("type") != "" || subsection.Option("endpoint") != ""
			if subsection.Option("type") == "ga4gh" {
				opts := make(map[string]string)
				for _, key := range []string{"endpoint", "hub-endpoint", "provider", "auth", "credential", "scope", "storage", "checkout", "preset", "preset-version", "registry-service-id", "access-method"} {
					opts[key] = subsection.Option(key)
				}
				addGenericRemote(cfg, Remote(strings.TrimPrefix(subsection.Name, remoteSubsectionPrefix)), opts)
			} else if subsection.Option("type") == "" && shared.Generic != nil && (subsection.Option("endpoint") != "" || subsection.Option("hub-endpoint") != "") {
				cfg.Remotes[name] = shared
				if subsection.Option("endpoint") != "" {
					cfg.Remotes[name] = withGenericEndpoint(cfg.Remotes[name], subsection.Option("endpoint"))
				}
				if subsection.Option("hub-endpoint") != "" {
					cfg.Remotes[name] = withGenericHubEndpoint(cfg.Remotes[name], subsection.Option("hub-endpoint"))
				}
			} else if subsection.Option("type") != "" || subsection.Option("endpoint") != "" || subsection.Option("hub-endpoint") != "" {
				parseAndAddRemote(
					cfg,
					subsection.Name,
					subsection.Option("type"),
					subsection.Option("endpoint"),
					subsection.Option("project"),
					subsection.Option("bucket"),
					subsection.Option("organization"),
					subsection.Option("storage-prefix"),
					subsection.Option("auth"),
					subsection.Option("mode"),
					subsection.Option("hub-endpoint"),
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
			remote.SHA256Lookup = subsection.Option("sha256-lookup")
			remote.DRSPrefix = subsection.Option("drs-prefix")
			if err := applyRemotePolicy(&remote, subsection.Option("access-method"), subsection.Option("globus-default-destination"), subsection.OptionAll("globus-collection"), subsection.OptionAll("globus-destination-path")); err != nil {
				return nil, fmt.Errorf("remote %q: %w", name, err)
			}
			cfg.Remotes[name] = remote
		}
	}

	if err := loadGitConfigOverrides(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

func CreateEmptyConfig() error {
	// With go-git, we just verify we are in a repo?
	// Existing behavior was ensuring file existence.
	// We can check if we can open the repo.
	_, err := git.OpenRepository()
	return err
}

// SaveConfig writes the configuration using go-git
func SaveConfig(cfg *Config) error {
	repo, err := git.OpenRepository()
	if err != nil {
		return err
	}

	conf, err := repo.Config()
	if err != nil {
		return err
	}

	if cfg.DefaultRemote != "" {
		conf.Raw.Section(configSection).SetOption("default-remote", string(cfg.DefaultRemote))
	}

	return repo.Storer.SetConfig(conf)
}

func RemoveRemote(name Remote) (*Config, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}

	if _, ok := cfg.Remotes[name]; !ok {
		return nil, fmt.Errorf("remote '%s' not found", name)
	}

	delete(cfg.Remotes, name)

	keys := []string{
		fmt.Sprintf("drs.remote.%s.type", name),
		fmt.Sprintf("drs.remote.%s.endpoint", name),
		fmt.Sprintf("drs.remote.%s.hub-endpoint", name),
		fmt.Sprintf("drs.remote.%s.project", name),
		fmt.Sprintf("drs.remote.%s.bucket", name),
		fmt.Sprintf("drs.remote.%s.organization", name),
		fmt.Sprintf("drs.remote.%s.storage-prefix", name),
		fmt.Sprintf("drs.remote.%s.auth", name),
		fmt.Sprintf("drs.remote.%s.mode", name),
		fmt.Sprintf("drs.remote.%s.provider", name),
		fmt.Sprintf("drs.remote.%s.credential", name),
		fmt.Sprintf("drs.remote.%s.scope", name),
		fmt.Sprintf("drs.remote.%s.storage", name),
		fmt.Sprintf("drs.remote.%s.checkout", name),
		fmt.Sprintf("drs.remote.%s.preset", name),
		fmt.Sprintf("drs.remote.%s.preset-version", name),
		fmt.Sprintf("drs.remote.%s.registry-service-id", name),
		fmt.Sprintf("drs.remote.%s.access-method", name),
		fmt.Sprintf("drs.remote.%s.sha256-lookup", name),
		fmt.Sprintf("drs.remote.%s.drs-prefix", name),
		fmt.Sprintf("drs.remote.%s.globus-default-destination", name),
		fmt.Sprintf("drs.remote.%s.globus-collection", name),
		fmt.Sprintf("drs.remote.%s.globus-destination-path", name),
		fmt.Sprintf("drs.remote.%s.token", name),
		fmt.Sprintf("drs.remote.%s.username", name),
		fmt.Sprintf("drs.remote.%s.password", name),
		fmt.Sprintf("remote.%s.lfsurl", name),
	}
	if err := git.UnsetConfig(keys); err != nil {
		return nil, err
	}

	if cfg.DefaultRemote == name {
		cfg.DefaultRemote = firstRemote(cfg)
	}

	if err := SaveConfig(cfg); err != nil {
		return nil, err
	}

	if cfg.DefaultRemote == "" {
		if err := git.UnsetConfig([]string{"drs.default-remote"}); err != nil {
			return nil, err
		}
	}

	return LoadConfig()
}
