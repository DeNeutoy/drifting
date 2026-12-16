package replicator

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/benbjohnson/litestream"
	lss3 "github.com/benbjohnson/litestream/s3"

	"github.com/DeNeutoy/drifting/internal/store"
)

// UploadOptions configures behavior of a single object upload.
type UploadOptions struct {
	// IfNotExists sets S3 If-None-Match: * so uploading fails with 412 Precondition Failed
	// rather than silently overwriting an existing object (e.g. on run_id collision).
	IfNotExists bool
}

// ObjectUploader uploads finalized files (compacted SQLite DB, meta.json) to object storage.
type ObjectUploader interface {
	UploadFile(ctx context.Context, key string, localPath string, contentType string, opts ...UploadOptions) error
}

type s3Uploader struct {
	client *s3.Client
	bucket string
}

func newS3Uploader(bucket, region, endpoint string) (*s3Uploader, error) {
	opts := []func(*awsconfig.LoadOptions) error{}
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		}
	})
	return &s3Uploader{client: client, bucket: bucket}, nil
}

func (u *s3Uploader) UploadFile(ctx context.Context, key string, localPath string, contentType string, opts ...UploadOptions) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var ifNotExists bool
	for _, o := range opts {
		if o.IfNotExists {
			ifNotExists = true
		}
	}

	input := &s3.PutObjectInput{
		Bucket:      aws.String(u.bucket),
		Key:         aws.String(key),
		Body:        f,
		ContentType: aws.String(contentType),
	}
	if ifNotExists {
		input.IfNoneMatch = aws.String("*")
	}

	_, err = u.client.PutObject(ctx, input)
	if err != nil && ifNotExists && isPreconditionFailed(err) {
		return fmt.Errorf("object already exists at s3://%s/%s (possible run_id collision): %w", u.bucket, key, err)
	}
	return err
}

func isPreconditionFailed(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "PreconditionFailed" {
		return true
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == 412 {
		return true
	}
	return false
}

type entry struct {
	sessionID string
	dbPath    string
	s3Prefix  string
	lsDB      *litestream.DB
	startedAt time.Time
}

// Manager manages schema-agnostic live Litestream replications and final compacted uploads.
type Manager struct {
	mu          sync.Mutex
	entries     map[string]*entry
	storageType string
	bucket      string
	region      string
	endpoint    string
	uploader    ObjectUploader
	initErr     error
}

// NewManager creates a replicator manager. If bucket is empty, runs in local-only mode.
func NewManager(storageType, bucket, region, endpoint string) *Manager {
	m := &Manager{
		entries:     make(map[string]*entry),
		storageType: storageType,
		bucket:      bucket,
		region:      region,
		endpoint:    endpoint,
	}
	if bucket != "" {
		u, err := newS3Uploader(bucket, region, endpoint)
		if err != nil {
			m.initErr = err
			log.Printf("replicator: warning: failed to init S3 uploader (%v), final uploads disabled", err)
		} else {
			m.uploader = u
		}
	}
	return m
}

// SetUploader overrides the object uploader (useful for testing).
func (m *Manager) SetUploader(u ObjectUploader) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploader = u
}

// Bucket returns the configured S3 bucket name, or empty in local-only mode.
func (m *Manager) Bucket() string {
	return m.bucket
}

// Endpoint returns the custom S3 endpoint URL, if configured (e.g. R2/MinIO).
func (m *Manager) Endpoint() string {
	return m.endpoint
}

// Start registers a SQLite database for live Litestream replication.
// Live WAL frames stream to s3://<bucket>/<s3Prefix>/live/<dbFilename>.
// On Stop, the DB is checkpointed and uploaded as a plain file to s3://<bucket>/<s3Prefix>/<dbFilename>.
func (m *Manager) Start(sessionID, dbPath, s3Prefix string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.entries[sessionID]; exists {
		return nil // idempotent
	}

	s3Prefix = strings.Trim(s3Prefix, "/")
	if s3Prefix == "" {
		s3Prefix = sessionID
	}

	e := &entry{
		sessionID: sessionID,
		dbPath:    dbPath,
		s3Prefix:  s3Prefix,
		startedAt: time.Now(),
	}

	if m.bucket == "" {
		log.Printf("replicator: no bucket configured, session %s tracked locally (%s)", sessionID, dbPath)
		m.entries[sessionID] = e
		return nil
	}

	db := litestream.NewDB(dbPath)
	client := lss3.NewReplicaClient()
	client.Bucket = m.bucket
	client.Path = path.Join(s3Prefix, "live", filepath.Base(dbPath))
	client.Region = m.region
	if m.endpoint != "" {
		client.Endpoint = m.endpoint
		client.ForcePathStyle = true
	}

	replica := litestream.NewReplicaWithClient(db, client)
	db.Replica = replica

	if err := db.Open(); err != nil {
		return fmt.Errorf("open litestream db: %w", err)
	}

	e.lsDB = db
	m.entries[sessionID] = e

	// Best-effort initial meta.json upload so S3 viewers see metadata immediately.
	metaPath := filepath.Join(filepath.Dir(dbPath), "meta.json")
	if m.uploader != nil {
		if _, err := os.Stat(metaPath); err == nil {
			go func(prefix, mp string) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := m.uploader.UploadFile(ctx, path.Join(prefix, "meta.json"), mp, "application/json"); err != nil {
					log.Printf("replicator: initial meta.json upload failed for %s: %v", sessionID, err)
				}
			}(s3Prefix, metaPath)
		}
	}

	return nil
}

