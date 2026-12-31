package remote

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/bnema/gordon/internal/domain"
)

// ClientConfig represents the client-mode configuration.
type ClientConfig struct {
	Remotes map[string]RemoteEntry `toml:"remotes"`
	Active  string                 `toml:"active"` // Active remote name
}

// RemoteEntry represents a saved remote in [remotes.*].
type RemoteEntry struct {
	URL         string `toml:"url"`
	Token       string `toml:"token,omitempty"`
	TokenEnv    string `toml:"token_env,omitempty"`
	InsecureTLS bool   `toml:"insecure_tls,omitempty"`
}

// DefaultRemotesPath returns the default remotes config path.
func DefaultRemotesPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = os.Getenv("HOME")
	}
	return filepath.Join(configDir, "gordon", "remotes.toml")
}

// LoadRemotes loads the remotes configuration.
func LoadRemotes(path string) (*ClientConfig, error) {
	if path == "" {
		path = DefaultRemotesPath()
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			config := &ClientConfig{
				Remotes: make(map[string]RemoteEntry),
			}
			migrateClientConfig(config)
			return config, nil
		}
		return nil, fmt.Errorf("failed to read remotes: %w", err)
	}

	var config ClientConfig
	if err := toml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse remotes: %w", err)
	}

	if config.Remotes == nil {
		config.Remotes = make(map[string]RemoteEntry)
	}

	migrateClientConfig(&config)

	return &config, nil
}

// migrateClientConfig reads the legacy gordon.toml [client] section and
// creates a "default" remote entry if one doesn't already exist.
func migrateClientConfig(config *ClientConfig) {
	gordonPath := defaultGordonTomlPath()
	data, err := os.ReadFile(gordonPath)
	if err != nil {
		return
	}

	var legacy struct {
		Client struct {
			Mode        string `toml:"mode"`
			Remote      string `toml:"remote"`
			Token       string `toml:"token"`
			TokenEnv    string `toml:"token_env"`
			InsecureTLS bool   `toml:"insecure_tls"`
		} `toml:"client"`
	}
	if err := toml.Unmarshal(data, &legacy); err != nil {
		return
	}

	if legacy.Client.Mode != "remote" || legacy.Client.Remote == "" {
		return
	}

	if _, exists := config.Remotes["default"]; exists {
		return
	}

	if _, err := fmt.Fprintf(os.Stderr, "Notice: migrated [client] config from gordon.toml to 'default' remote. The [client] section is deprecated; use 'gordon remotes' instead.\n"); err != nil {
		_, _ = os.Stderr.WriteString("Warning: failed to write remote migration notice\n")
	}

	config.Remotes["default"] = RemoteEntry{
		URL:         legacy.Client.Remote,
		Token:       legacy.Client.Token,
		TokenEnv:    legacy.Client.TokenEnv,
		InsecureTLS: legacy.Client.InsecureTLS,
	}

	if config.Active == "" {
		config.Active = "default"
	}

	if err := SaveRemotes("", config); err != nil {
		if _, writeErr := fmt.Fprintf(os.Stderr, "Warning: failed to save migrated remotes: %v\n", err); writeErr != nil {
			_, _ = os.Stderr.WriteString("Warning: failed to write remote migration warning\n")
		}
	}
}

func defaultGordonTomlPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = os.Getenv("HOME")
	}
	return filepath.Join(configDir, "gordon", "gordon.toml")
}

// SaveRemotes saves the remotes configuration.
func SaveRemotes(path string, config *ClientConfig) error {
	if path == "" {
		path = DefaultRemotesPath()
	}

	// Ensure directory exists
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	data, err := toml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal remotes: %w", err)
	}

	if err := writePrivateFile(path, data); err != nil {
		return fmt.Errorf("failed to write remotes: %w", err)
	}

	return nil
}

// writePrivateFile writes data to path with mode 0600, tightening the mode of
// an existing file before any secret reaches it.
func writePrivateFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	err = file.Chmod(0600)
	if err == nil {
		err = file.Truncate(0)
	}
	if err == nil {
		_, err = file.Write(data)
	}
	return errors.Join(err, file.Close())
}

