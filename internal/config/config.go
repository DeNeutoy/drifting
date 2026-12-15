package config

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DeNeutoy/drifting/internal/store"
)

// Config holds driftingd storage and runtime settings.
type Config struct {
	StorageType    string
	Bucket         string
	Region         string
	Prefix         string
	Endpoint       string
	OTLPAddr       string
	SessionTimeout time.Duration
}

// DefaultConfig returns sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Prefix:         "sessions",
		OTLPAddr:       "127.0.0.1:4318",
		SessionTimeout: 2 * time.Minute,
	}
}

// DefaultConfigPath returns ~/.drifting/config.yaml.
func DefaultConfigPath() string {
	return filepath.Join(store.DefaultBaseDir(), "config.yaml")
}

// LoadFile reads config from YAML file (if present) without applying env overrides.
func LoadFile(path string) (*Config, error) {
	cfg := DefaultConfig()

	if data, err := os.ReadFile(path); err == nil {
		parseSimpleYAML(string(data), cfg)
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	cfg.Prefix = strings.Trim(cfg.Prefix, "/")
	if cfg.Prefix == "" {
		cfg.Prefix = "sessions"
	}
	return cfg, nil
}

// FormatYAML renders cfg as a clean, human-readable config.yaml document.
func FormatYAML(cfg *Config) string {
	var b strings.Builder
	if cfg.Bucket != "" {
		storageType := cfg.StorageType
		if storageType == "" {
			storageType = "s3"
		}
		prefix := strings.Trim(cfg.Prefix, "/")
		if prefix == "" {
			prefix = "sessions"
		}
		b.WriteString("storage:\n")
		b.WriteString("  type: " + storageType + "\n")
		b.WriteString("  bucket: " + cfg.Bucket + "\n")
		if cfg.Region != "" {
			b.WriteString("  region: " + cfg.Region + "\n")
		}
		b.WriteString("  prefix: " + prefix + "\n")
		if cfg.Endpoint != "" {
			b.WriteString("  endpoint: " + cfg.Endpoint + "\n")
		}
	} else {
		b.WriteString("# Local-only mode (run `drifting configure` to add an S3 bucket)\n")
	}

	if cfg.OTLPAddr != "" {
		b.WriteString("otlp_addr: " + cfg.OTLPAddr + "\n")
	}
	if cfg.SessionTimeout > 0 {
		b.WriteString("session_timeout: " + formatDuration(cfg.SessionTimeout) + "\n")
	}
	return b.String()
}

// Save writes cfg to path atomically, creating parent directories if needed.
func Save(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(FormatYAML(cfg)), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func formatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		return strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m0s") {
		return strings.TrimSuffix(s, "0m0s")
	}
	return s
}

// Load reads config from YAML file (if present) and applies environment variable overrides.
func Load(path string) (*Config, error) {
	cfg, err := LoadFile(path)
	if err != nil {
		return nil, err
	}

	if v := os.Getenv("DRIFTING_S3_BUCKET"); v != "" {
		cfg.Bucket = v
		if cfg.StorageType == "" {
			cfg.StorageType = "s3"
		}
	}
	if v := os.Getenv("DRIFTING_S3_REGION"); v != "" {
		cfg.Region = v
	}
	if v := os.Getenv("DRIFTING_S3_PREFIX"); v != "" {
		cfg.Prefix = v
	}
	if v := os.Getenv("DRIFTING_S3_ENDPOINT"); v != "" {
		cfg.Endpoint = v
	}
	if v := os.Getenv("DRIFTING_OTLP_ADDR"); v != "" {
		cfg.OTLPAddr = v
	}
	if v := os.Getenv("DRIFTING_SESSION_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.SessionTimeout = d
		}
	}

	cfg.Prefix = strings.Trim(cfg.Prefix, "/")
	if cfg.Prefix == "" {
		cfg.Prefix = "sessions"
	}
	return cfg, nil
}

func parseSimpleYAML(content string, cfg *Config) {
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		val = strings.Trim(val, `"'`)
		if val == "" {
			continue
		}
		switch key {
		case "type":
			cfg.StorageType = val
		case "bucket":
			cfg.Bucket = val
		case "region":
			cfg.Region = val
		case "prefix":
			cfg.Prefix = val
		case "endpoint":
			cfg.Endpoint = val
		case "otlp_addr":
			cfg.OTLPAddr = val
		case "session_timeout":
			if d, err := time.ParseDuration(val); err == nil && d > 0 {
				cfg.SessionTimeout = d
			}
		}
	}
}
