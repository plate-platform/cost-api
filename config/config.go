package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Auth     AuthConfig     `yaml:"auth"`
	Database DatabaseConfig `yaml:"database"`
}

type ServerConfig struct {
	Port int    `yaml:"port"`
	Host string `yaml:"host"`
	// CORSOrigins is a comma-separated allowlist for the dashboard's browser
	// origin (e.g. "http://localhost:3000,http://localhost:3008"). Falls back
	// to a localhost dev allowlist when empty. Use "*" for permissive dev
	// only — never ship that to prod. Override with COST_API_CORS_ORIGINS.
	CORSOrigins string `yaml:"cors_origins"`
}

type AuthConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Provider   string `yaml:"provider"`
	JWKSURL    string `yaml:"jwks_url"`
	Issuer     string `yaml:"issuer"`
	Audience   string `yaml:"audience"`
	HMACSecret string `yaml:"hmac_secret"`
	SkipVerify bool   `yaml:"skip_verify"`
	// AdminRole is the role claim required for direct (non-S2S) calls to cost-api.
	// Per plan §12.3 / §16: cost-api is domain-authorization-naïve but still
	// gates direct browser access to platform-admin. Set via COST_API_ADMIN_ROLE.
	AdminRole string `yaml:"admin_role"`
	// ServiceToServiceTokens is a comma-separated list of accepted S2S bearer tokens
	// for calls from assure-api / ai-chat-api etc. (POST /usage/events and proxied GETs).
	// In production these come from K8s secrets; locally from env vars.
	ServiceToServiceTokens string `yaml:"s2s_tokens"`
}

type DatabaseConfig struct {
	// PostgresDSN: standard URL, e.g. postgres://user:pass@host:5432/cost?sslmode=disable
	PostgresDSN string `yaml:"postgres_dsn"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	expanded := os.ExpandEnv(string(data))

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, err
	}

	// Overlay config.local.yaml (gitignored) when it sits next to config.yaml.
	// Used to keep local DSN, Authentik credentials, and dev-only settings
	// out of the committed config.yaml. The overlay is non-destructive — only
	// non-zero fields in the local file replace the base config.
	if err := mergeLocalOverlay(path, &cfg); err != nil {
		return nil, fmt.Errorf("merge config.local.yaml: %w", err)
	}

	applyEnvOverrides(&cfg)
	applyDefaults(&cfg)
	return &cfg, nil
}

// mergeLocalOverlay reads config.local.yaml (in the same dir as path) and
// unmarshals it on top of cfg. Missing file is not an error. Empty/zero
// fields in the local file leave cfg unchanged because yaml.Unmarshal only
// writes fields present in the input.
func mergeLocalOverlay(basePath string, cfg *Config) error {
	dir := filepath.Dir(basePath)
	localPath := filepath.Join(dir, "config.local.yaml")
	data, err := os.ReadFile(localPath) //nolint:gosec
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	expanded := os.ExpandEnv(string(data))
	return yaml.Unmarshal([]byte(expanded), cfg)
}

func DefaultConfig() *Config {
	cfg := &Config{
		Server: ServerConfig{
			Port: 8090,
			Host: "0.0.0.0",
		},
	}
	applyEnvOverrides(cfg)
	applyDefaults(cfg)
	return cfg
}

func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("AUTH_ENABLED"); v != "" {
		cfg.Auth.Enabled = isTrue(v)
	}
	if v := os.Getenv("AUTH_PROVIDER"); v != "" {
		cfg.Auth.Provider = v
	}
	if v := os.Getenv("AUTH_JWKS_URL"); v != "" {
		cfg.Auth.JWKSURL = v
	}
	if v := os.Getenv("AUTH_ISSUER"); v != "" {
		cfg.Auth.Issuer = v
	}
	if v := os.Getenv("AUTH_AUDIENCE"); v != "" {
		cfg.Auth.Audience = v
	}
	if v := os.Getenv("AUTH_HMAC_SECRET"); v != "" {
		cfg.Auth.HMACSecret = v
	}
	if v := os.Getenv("AUTH_SKIP_VERIFY"); v != "" {
		cfg.Auth.SkipVerify = isTrue(v)
	}
	if v := os.Getenv("COST_API_ADMIN_ROLE"); v != "" {
		cfg.Auth.AdminRole = v
	}
	if v := os.Getenv("COST_API_S2S_TOKENS"); v != "" {
		cfg.Auth.ServiceToServiceTokens = v
	}
	if v := os.Getenv("POSTGRES_DSN"); v != "" {
		cfg.Database.PostgresDSN = v
	} else if v := os.Getenv("DATABASE_URL"); v != "" {
		cfg.Database.PostgresDSN = v
	}
	if v := os.Getenv("COST_API_CORS_ORIGINS"); v != "" {
		cfg.Server.CORSOrigins = v
	}
}

func applyDefaults(cfg *Config) {
	if cfg.Auth.AdminRole == "" {
		cfg.Auth.AdminRole = "platform-admin"
	}
	if cfg.Server.Host == "" {
		cfg.Server.Host = "0.0.0.0"
	}
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8090
	}
}

func isTrue(s string) bool {
	return s == "true" || s == "TRUE" || s == "1"
}