func resolveRemoteEntryToken(remote *RemoteEntry) string {
	if remote == nil {
		return ""
	}
	if remote.Token != "" {
		return remote.Token
	}
	if remote.TokenEnv != "" {
		return os.Getenv(remote.TokenEnv)
	}
	return ""
}

// ResolveTokenForRemote resolves the token for a named remote.
// Precedence: TOML token field > token_env > pass store.
func ResolveTokenForRemote(name string, entry RemoteEntry) string {
	if token := resolveRemoteEntryToken(&entry); token != "" {
		return token
	}
	if passAvailable() {
		if token, err := passReadToken(name); err == nil && token != "" {
			return token
		}
	}
	return ""
}

// ResolvedRemote holds the fully resolved remote target.
// Name is empty for ad-hoc URLs passed directly via flag or env.
type ResolvedRemote struct {
	Name        string
	URL         string
	Token       string
	InsecureTLS bool
}

// DisplayName returns the remote name, or the URL if unnamed (ad-hoc).
func (r *ResolvedRemote) DisplayName() string {
	if r.Name != "" {
		return r.Name
	}
	return r.URL
}

// resolveTokenForTarget resolves the authentication token.
// Precedence: flag > GORDON_TOKEN env > stored token for named remote.
func resolveTokenForTarget(flagToken, name string, remotes *ClientConfig) string {
	if flagToken != "" {
		return flagToken
	}
	if envToken := os.Getenv("GORDON_TOKEN"); envToken != "" {
		return envToken
	}
	if name != "" && remotes != nil {
		if entry, ok := remotes.Remotes[name]; ok {
			return ResolveTokenForRemote(name, entry)
		}
	}
	return ""
}

// resolveInsecureForTarget resolves InsecureTLS setting.
// Precedence: flag > GORDON_INSECURE env > remote entry field.
func resolveInsecureForTarget(flagInsecure bool, name string, remotes *ClientConfig) bool {
	if flagInsecure {
		return true
	}
	if env := os.Getenv("GORDON_INSECURE"); env != "" {
		if v, err := strconv.ParseBool(env); err == nil && v {
			return true
		}
	}
	if name != "" && remotes != nil {
		if entry, ok := remotes.Remotes[name]; ok {
			return entry.InsecureTLS
		}
	}
	return false
}

// Resolve resolves the remote target from flags, environment, and config.
// Returns nil, false when no remote is configured (local mode).
//
// URL precedence: flag > GORDON_REMOTE env > active remote.
// The flag and env values are treated as a saved remote name first;
// if no match and the value starts with http:// or https://, used as ad-hoc URL.
//
// Token precedence: flag > GORDON_TOKEN env > named remote (pass > TOML token > token_env).
// InsecureTLS precedence: flag > GORDON_INSECURE env > remote entry field.
func Resolve(flagRemote, flagToken string, flagInsecure bool) (*ResolvedRemote, bool) {
	resolved, found, _ := ResolveStrict(flagRemote, flagToken, flagInsecure)
	return resolved, found
}

// ResolveStrict resolves the remote target like Resolve, but returns an error
// when an explicit remote selector is invalid instead of silently falling back
// to local mode.
func ResolveStrict(flagRemote, flagToken string, flagInsecure bool) (*ResolvedRemote, bool, error) {
	remotes, err := LoadRemotes("")
	if err != nil {
		return nil, false, fmt.Errorf("loading remotes: %w", err)
	}

	name, url, found := resolveTarget(flagRemote, remotes)
	if !found && flagRemote != "" {
		return nil, false, fmt.Errorf("remote %q: %w", flagRemote, domain.ErrRemoteNotFound)
	}
	if !found {
		if envRemote := os.Getenv("GORDON_REMOTE"); envRemote != "" {
			name, url, found = resolveTarget(envRemote, remotes)
			if !found {
				return nil, false, fmt.Errorf("remote %q from GORDON_REMOTE: %w", envRemote, domain.ErrRemoteNotFound)
			}
		}
	}
	if !found && remotes != nil && remotes.Active != "" {
		if entry, ok := remotes.Remotes[remotes.Active]; ok {
			name = remotes.Active
			url = entry.URL
			found = true
		}
	}
	if !found {
		return nil, false, nil
	}

	return &ResolvedRemote{
		Name:        name,
		URL:         url,
		Token:       resolveTokenForTarget(flagToken, name, remotes),
		InsecureTLS: resolveInsecureForTarget(flagInsecure, name, remotes),
	}, true, nil
}

