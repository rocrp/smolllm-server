package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/joho/godotenv"
	"gopkg.in/yaml.v3"

	"github.com/rocry/smolllm-server/internal/modelspec"
)

const (
	DefaultBind       = "0.0.0.0:11435"
	DefaultLogLevel   = "info"
	EnvAccessKey      = "SMOLLLM_SERVER_ACCESS_KEY"
	EnvConfigPath     = "SMOLLLM_SERVER_CONFIG"
	DefaultConfigPath = "~/.config/smolllm-server/config.yaml"
	DefaultEnvFile    = "~/Library/Application Support/smolllm-server/env"
	// DefaultImageTimeout outlasts smolayer's own 300 s image deadline, so the
	// server never cuts a generation smolayer would still finish.
	DefaultImageTimeout = 330 * time.Second
	// DefaultAttemptRetentionDays is how long the Ledger keeps an attempt row;
	// maxAttemptRetentionDays keeps the value inside a time.Duration.
	DefaultAttemptRetentionDays = 90
	maxAttemptRetentionDays     = 3650
	// ImageProvider is the only provider an image alias may name.
	ImageProvider = "smolayer"
)

type Config struct {
	Server      ServerConfig      `yaml:"server"`
	Aliases     map[string]string `yaml:"aliases"`
	StopOnEmpty []string          `yaml:"stop_on_empty"`
	// ImageAliases maps an alias to one or more smolayer image models (ordered
	// fallback chain), served by POST /v1/images/generations and
	// /v1/images/edits. Chat aliases and image aliases are separate namespaces:
	// each route refuses the other's names.
	ImageAliases map[string]string `yaml:"image_aliases"`
	Alert        AlertConfig       `yaml:"alert"`
}

// AlertConfig says where a Notice goes when an alias keeps failing
// (internal/alert). Voii is the `voii` binary; empty turns Notices off, and
// every one that would have fired is logged instead. Paid names the providers
// (or smolayer/<channel>, such as smolayer/gemini) whose legs bill: when set,
// a leg falling back counts only if a paid leg answered; empty, every fallback
// counts.
type AlertConfig struct {
	Voii string   `yaml:"voii"`
	Paid []string `yaml:"paid"`
}

// DefaultKeyName names server.access_key in Keys, the request log and /stats.
const DefaultKeyName = "default"

type ServerConfig struct {
	Bind      string `yaml:"bind"`
	AccessKey string `yaml:"access_key"`
	// AccessKeys maps a client's name to its key. Beside AccessKey: the union
	// of both authenticates.
	AccessKeys map[string]string `yaml:"access_keys"`
	EnvFile    string            `yaml:"env_file"`
	LogLevel   string            `yaml:"log_level"`
	// ImageTimeout bounds one image request, upstream wait included. Default 330s.
	ImageTimeout time.Duration `yaml:"image_timeout"`
	// AttemptRetentionDays is how long the Ledger keeps attempt rows. Default 90.
	AttemptRetentionDays int `yaml:"attempt_retention_days"`
}

// Load reads YAML from path, applies env overrides and defaults, and validates.
// Use ResolvePath to figure out which path to pass.
func Load(path string) (*Config, error) {
	expanded, err := expandHome(path)
	if err != nil {
		return nil, fmt.Errorf("expand config path: %w", err)
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", expanded, err)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse yaml %s: %w", expanded, err)
	}

	cfg.applyDefaults()
	cfg.applyEnvOverrides()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Server.Bind == "" {
		c.Server.Bind = DefaultBind
	}
	if c.Server.LogLevel == "" {
		c.Server.LogLevel = DefaultLogLevel
	}
	if c.Server.EnvFile == "" {
		c.Server.EnvFile = DefaultEnvFile
	}
	if c.Server.ImageTimeout == 0 {
		c.Server.ImageTimeout = DefaultImageTimeout
	}
	if c.Server.AttemptRetentionDays == 0 {
		c.Server.AttemptRetentionDays = DefaultAttemptRetentionDays
	}
	if c.Aliases == nil {
		c.Aliases = map[string]string{}
	}
}

func (c *Config) applyEnvOverrides() {
	if v := os.Getenv(EnvAccessKey); v != "" {
		c.Server.AccessKey = v
	}
}

