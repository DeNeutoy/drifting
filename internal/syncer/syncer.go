package syncer

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/benbjohnson/litestream"
	lss3 "github.com/benbjohnson/litestream/s3"
)

type runState int

const (
	stateFollowing runState = iota
	stateDone
)

type trackedRun struct {
	state  runState
	cancel context.CancelFunc
}

// Options configures an S3 Syncer for the <prefix>/<session_id>/<run_id>/ layout.
type Options struct {
	Bucket        string
	Region        string
	Prefix        string
	Endpoint      string
	LocalDir      string
	SessionFilter string // optional: sync only runs in this session
	RunFilter     string // optional: sync only this run ID
	PollInterval  time.Duration
}

// Syncer discovers runs on S3 and syncs them locally:
//   - Live runs use Litestream Follow mode on <prefix>/<session>/<run>/live/trace.db
//   - Finalized runs (<prefix>/<session>/<run>/trace.db exists) are downloaded once and never re-polled
type Syncer struct {
	opts     Options
	s3client *s3.Client

	mu   sync.Mutex
	runs map[string]*trackedRun // "<session>/<run>" -> trackedRun
}

// New creates an S3 Syncer.
func New(opts Options) (*Syncer, error) {
	if opts.Bucket == "" {
		return nil, fmt.Errorf("bucket is required")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 2 * time.Second
	}
	opts.Prefix = strings.Trim(opts.Prefix, "/")

	awsOpts := []func(*awsconfig.LoadOptions) error{}
	if opts.Region != "" {
		awsOpts = append(awsOpts, awsconfig.WithRegion(opts.Region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsOpts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
			o.UsePathStyle = true
		}
	})

	if err := os.MkdirAll(opts.LocalDir, 0755); err != nil {
		return nil, fmt.Errorf("mkdir local dir: %w", err)
	}

	return &Syncer{
		opts:     opts,
		s3client: client,
		runs:     make(map[string]*trackedRun),
	}, nil
}

// Run polls S3 for new and finalized runs until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) {
	log.Printf("syncer: watching s3://%s/%s/ -> %s", s.opts.Bucket, s.opts.Prefix, s.opts.LocalDir)

	s.discover(ctx)
	ticker := time.NewTicker(s.opts.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.stopAll()
			return
		case <-ticker.C:
			s.discover(ctx)
		}
	}
}

func (s *Syncer) discover(ctx context.Context) {
	var sessions []string
	if s.opts.SessionFilter != "" {
		sessions = []string{s.opts.SessionFilter}
	} else {
		var err error
		sessions, err = s.listSubprefixes(ctx, s.basePrefix())
		if err != nil {
			log.Printf("syncer: list sessions error: %v", err)
			return
		}
	}

	for _, sessionID := range sessions {
		sessionPrefix := s.joinPrefix(sessionID) + "/"
		runIDs, err := s.listSubprefixes(ctx, sessionPrefix)
		if err != nil {
			log.Printf("syncer: list runs for session %s error: %v", sessionID, err)
			continue
		}
		for _, runID := range runIDs {
			if s.opts.RunFilter != "" && runID != s.opts.RunFilter {
				continue
			}
			s.reconcileRun(ctx, sessionID, runID)
		}
	}
}

func (s *Syncer) listSubprefixes(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	var continuation *string
	for {
		resp, err := s.s3client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.opts.Bucket),
			Prefix:            aws.String(prefix),
			Delimiter:         aws.String("/"),
			ContinuationToken: continuation,
		})
		if err != nil {
			return nil, err
		}
		for _, cp := range resp.CommonPrefixes {
			p := aws.ToString(cp.Prefix)
			name := strings.TrimSuffix(strings.TrimPrefix(p, prefix), "/")
			if name != "" {
				out = append(out, name)
			}
		}
		if !aws.ToBool(resp.IsTruncated) {
			break
		}
		continuation = resp.NextContinuationToken
	}
	return out, nil
}