// resolveTarget checks if value is a saved remote name or an ad-hoc URL.
func resolveTarget(value string, remotes *ClientConfig) (name, url string, found bool) {
	if value == "" {
		return "", "", false
	}
	if remotes != nil {
		if entry, ok := remotes.Remotes[value]; ok {
			return value, entry.URL, true
		}
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return "", value, true
	}
	return "", "", false
}

// AddRemote adds a new remote to the remotes configuration.
func AddRemote(name, url, token string, insecureTLS bool) error {
	return saveRemoteEntry(name, RemoteEntry{URL: url, Token: token, InsecureTLS: insecureTLS})
}

// AddRemoteWithTokenEnv adds a remote whose token is read from tokenEnv.
func AddRemoteWithTokenEnv(name, url, tokenEnv string, insecureTLS bool) error {
	return saveRemoteEntry(name, RemoteEntry{URL: url, TokenEnv: tokenEnv, InsecureTLS: insecureTLS})
}

// saveRemoteEntry stores a remote. Tokens in pass are keyed by remote name, so
// a new name or a new URL drops the stored one: it belongs to another server.
func saveRemoteEntry(name string, entry RemoteEntry) error {
	config, err := LoadRemotes("")
	if err != nil {
		return err
	}
	if previous, ok := config.Remotes[name]; !ok || previous.URL != entry.URL {
		if err := passDeleteToken(name); err != nil {
			return fmt.Errorf("remote %q was not saved, because the token of a previous server could not be removed: %w", name, err)
		}
	}
	config.Remotes[name] = entry
	return SaveRemotes("", config)
}

// RemoveRemote removes a remote and its stored token.
func RemoveRemote(name string) error {
	config, err := LoadRemotes("")
	if err != nil {
		return err
	}

	if err := passDeleteToken(name); err != nil {
		return fmt.Errorf("remote %q was not removed, because its token could not be removed: %w", name, err)
	}
	delete(config.Remotes, name)

	// Clear active if it was the removed remote
	if config.Active == name {
		config.Active = ""
	}

	return SaveRemotes("", config)
}

// SetActiveRemote sets the active remote.
func SetActiveRemote(name string) error {
	config, err := LoadRemotes("")
	if err != nil {
		return err
	}

	// Verify remote exists
	if _, ok := config.Remotes[name]; !ok {
		return fmt.Errorf("%w: %s", domain.ErrRemoteNotFound, name)
	}

	config.Active = name

	return SaveRemotes("", config)
}

// ClearRemoteToken removes the token and token_env fields for a named remote
// from the remotes TOML config, and deletes the pass store entry if present.
func ClearRemoteToken(name string) error {
	if err := passDeleteToken(name); err != nil {
		return fmt.Errorf("remote %q is unchanged, because its token could not be removed: %w", name, err)
	}

	// Clear TOML fields
	config, err := LoadRemotes("")
	if err != nil {
		return err
	}

	entry, ok := config.Remotes[name]
	if !ok {
		return fmt.Errorf("%w: %s", domain.ErrRemoteNotFound, name)
	}

	entry.Token = ""
	entry.TokenEnv = ""
	config.Remotes[name] = entry

	return SaveRemotes("", config)
}

// ListRemotes returns all saved remotes.
func ListRemotes() (map[string]RemoteEntry, string, error) {
	config, err := LoadRemotes("")
	if err != nil {
		return nil, "", err
	}

	return config.Remotes, config.Active, nil
}