func (c *Config) Validate() error {
	if _, _, err := net.SplitHostPort(c.Server.Bind); err != nil {
		return fmt.Errorf("invalid server.bind %q: %w", c.Server.Bind, err)
	}
	if err := c.validateKeys(); err != nil {
		return err
	}
	switch strings.ToLower(c.Server.LogLevel) {
	case "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("invalid server.log_level %q (want debug|info|warn|error)", c.Server.LogLevel)
	}
	if c.Server.ImageTimeout < 0 {
		return fmt.Errorf("invalid server.image_timeout %s (want a positive duration)", c.Server.ImageTimeout)
	}
	if days := c.Server.AttemptRetentionDays; days < 0 || days > maxAttemptRetentionDays {
		return fmt.Errorf("invalid server.attempt_retention_days %d (want 1 to %d)", days, maxAttemptRetentionDays)
	}
	if err := c.validateImageAliases(); err != nil {
		return err
	}
	for _, provider := range c.Alert.Paid {
		if !validPaidEntry(provider) {
			return fmt.Errorf("alert.paid: %q must be a provider name such as gemini-server, or %s/<channel>", provider, ImageProvider)
		}
	}
	for _, name := range c.StopOnEmpty {
		if _, ok := c.Aliases[name]; !ok {
			return fmt.Errorf("stop_on_empty: unknown alias %q", name)
		}
	}
	for name, value := range c.Aliases {
		if strings.TrimSpace(name) == "" {
			return errors.New("alias name must not be empty")
		}
		if strings.ContainsAny(name, " \t/,") {
			return fmt.Errorf("alias name %q must not contain space, tab, slash, or comma", name)
		}
		if err := modelspec.Validate(value); err != nil {
			return fmt.Errorf("alias %q: %w", name, err)
		}
	}
	return nil
}

func validPaidEntry(entry string) bool {
	if strings.TrimSpace(entry) == "" || strings.ContainsAny(entry, " \t,") {
		return false
	}
	if !strings.Contains(entry, "/") {
		return true
	}
	channel, ok := strings.CutPrefix(entry, ImageProvider+"/")
	return ok && channel != "" && !strings.Contains(channel, "/")
}

func (c *Config) validateImageAliases() error {
	for name, spec := range c.ImageAliases {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \t/,") {
			return fmt.Errorf("image_aliases name %q must be non-empty without space, tab, slash, or comma", name)
		}
		if _, clash := c.Aliases[name]; clash {
			return fmt.Errorf("image_aliases.%s is also a chat alias; each route needs its own name", name)
		}
		chain, err := modelspec.Parse(spec)
		if err != nil {
			return fmt.Errorf("image_aliases.%s: %w", name, err)
		}
		if len(chain.Legs) == 0 {
			return fmt.Errorf("image_aliases.%s: %q must name at least one leg", name, spec)
		}
		seen := make(map[string]bool, len(chain.Legs))
		for _, leg := range chain.Legs {
			if leg.Effort != "" {
				return fmt.Errorf("image_aliases.%s: an image model takes no %q effort", name, modelspec.EffortSeparator+leg.Effort)
			}
			if leg.Budget != 0 {
				return fmt.Errorf("image_aliases.%s: an image leg has no time budget; server.image_timeout bounds the request", name)
			}
			if id, ok := strings.CutPrefix(leg.Spec, ImageProvider+"/"); !ok || id == "" {
				return fmt.Errorf("image_aliases.%s: %q must be %s/<model>; only %s serves images", name, spec, ImageProvider, ImageProvider)
			}
			if seen[leg.Spec] {
				return fmt.Errorf("image_aliases.%s: duplicate leg %q (an image leg is never retried)", name, leg.Spec)
			}
			seen[leg.Spec] = true
		}
	}
	return nil
}

func (c *Config) validateKeys() error {
	if strings.TrimSpace(c.Server.AccessKey) == "" && len(c.Server.AccessKeys) == 0 {
		return errors.New("server.access_key or server.access_keys must be set in config (or via " + EnvAccessKey + ")")
	}
	if _, ok := c.Server.AccessKeys[DefaultKeyName]; ok && c.Server.AccessKey != "" {
		return fmt.Errorf("server.access_keys.%s clashes with server.access_key, which is logged as %q", DefaultKeyName, DefaultKeyName)
	}
	owner := map[string]string{}
	for name, key := range c.Keys() {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \t=") {
			return fmt.Errorf("server.access_keys name %q must be non-empty without space, tab, or '='", name)
		}
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("server.access_keys.%s must not be empty", name)
		}
		if other, ok := owner[key]; ok {
			return fmt.Errorf("server.access_keys: %s and %s share one key, so a request could not be told apart", min(name, other), max(name, other))
		}
		owner[key] = name
	}
	return nil
}

