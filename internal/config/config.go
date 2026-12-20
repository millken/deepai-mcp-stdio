package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server          ServerConfig   `yaml:"server"`
	OAuth           OAuthConfig    `yaml:"oauth"`
	TrustLocal      bool           `yaml:"trust_local"`
	Log             LogConfig      `yaml:"log"`
	Bash            BashConfig     `yaml:"bash"`
	Workflow        WorkflowConfig `yaml:"workflow"`
	ScrubSecretEnvs []string       `yaml:"scrub_secret_envs"`
	DefaultDir      string         `yaml:"default_dir"`
}

type WorkflowConfig struct {
	DefaultProvider string               `yaml:"default_provider"`
	ProviderOrder   []string             `yaml:"provider_order"`
	MaxDepth        int                  `yaml:"max_depth"`
	Notify          WorkflowNotifyConfig `yaml:"notify"`
}

type WorkflowNotifyConfig struct {
	Enabled       bool   `yaml:"enabled"`
	To            string `yaml:"to"`
	From          string `yaml:"from"`
	SMTPHost      string `yaml:"smtp_host"`
	SMTPPort      int    `yaml:"smtp_port"`
	SMTPUser      string `yaml:"smtp_user"`
	PasswordEnv   string `yaml:"password_env"`
	ProxyURL      string `yaml:"proxy_url"`
	OnlyOnFailure bool   `yaml:"only_on_failure"`
}

type BashConfig struct {
	DefaultTimeout time.Duration `yaml:"default_timeout"`
	MaxTimeout     time.Duration `yaml:"max_timeout"`
	MaxTaskRuntime time.Duration `yaml:"max_task_runtime"`
	TaskLogDir     string        `yaml:"task_log_dir"`
}

type ServerConfig struct {
	Listen         string `yaml:"listen"`
	PublicBaseURL  string `yaml:"public_base_url"`
	MaxOutputBytes int    `yaml:"max_output_bytes"`
	ContextWindow  int    `yaml:"context_window"`
}

type OAuthConfig struct {
	DBPath                  string        `yaml:"db_path"`
	AccessTokenTTL          time.Duration `yaml:"access_token_ttl"`
	RefreshTokenTTL         time.Duration `yaml:"refresh_token_ttl"`
	AuthCodeTTL             time.Duration `yaml:"auth_code_ttl"`
	Username                string        `yaml:"username"`
	PasswordHashEnv         string        `yaml:"password_hash_env"`
	TOTPSecretEnv           string        `yaml:"totp_secret_env"`
	AllowedRedirectPrefixes []string      `yaml:"allowed_redirect_prefixes"`
}

type LogConfig struct {
	ToolCallsFile string `yaml:"tool_calls_file"`
}

func Load(path string) (*Config, error) {
	return load(path, true)
}

func LoadForStdio(path string) (*Config, error) {
	return load(path, false)
}

func load(path string, requirePublicURL bool) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.normalizeAndValidate(requirePublicURL); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) normalizeAndValidate(requirePublicURL bool) error {
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = "127.0.0.1:8443"
	}
	c.Server.PublicBaseURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicBaseURL), "/")
	if requirePublicURL && c.Server.PublicBaseURL == "" {
		return errors.New("server.public_base_url is required")
	}
	if c.Server.MaxOutputBytes <= 0 {
		c.Server.MaxOutputBytes = 50 * 1024
	}
	if c.Server.ContextWindow <= 0 {
		c.Server.ContextWindow = 128000
	}

	if strings.TrimSpace(c.OAuth.DBPath) == "" {
		c.OAuth.DBPath = "./state.db"
	}
	if c.OAuth.AccessTokenTTL <= 0 {
		c.OAuth.AccessTokenTTL = time.Hour
	}
	if c.OAuth.RefreshTokenTTL <= 0 {
		c.OAuth.RefreshTokenTTL = 30 * 24 * time.Hour
	}
	if c.OAuth.AuthCodeTTL <= 0 {
		c.OAuth.AuthCodeTTL = 60 * time.Second
	}
	if strings.TrimSpace(c.OAuth.Username) == "" {
		c.OAuth.Username = "admin"
	}
	if len(c.OAuth.AllowedRedirectPrefixes) == 0 {
		c.OAuth.AllowedRedirectPrefixes = []string{
			"https://oauth-redirect.googleusercontent.com/r/",
			"https://oauth-redirect.googleusercontent.com/a/",
			"https://oauth-redirect-sandbox.googleusercontent.com/r/",
			"https://oauth-redirect-sandbox.googleusercontent.com/a/",
			"https://oauth-redirect-test.googleusercontent.com/r/",
			"https://oauth-redirect-test.googleusercontent.com/a/",
		}
	}

	c.DefaultDir = ExpandHome(strings.TrimSpace(c.DefaultDir))
	if c.DefaultDir != "" {
		absDir, err := filepath.Abs(c.DefaultDir)
		if err != nil {
			return fmt.Errorf("default_dir: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(absDir); err == nil {
			absDir = resolved
		}
		c.DefaultDir = absDir
	}

	c.Log.ToolCallsFile = ExpandHome(strings.TrimSpace(c.Log.ToolCallsFile))
	if c.Bash.DefaultTimeout <= 0 {
		c.Bash.DefaultTimeout = 30 * time.Second
	}
	if c.Bash.MaxTimeout <= 0 {
		c.Bash.MaxTimeout = 300 * time.Second
	}
	if c.Bash.DefaultTimeout > c.Bash.MaxTimeout {
		c.Bash.DefaultTimeout = c.Bash.MaxTimeout
	}
	if c.Bash.MaxTaskRuntime <= 0 {
		c.Bash.MaxTaskRuntime = 30 * time.Minute
	}
	c.Bash.TaskLogDir = ExpandHome(strings.TrimSpace(c.Bash.TaskLogDir))
	c.Workflow.DefaultProvider = strings.TrimSpace(strings.ToLower(c.Workflow.DefaultProvider))
	if c.Workflow.MaxDepth <= 0 {
		c.Workflow.MaxDepth = 2
	}
	return nil
}

func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
