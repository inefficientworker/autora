package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config holds the full application configuration loaded from JSON.
type Config struct {
	Telegram TelegramConfig        `json:"telegram"`
	Database DatabaseConfig        `json:"database"`
	Timezone string                `json:"timezone"`
	LogLevel string                `json:"log_level"`
	Profiles map[string]OCIProfile `json:"profiles"`

	location *time.Location
}

// TelegramConfig configures the Telegram Bot client and access control.
type TelegramConfig struct {
	Token          string  `json:"token"`
	AllowedUserIDs []int64 `json:"allowed_user_ids"`
	ProxyURL       string  `json:"proxy_url"`
}

// DatabaseConfig configures SQLite persistence.
type DatabaseConfig struct {
	Path string `json:"path"`
}

// OCIProfile defines credentials and defaults for one Oracle Cloud account/region.
type OCIProfile struct {
	// Option 1: standard OCI config file (~/.oci/config)
	ConfigFile  string `json:"config_file"`
	ProfileName string `json:"profile_name"`

	// Option 2: inline credentials
	TenancyOCID    string `json:"tenancy_ocid"`
	UserOCID       string `json:"user_ocid"`
	Fingerprint    string `json:"fingerprint"`
	Region         string `json:"region"`
	PrivateKeyPath string `json:"private_key_path"`
	Passphrase     string `json:"passphrase"`

	// Optional profile defaults used by the bot wizard
	CompartmentOCID          string `json:"compartment_ocid"`
	DefaultSubnetOCID        string `json:"default_subnet_ocid"`
	DefaultSSHAuthorizedKeys string `json:"default_ssh_authorized_keys"`
}

// Load reads, expands, applies defaults to, and validates a JSON configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", path, err)
	}
	return Parse(data)
}

// Parse unmarshals JSON bytes, applies defaults, resolves paths, and validates Config.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config json: %w", err)
	}
	if err := cfg.normalizeAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Location returns the resolved *time.Location for this configuration.
func (c *Config) Location() *time.Location {
	if c.location != nil {
		return c.location
	}
	return time.Local
}

// SlogLevel converts LogLevel string into slog.Level.
func (c *Config) SlogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func (c *Config) normalizeAndValidate() error {
	c.Telegram.Token = strings.TrimSpace(c.Telegram.Token)
	if c.Telegram.Token == "" {
		return errors.New("config: telegram.token is required")
	}
	if len(c.Telegram.AllowedUserIDs) == 0 {
		return errors.New("config: telegram.allowed_user_ids must contain at least one user ID")
	}
	for _, id := range c.Telegram.AllowedUserIDs {
		if id <= 0 {
			return fmt.Errorf("config: invalid telegram.allowed_user_ids entry %d", id)
		}
	}

	c.Telegram.ProxyURL = strings.TrimSpace(c.Telegram.ProxyURL)
	if c.Telegram.ProxyURL != "" {
		u, err := url.Parse(c.Telegram.ProxyURL)
		if err != nil {
			return fmt.Errorf("config: invalid telegram.proxy_url: %w", err)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return fmt.Errorf("config: unsupported proxy scheme %q (expected http, https, socks5, socks5h)", u.Scheme)
		}
		if u.Host == "" {
			return errors.New("config: telegram.proxy_url must include host")
		}
	}

	c.Database.Path = strings.TrimSpace(c.Database.Path)
	if c.Database.Path == "" {
		c.Database.Path = "./autora.db"
	} else {
		expanded, err := ExpandPath(c.Database.Path)
		if err != nil {
			return fmt.Errorf("config: expanding database.path: %w", err)
		}
		c.Database.Path = expanded
	}

	c.Timezone = strings.TrimSpace(c.Timezone)
	if c.Timezone == "" {
		c.Timezone = "Local"
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return fmt.Errorf("config: invalid timezone %q: %w", c.Timezone, err)
	}
	c.location = loc

	c.LogLevel = strings.ToLower(strings.TrimSpace(c.LogLevel))
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: invalid log_level %q (must be debug, info, warn, or error)", c.LogLevel)
	}

	if len(c.Profiles) == 0 {
		return errors.New("config: profiles must define at least one OCI profile")
	}

	normalized := make(map[string]OCIProfile, len(c.Profiles))
	for name, prof := range c.Profiles {
		cleanName := strings.TrimSpace(name)
		if cleanName == "" {
			return errors.New("config: profile name cannot be empty")
		}
		if err := prof.normalizeAndValidate(cleanName); err != nil {
			return err
		}
		normalized[cleanName] = prof
	}
	c.Profiles = normalized

	return nil
}

