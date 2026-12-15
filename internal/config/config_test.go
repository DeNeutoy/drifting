package config

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSaveAndLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")

	want := &Config{
		StorageType:    "s3",
		Bucket:         "my-traces",
		Region:         "us-west-2",
		Prefix:         "evals/prod",
		Endpoint:       "https://r2.example.com",
		OTLPAddr:       "127.0.0.1:4319",
		SessionTimeout: 5 * time.Minute,
	}
	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if got.StorageType != want.StorageType ||
		got.Bucket != want.Bucket ||
		got.Region != want.Region ||
		got.Prefix != want.Prefix ||
		got.Endpoint != want.Endpoint ||
		got.OTLPAddr != want.OTLPAddr ||
		got.SessionTimeout != want.SessionTimeout {
		t.Fatalf("round-trip mismatch:\n got=%+v\nwant=%+v", got, want)
	}
}

func TestSaveLocalOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")

	want := &Config{
		OTLPAddr:       "127.0.0.1:4318",
		SessionTimeout: 2 * time.Minute,
	}
	if err := Save(path, want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if got.Bucket != "" || got.OTLPAddr != "127.0.0.1:4318" || got.SessionTimeout != 2*time.Minute {
		t.Fatalf("unexpected local-only config: %+v", got)
	}
}