// AttemptRetention is server.attempt_retention_days as a duration.
func (c *Config) AttemptRetention() time.Duration {
	days := c.Server.AttemptRetentionDays
	if days == 0 {
		days = DefaultAttemptRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// Keys returns every accepted key by its name: server.access_keys plus
// server.access_key as DefaultKeyName.
func (c *Config) Keys() map[string]string {
	keys := make(map[string]string, len(c.Server.AccessKeys)+1)
	maps.Copy(keys, c.Server.AccessKeys)
	if c.Server.AccessKey != "" {
		keys[DefaultKeyName] = c.Server.AccessKey
	}
	return keys
}

// EnvFilePath returns the expanded env-file path.
func (c *Config) EnvFilePath() (string, error) {
	if c.Server.EnvFile == "" {
		return "", nil
	}
	return expandHome(c.Server.EnvFile)
}

// LoadEnvFile loads environment variables from the configured env file.
// Existing env vars are NOT overwritten — launchd or shell exports win.
// A missing file is an error: starting without provider keys fails every request later.
func (c *Config) LoadEnvFile() error {
	return c.loadEnvFile(false)
}

// ReloadEnvFile re-sources the env file with overwrite enabled, so rotated
// provider keys actually take effect on SIGHUP. Use only on reload, not
// initial boot (initial boot must let launchd/shell exports win).
func (c *Config) ReloadEnvFile() error {
	return c.loadEnvFile(true)
}

func (c *Config) loadEnvFile(overload bool) error {
	path, err := c.EnvFilePath()
	if err != nil {
		return err
	}
	if path == "" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("stat env file %s: %w", path, err)
	}
	loader := godotenv.Load
	if overload {
		loader = godotenv.Overload
	}
	if err := loader(path); err != nil {
		return fmt.Errorf("load env file %s: %w", path, err)
	}
	return nil
}

// ResolveModel returns the smolllm model string for an alias, or the input
// itself if no alias matches.
func (c *Config) ResolveModel(name string) string {
	if v, ok := c.Aliases[name]; ok {
		return v
	}
	return name
}

// ImageModels returns the ordered legs of an image alias. ok is false for any
// other name, chat aliases included.
func (c *Config) ImageModels(name string) (models []string, ok bool) {
	spec, ok := c.ImageAliases[name]
	if !ok {
		return nil, false
	}
	chain, err := modelspec.Parse(spec)
	if err != nil || len(chain.Legs) == 0 {
		return nil, false
	}
	models = make([]string, len(chain.Legs))
	for i, leg := range chain.Legs {
		models[i] = leg.Spec
	}
	return models, true
}

// ResolvePath picks the config file path: explicit > env > default.
// Returns the expanded absolute path.
func ResolvePath(explicit string) (string, error) {
	candidate := explicit
	if candidate == "" {
		candidate = os.Getenv(EnvConfigPath)
	}
	if candidate == "" {
		candidate = DefaultConfigPath
	}
	expanded, err := expandHome(candidate)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// Store holds the live config behind an atomic pointer. Readers (handlers,
// auth middleware) call Get() per request; SIGHUP calls Reload() to swap in
// a freshly-parsed Config without dropping connections.
//
// Bind is captured at listen time and CANNOT be hot-changed; Reload logs
// such drift back to the caller via the returned diff but keeps serving on
// the original address. Everything else (aliases, access_key, log_level,
// env_file path) is read fresh on every request.
type Store struct {
	path string
	cur  atomic.Pointer[Config]
}

// NewStore wraps an already-loaded Config. The path is remembered so Reload
// can re-read the same file.
func NewStore(path string, initial *Config) *Store {
	s := &Store{path: path}
	s.cur.Store(initial)
	return s
}

// Get returns the current config snapshot. Cheap; safe for hot paths.
func (s *Store) Get() *Config { return s.cur.Load() }

// Path returns the config file path used by Reload.
func (s *Store) Path() string { return s.path }

// Reload re-reads the config file, validates, and atomically swaps in the
// new snapshot. Returns (new, old, error). On error the current snapshot is
// retained and the caller can keep serving with stale config.
func (s *Store) Reload() (newCfg, oldCfg *Config, err error) {
	loaded, err := Load(s.path)
	if err != nil {
		return nil, s.cur.Load(), err
	}
	old := s.cur.Swap(loaded)
	return loaded, old, nil
}

func expandHome(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
