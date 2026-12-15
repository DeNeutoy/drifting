package syncer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/benbjohnson/litestream"
	lss3 "github.com/benbjohnson/litestream/s3"
)

// FetchOptions configures region/endpoint overrides for one-shot S3 DB downloads.
type FetchOptions struct {
	Region   string
	Endpoint string
}

// ParseS3URI parses an s3://bucket/key URI.
func ParseS3URI(raw string) (bucket, key string, ok bool) {
	if !strings.HasPrefix(raw, "s3://") {
		return "", "", false
	}
	rest := strings.TrimPrefix(raw, "s3://")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return "", "", false
	}
	bucket = rest[:slash]
	key = strings.TrimLeft(rest[slash+1:], "/")
	if key == "" {
		return "", "", false
	}
	return bucket, key, true
}

// NormalizeBucketAndPrefix accepts either a bare bucket name ("my-bucket") or an
// s3:// URI ("s3://my-bucket" or "s3://my-bucket/prefix/"), splitting out any embedded
// prefix when explicitPrefix is empty.
func NormalizeBucketAndPrefix(rawBucket, explicitPrefix string) (bucket, prefix string) {
	b := strings.TrimSpace(rawBucket)
	p := strings.Trim(strings.TrimSpace(explicitPrefix), "/")
	if strings.HasPrefix(b, "s3://") {
		rest := strings.TrimPrefix(b, "s3://")
		rest = strings.Trim(rest, "/")
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			bucket = rest[:slash]
			if p == "" {
				p = strings.Trim(rest[slash+1:], "/")
			}
		} else {
			bucket = rest
		}
		return bucket, p
	}
	return strings.Trim(b, "/"), p
}

// ResolveS3Targets determines the finalized S3 object key and optional Litestream live replica path
// for an s3://bucket/<key> URI. It supports:
//   - s3://bucket/prefix/trace.db       -> finalized key + live fallback (prefix/live/trace.db)
//   - s3://bucket/prefix/live/trace.db  -> live-only Litestream restore
//   - s3://bucket/prefix/               -> finalized prefix/trace.db + live fallback (prefix/live/trace.db)
//   - s3://bucket/custom/file.db        -> direct object download only
func ResolveS3Targets(key string) (finalKey, liveKey string) {
	clean := strings.Trim(key, "/")
	if clean == "" {
		return "", ""
	}
	if strings.HasSuffix(clean, "/live/trace.db") || clean == "live/trace.db" {
		return "", clean
	}
	if strings.HasSuffix(clean, "/live") || clean == "live" {
		return "", path.Join(clean, "trace.db")
	}
	if strings.HasSuffix(clean, "/trace.db") || clean == "trace.db" {
		dir := path.Dir(clean)
		if dir == "." {
			return clean, "live/trace.db"
		}
		return clean, path.Join(dir, "live", "trace.db")
	}
	if strings.HasSuffix(clean, ".db") {
		return clean, ""
	}
	// Treat as a run prefix directory (e.g. sessions/<session>/<run>).
	return path.Join(clean, "trace.db"), path.Join(clean, "live", "trace.db")
}

// FetchS3DB downloads a finalized trace.db from S3 (or performs a one-shot Litestream restore
// if the run is still live) into a temporary directory, returning the local DB path and a cleanup func.
func FetchS3DB(ctx context.Context, rawURI string, opts FetchOptions) (string, func(), error) {
	bucket, key, ok := ParseS3URI(rawURI)
	if !ok {
		return "", nil, fmt.Errorf("invalid S3 URI %q (expected s3://<bucket>/<key>)", rawURI)
	}

	finalKey, liveKey := ResolveS3Targets(key)
	tmpDir, err := os.MkdirTemp("", "drifting-s3-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	localDB := filepath.Join(tmpDir, "trace.db")

	var finalErr error
	if finalKey != "" {
		client, err := newS3Client(ctx, opts.Region, opts.Endpoint)
		if err != nil {
			cleanup()
			return "", nil, err
		}
		if err := downloadS3File(ctx, client, bucket, finalKey, localDB); err == nil {
			return localDB, cleanup, nil
		} else {
			finalErr = err
		}
	}

	if liveKey != "" {
		if err := restoreLitestreamOnce(ctx, bucket, liveKey, opts.Region, opts.Endpoint, localDB); err == nil {
			return localDB, cleanup, nil
		} else if finalErr != nil {
			cleanup()
			return "", nil, fmt.Errorf("fetch %s failed (finalized %s: %v; live restore %s: %v)", rawURI, finalKey, finalErr, liveKey, err)
		} else {
			cleanup()
			return "", nil, fmt.Errorf("restore live stream s3://%s/%s: %w", bucket, liveKey, err)
		}
	}

	cleanup()
	return "", nil, fmt.Errorf("download s3://%s/%s: %w", bucket, finalKey, finalErr)
}

func newS3Client(ctx context.Context, region, endpoint string) (*s3.Client, error) {
	loadOpts := []func(*awsconfig.LoadOptions) error{}
	if region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		}
	}), nil
}

func downloadS3File(ctx context.Context, client *s3.Client, bucket, key, dstPath string) error {
	resp, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	f, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		_ = os.Remove(dstPath)
		return err
	}
	return f.Close()
}

func restoreLitestreamOnce(ctx context.Context, bucket, liveKey, region, endpoint, dstPath string) error {
	client := lss3.NewReplicaClient()
	client.Bucket = bucket
	client.Path = liveKey
	client.Region = region
	if endpoint != "" {
		client.Endpoint = endpoint
		client.ForcePathStyle = true
	}

	replica := litestream.NewReplicaWithClient(nil, client)
	opt := litestream.NewRestoreOptions()
	opt.OutputPath = dstPath
	opt.Follow = false
	return replica.Restore(ctx, opt)
}
