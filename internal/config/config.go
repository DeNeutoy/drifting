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

// Load reads config from YAML file (if present) and applies environment variable overrides.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	if data, err := os.ReadFile(path); err == nil {
		parseSimpleYAML(string(data), cfg)
	} else if !os.IsNotExist(err) {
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