func (s *Syncer) reconcileRun(ctx context.Context, sessionID, runID string) {
	key := sessionID + "/" + runID

	s.mu.Lock()
	existing := s.runs[key]
	s.mu.Unlock()

	if existing != nil && existing.state == stateDone {
		return
	}

	finalKey := s.runKey(sessionID, runID, "trace.db")
	if s.objectExists(ctx, finalKey) {
		if existing != nil && existing.cancel != nil {
			existing.cancel()
		}
		if err := s.downloadFinalized(ctx, sessionID, runID, finalKey); err != nil {
			log.Printf("syncer: download finalized %s failed: %v", key, err)
			return
		}
		s.mu.Lock()
		s.runs[key] = &trackedRun{state: stateDone}
		s.mu.Unlock()
		log.Printf("syncer: synced finalized run %s", key)
		return
	}

	if existing != nil && existing.state == stateFollowing {
		return
	}

	s.startFollow(ctx, sessionID, runID)
}

func (s *Syncer) downloadFinalized(ctx context.Context, sessionID, runID, finalKey string) error {
	runDir := filepath.Join(s.opts.LocalDir, sessionID, runID)
	if err := os.MkdirAll(runDir, 0755); err != nil {
		return err
	}

	localDB := filepath.Join(runDir, "trace.db")
	if err := s.downloadObject(ctx, finalKey, localDB); err != nil {
		return err
	}
	_ = os.Remove(localDB + "-wal")
	_ = os.Remove(localDB + "-shm")

	_ = s.downloadObject(ctx, s.runKey(sessionID, runID, "meta.json"), filepath.Join(runDir, "meta.json"))
	_ = os.WriteFile(filepath.Join(runDir, ".done"), nil, 0644)
	return nil
}

func (s *Syncer) startFollow(parentCtx context.Context, sessionID, runID string) {
	key := sessionID + "/" + runID
	runDir := filepath.Join(s.opts.LocalDir, sessionID, runID)
	localDB := filepath.Join(runDir, "trace.db")

	_ = os.Remove(localDB)
	_ = os.Remove(localDB + "-wal")
	_ = os.Remove(localDB + "-shm")
	if err := os.MkdirAll(runDir, 0755); err != nil {
		log.Printf("syncer: mkdir %s: %v", runDir, err)
		return
	}

	_ = s.downloadObject(parentCtx, s.runKey(sessionID, runID, "meta.json"), filepath.Join(runDir, "meta.json"))

	ctx, cancel := context.WithCancel(parentCtx)
	s.mu.Lock()
	s.runs[key] = &trackedRun{state: stateFollowing, cancel: cancel}
	s.mu.Unlock()

	log.Printf("syncer: live-following run %s", key)

	go func() {
		client := lss3.NewReplicaClient()
		client.Bucket = s.opts.Bucket
		client.Path = s.runKey(sessionID, runID, "live/trace.db")
		client.Region = s.opts.Region
		if s.opts.Endpoint != "" {
			client.Endpoint = s.opts.Endpoint
			client.ForcePathStyle = true
		}

		replica := litestream.NewReplicaWithClient(nil, client)
		opt := litestream.NewRestoreOptions()
		opt.OutputPath = localDB
		opt.Follow = true
		opt.FollowInterval = 1 * time.Second

		if err := replica.Restore(ctx, opt); err != nil && ctx.Err() == nil {
			log.Printf("syncer: follow error for %s: %v", key, err)
			s.mu.Lock()
			if cur := s.runs[key]; cur != nil && cur.state == stateFollowing {
				delete(s.runs, key)
			}
			s.mu.Unlock()
		}
	}()
}

func (s *Syncer) objectExists(ctx context.Context, key string) bool {
	_, err := s.s3client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.opts.Bucket),
		Key:    aws.String(key),
	})
	return err == nil
}

func (s *Syncer) downloadObject(ctx context.Context, key, dstPath string) error {
	resp, err := s.s3client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.opts.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	tmp := dstPath + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dstPath)
}

func (s *Syncer) basePrefix() string {
	if s.opts.Prefix == "" {
		return ""
	}
	return s.opts.Prefix + "/"
}

func (s *Syncer) joinPrefix(elem string) string {
	if s.opts.Prefix == "" {
		return elem
	}
	return path.Join(s.opts.Prefix, elem)
}

func (s *Syncer) runKey(sessionID, runID, rel string) string {
	if s.opts.Prefix == "" {
		return path.Join(sessionID, runID, rel)
	}
	return path.Join(s.opts.Prefix, sessionID, runID, rel)
}

func (s *Syncer) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tr := range s.runs {
		if tr.cancel != nil {
			tr.cancel()
		}
	}
}
