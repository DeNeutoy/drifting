package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/DeNeutoy/drifting/internal/config"
	"github.com/DeNeutoy/drifting/internal/syncer"
)

func runConfigure(args []string) error {
	// Support `drifting configure show` as a friendly shorthand for `--show`.
	if len(args) > 0 && args[0] == "show" {
		args = append([]string{"--show"}, args[1:]...)
	}

	fs := flag.NewFlagSet("configure", flag.ExitOnError)
	setSubcommandUsage(fs,
		"drifting configure [show] [OPTIONS]",
		"Configure ~/.drifting/config.yaml interactively or inspect effective settings",
	)
	cfgPath := fs.String("path", config.DefaultConfigPath(), "path to config.yaml")
	show := fs.Bool("show", false, "print current effective configuration and exit")
	localOnly := fs.Bool("local", false, "configure local-only mode (clears S3 bucket)")
	bucket := fs.String("bucket", "", "S3 bucket name for live streaming & uploads")
	region := fs.String("region", "", "AWS region (e.g. us-east-1)")
	prefix := fs.String("prefix", "", "S3 key prefix (default: sessions)")
	endpoint := fs.String("endpoint", "", "custom S3 endpoint URL (for R2/MinIO)")
	otlpAddr := fs.String("otlp-addr", "", "daemon OTLP/HTTP listen address")
	sessionTimeout := fs.Duration("session-timeout", 0, "daemon inactivity timeout (e.g. 2m)")
	_ = fs.Parse(args)

	if *show {
		return printEffectiveConfig(os.Stdout, *cfgPath)
	}

	cfg, err := config.LoadFile(*cfgPath)
	if err != nil {
		return fmt.Errorf("load %s: %w", *cfgPath, err)
	}

	// Non-interactive mode when any config-setting flag was explicitly passed.
	hasFlags := *localOnly || *bucket != "" || *region != "" || *prefix != "" ||
		*endpoint != "" || *otlpAddr != "" || *sessionTimeout > 0

	if hasFlags {
		if *localOnly {
			cfg.StorageType = ""
			cfg.Bucket = ""
			cfg.Region = ""
			cfg.Endpoint = ""
		}
		if *bucket != "" {
			normBucket, normPrefix := syncer.NormalizeBucketAndPrefix(*bucket, *prefix)
			cfg.StorageType = "s3"
			cfg.Bucket = normBucket
			if normPrefix != "" {
				cfg.Prefix = normPrefix
			}
		}
		if *region != "" {
			cfg.Region = strings.TrimSpace(*region)
		}
		if *prefix != "" {
			cfg.Prefix = strings.Trim(strings.TrimSpace(*prefix), "/")
		}
		if *endpoint != "" {
			cfg.Endpoint = strings.TrimSpace(*endpoint)
		}
		if *otlpAddr != "" {
			cfg.OTLPAddr = strings.TrimSpace(*otlpAddr)
		}
		if *sessionTimeout > 0 {
			cfg.SessionTimeout = *sessionTimeout
		}
	} else {
		if err := promptConfigInteractive(os.Stdin, os.Stdout, *cfgPath, cfg); err != nil {
			return err
		}
	}

	if err := config.Save(*cfgPath, cfg); err != nil {
		return fmt.Errorf("write %s: %w", *cfgPath, err)
	}

	fmt.Printf("\nSaved %s:\n\n%s", *cfgPath, config.FormatYAML(cfg))
	if cfg.Bucket != "" {
		fmt.Println("\nAWS credentials are loaded automatically from ~/.aws or AWS_* environment variables.")
	}
	return nil
}

func printEffectiveConfig(w io.Writer, path string) error {
	exists := "not found (using defaults)"
	if _, err := os.Stat(path); err == nil {
		exists = "exists"
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "Config file: %s (%s)\n\n", path, exists)
	if cfg.Bucket != "" {
		fmt.Fprintf(w, "Storage:         s3://%s/%s\n", cfg.Bucket, cfg.Prefix)
		if cfg.Region != "" {
			fmt.Fprintf(w, "Region:          %s\n", cfg.Region)
		}
		if cfg.Endpoint != "" {
			fmt.Fprintf(w, "Endpoint:        %s\n", cfg.Endpoint)
		}
	} else {
		fmt.Fprintln(w, "Storage:         local-only")
	}
	fmt.Fprintf(w, "OTLP address:    %s\n", cfg.OTLPAddr)
	fmt.Fprintf(w, "Session timeout: %s\n", cfg.SessionTimeout)
	return nil
}

func promptConfigInteractive(r io.Reader, w io.Writer, path string, cfg *config.Config) error {
	br := bufio.NewReader(r)
	fmt.Fprintf(w, "Configuring %s\n", path)
	fmt.Fprintln(w, "Press Enter to keep the [default], or enter '-' to clear an optional value.")
	fmt.Fprintln(w)

	bucket, err := promptField(br, w, "S3 bucket (blank for local-only)", cfg.Bucket, true)
	if err != nil {
		return err
	}
	normBucket, embeddedPrefix := syncer.NormalizeBucketAndPrefix(bucket, "")
	cfg.Bucket = normBucket
	if embeddedPrefix != "" {
		cfg.Prefix = embeddedPrefix
	}

	if cfg.Bucket != "" {
		cfg.StorageType = "s3"
		defaultRegion := cfg.Region
		if defaultRegion == "" {
			defaultRegion = "us-east-1"
		}
		cfg.Region, err = promptField(br, w, "AWS region", defaultRegion, false)
		if err != nil {
			return err
		}

		defaultPrefix := cfg.Prefix
		if defaultPrefix == "" {
			defaultPrefix = "sessions"
		}
		prefix, err := promptField(br, w, "S3 key prefix", defaultPrefix, false)
		if err != nil {
			return err
		}
		cfg.Prefix = strings.Trim(prefix, "/")

		cfg.Endpoint, err = promptField(br, w, "Custom S3 endpoint for R2/MinIO (optional)", cfg.Endpoint, true)
		if err != nil {
			return err
		}
	} else {
		cfg.StorageType = ""
		cfg.Region = ""
		cfg.Endpoint = ""
	}

	defaultAddr := cfg.OTLPAddr
	if defaultAddr == "" {
		defaultAddr = "127.0.0.1:4318"
	}
	cfg.OTLPAddr, err = promptField(br, w, "Daemon OTLP listen address", defaultAddr, false)
	if err != nil {
		return err
	}

	defaultTimeout := cfg.SessionTimeout
	if defaultTimeout <= 0 {
		defaultTimeout = 2 * time.Minute
	}
	for {
		rawTimeout, err := promptField(br, w, "Daemon session timeout", defaultTimeout.String(), false)
		if err != nil {
			return err
		}
		d, err := time.ParseDuration(rawTimeout)
		if err == nil && d > 0 {
			cfg.SessionTimeout = d
			break
		}
		fmt.Fprintf(w, "  Invalid duration %q (examples: 30s, 2m, 10m). Try again.\n", rawTimeout)
	}

	return nil
}

func promptField(br *bufio.Reader, w io.Writer, label, current string, allowClear bool) (string, error) {
	if current != "" {
		fmt.Fprintf(w, "%s [%s]: ", label, current)
	} else {
		fmt.Fprintf(w, "%s: ", label)
	}

	line, err := br.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return current, nil
	}
	if allowClear && val == "-" {
		return "", nil
	}
	return val, nil
}