// Stop finalizes replication for a session:
// 1. Final Litestream sync + close
// 2. SQLite WAL checkpoint (TRUNCATE)
// 3. Upload plain compacted .db and meta.json to S3
// 4. Write local .done sentinel
func (m *Manager) Stop(sessionID string) error {
	m.mu.Lock()
	e, exists := m.entries[sessionID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("session %s not found", sessionID)
	}
	delete(m.entries, sessionID)
	uploader := m.uploader
	m.mu.Unlock()

	if e.lsDB != nil {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := e.lsDB.Sync(syncCtx); err != nil {
			log.Printf("replicator: final litestream sync failed for %s: %v", sessionID, err)
		}
		if err := e.lsDB.Close(syncCtx); err != nil {
			log.Printf("replicator: litestream close failed for %s: %v", sessionID, err)
		}
		syncCancel()
	}

	// Checkpoint WAL into main database file so the finalized upload is completely standalone.
	if err := store.CheckpointFile(e.dbPath); err != nil {
		log.Printf("replicator: wal checkpoint warning for %s: %v", sessionID, err)
	}

	// Upload finalized plain .db and updated meta.json.
	uploadCtx, uploadCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer uploadCancel()

	var uploadErr error
	if uploader != nil {
		dbKey := path.Join(e.s3Prefix, filepath.Base(e.dbPath))
		if err := uploader.UploadFile(uploadCtx, dbKey, e.dbPath, "application/vnd.sqlite3", UploadOptions{IfNotExists: true}); err != nil {
			log.Printf("replicator: finalized db upload failed for %s (%s): %v", sessionID, dbKey, err)
			uploadErr = fmt.Errorf("upload %s: %w", dbKey, err)
		} else {
			log.Printf("replicator: uploaded finalized %s (%s)", dbKey, e.dbPath)
		}

		metaPath := filepath.Join(filepath.Dir(e.dbPath), "meta.json")
		if _, err := os.Stat(metaPath); err == nil {
			metaKey := path.Join(e.s3Prefix, "meta.json")
			if err := uploader.UploadFile(uploadCtx, metaKey, metaPath, "application/json"); err != nil {
				log.Printf("replicator: final meta.json upload failed for %s: %v", sessionID, err)
				if uploadErr == nil {
					uploadErr = fmt.Errorf("upload %s: %w", metaKey, err)
				}
			}
		}
	} else if m.bucket != "" && m.initErr != nil {
		uploadErr = fmt.Errorf("s3 uploader unavailable: %w", m.initErr)
	}

	// Write local .done sentinel only if upload succeeded (or running local-only),
	// so failed uploads can be retried by daemon crash recovery.
	if uploadErr == nil {
		donePath := filepath.Join(filepath.Dir(e.dbPath), ".done")
		_ = os.WriteFile(donePath, nil, 0644)
	}

	return uploadErr
}

// StopAll stops and finalizes all active sessions.
func (m *Manager) StopAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	for _, id := range ids {
		if err := m.Stop(id); err != nil {
			log.Printf("replicator: error stopping %s: %v", id, err)
		}
	}
}

// ActiveCount returns the number of actively tracked sessions.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

// ActiveSessionIDs returns a snapshot of currently tracked session IDs.
func (m *Manager) ActiveSessionIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	return ids
}

// DBPath returns the local path for a tracked session, if any.
func (m *Manager) DBPath(sessionID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[sessionID]
	if !ok {
		return "", false
	}
	return e.dbPath, true
}