func (p *OCIProfile) normalizeAndValidate(name string) error {
	p.ConfigFile = strings.TrimSpace(p.ConfigFile)
	p.ProfileName = strings.TrimSpace(p.ProfileName)
	p.TenancyOCID = strings.TrimSpace(p.TenancyOCID)
	p.UserOCID = strings.TrimSpace(p.UserOCID)
	p.Fingerprint = strings.TrimSpace(p.Fingerprint)
	p.Region = strings.TrimSpace(p.Region)
	p.PrivateKeyPath = strings.TrimSpace(p.PrivateKeyPath)
	p.CompartmentOCID = strings.TrimSpace(p.CompartmentOCID)
	p.DefaultSubnetOCID = strings.TrimSpace(p.DefaultSubnetOCID)
	p.DefaultSSHAuthorizedKeys = strings.TrimSpace(p.DefaultSSHAuthorizedKeys)

	if p.ConfigFile != "" {
		expanded, err := ExpandPath(p.ConfigFile)
		if err != nil {
			return fmt.Errorf("config: profile %q expanding config_file: %w", name, err)
		}
		p.ConfigFile = expanded
		if p.ProfileName == "" {
			p.ProfileName = "DEFAULT"
		}
	} else {
		var missing []string
		if p.TenancyOCID == "" {
			missing = append(missing, "tenancy_ocid")
		}
		if p.UserOCID == "" {
			missing = append(missing, "user_ocid")
		}
		if p.Fingerprint == "" {
			missing = append(missing, "fingerprint")
		}
		if p.Region == "" {
			missing = append(missing, "region")
		}
		if p.PrivateKeyPath == "" {
			missing = append(missing, "private_key_path")
		}
		if len(missing) > 0 {
			return fmt.Errorf("config: profile %q must set config_file or inline credentials (missing: %s)", name, strings.Join(missing, ", "))
		}
		expanded, err := ExpandPath(p.PrivateKeyPath)
		if err != nil {
			return fmt.Errorf("config: profile %q expanding private_key_path: %w", name, err)
		}
		p.PrivateKeyPath = expanded
		if p.CompartmentOCID == "" {
			p.CompartmentOCID = p.TenancyOCID
		}
	}

	if p.DefaultSSHAuthorizedKeys != "" {
		resolved, err := ResolveSSHAuthorizedKeys(p.DefaultSSHAuthorizedKeys)
		if err != nil {
			return fmt.Errorf("config: profile %q default_ssh_authorized_keys: %w", name, err)
		}
		p.DefaultSSHAuthorizedKeys = resolved
	}

	return nil
}

// ExpandPath expands a leading "~/" to the current user's home directory.
func ExpandPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("getting user home dir: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

// ResolveSSHAuthorizedKeys accepts either raw SSH public key content or a file path
// (including "~/...") and returns the trimmed public key string.
func ResolveSSHAuthorizedKeys(val string) (string, error) {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return "", nil
	}
	if looksLikeSSHPublicKey(trimmed) {
		return trimmed, nil
	}

	expanded, err := ExpandPath(trimmed)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return "", fmt.Errorf("reading ssh key file %s: %w", expanded, err)
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("ssh key file %s is empty", expanded)
	}
	return key, nil
}

func looksLikeSSHPublicKey(s string) bool {
	prefixes := []string{"ssh-", "ecdsa-", "sk-ssh-", "sk-ecdsa-"}
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return strings.Contains(s, "\n")
}
