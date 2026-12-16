package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/DeNeutoy/drifting/internal/store"
)

// ListOptions configures listing runs stored in S3.
type ListOptions struct {
	Bucket        string
	Region        string
	Prefix        string
	Endpoint      string
	SessionFilter string
}

// RemoteRun describes a single run discovered in S3.
type RemoteRun struct {
	Meta         store.RunMeta
	Bucket       string
	S3Prefix     string
	SizeBytes    int64
	LastModified time.Time
	Finalized    bool
}

type discoveredObject struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// ListRemoteRuns discovers runs under s3://<Bucket>/<Prefix>/<session_id>/<run_id>/
// and fetches meta.json concurrently for rich status/duration/lineage reporting.
func ListRemoteRuns(ctx context.Context, opts ListOptions) ([]RemoteRun, error) {
	if opts.Bucket == "" {
		return nil, fmt.Errorf("bucket is required")
	}
	client, err := newS3Client(ctx, opts.Region, opts.Endpoint)
	if err != nil {
		return nil, err
	}

	basePrefix := strings.Trim(opts.Prefix, "/")
	listPrefix := ""
	if basePrefix != "" {
		listPrefix = basePrefix + "/"
	}
	if opts.SessionFilter != "" {
		listPrefix += strings.Trim(opts.SessionFilter, "/") + "/"
	}

	var objs []discoveredObject
	var token *string
	for {
		resp, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(opts.Bucket),
			Prefix:            aws.String(listPrefix),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", opts.Bucket, listPrefix, err)
		}
		for _, o := range resp.Contents {
			objs = append(objs, discoveredObject{
				Key:          aws.ToString(o.Key),
				Size:         aws.ToInt64(o.Size),
				LastModified: aws.ToTime(o.LastModified),
			})
		}
		if !aws.ToBool(resp.IsTruncated) {
			break
		}
		token = resp.NextContinuationToken
	}

	runs, metaKeys := groupRemoteObjects(opts.Bucket, basePrefix, opts.SessionFilter, objs)

	// Best-effort concurrent fetch of meta.json for each run that has one.
	const maxWorkers = 8
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	for i := range runs {
		mk := metaKeys[i]
		if mk == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, key string) {
			defer wg.Done()
			defer func() { <-sem }()
			if m, err := fetchRemoteMeta(ctx, client, opts.Bucket, key); err == nil {
				mergeRemoteMeta(&runs[idx], m)
			}
		}(i, mk)
	}
	wg.Wait()

	sortRemoteRuns(runs)
	return runs, nil
}

// groupRemoteObjects collapses raw S3 keys under <basePrefix>/<session>/<run>/... into RemoteRun entries.
func groupRemoteObjects(bucket, basePrefix, sessionFilter string, objs []discoveredObject) ([]RemoteRun, []string) {
	type acc struct {
		run     RemoteRun
		metaKey string
	}
	byKey := make(map[string]*acc)

	trimPrefix := ""
	if basePrefix != "" {
		trimPrefix = strings.Trim(basePrefix, "/") + "/"
	}

	for _, o := range objs {
		rel := o.Key
		if trimPrefix != "" {
			if !strings.HasPrefix(rel, trimPrefix) {
				continue
			}
			rel = strings.TrimPrefix(rel, trimPrefix)
		}
		parts := strings.Split(rel, "/")
		if len(parts) < 3 {
			continue
		}
		sessionID, runID := parts[0], parts[1]
		if sessionID == "" || runID == "" || runID == "live" {
			continue
		}
		if sessionFilter != "" && sessionID != sessionFilter {
			continue
		}
		rest := strings.Join(parts[2:], "/")
		if rest != "trace.db" && rest != "meta.json" && !strings.HasPrefix(rest, "live/") {
			continue
		}

		id := sessionID + "/" + runID
		a, ok := byKey[id]
		if !ok {
			s3Prefix := id
			if basePrefix != "" {
				s3Prefix = strings.Trim(basePrefix, "/") + "/" + id
			}
			a = &acc{
				run: RemoteRun{
					Bucket:   bucket,
					S3Prefix: s3Prefix,
					Meta: store.RunMeta{
						SessionID: sessionID,
						RunID:     runID,
						Status:    "active",
						S3Bucket:  bucket,
						S3Prefix:  s3Prefix,
					},
				},
			}
			byKey[id] = a
		}

		if o.LastModified.After(a.run.LastModified) {
			a.run.LastModified = o.LastModified
		}
		switch {
		case rest == "trace.db":
			a.run.Finalized = true
			a.run.SizeBytes = o.Size
			a.run.Meta.Status = "finished"
		case rest == "meta.json":
			a.metaKey = o.Key
		case strings.HasPrefix(rest, "live/"):
			if !a.run.Finalized {
				a.run.SizeBytes += o.Size
			}
		}
	}

	runs := make([]RemoteRun, 0, len(byKey))
	metaKeys := make([]string, 0, len(byKey))
	for _, a := range byKey {
		runs = append(runs, a.run)
		metaKeys = append(metaKeys, a.metaKey)
	}
	return runs, metaKeys
}

func fetchRemoteMeta(ctx context.Context, client *s3.Client, bucket, key string) (store.RunMeta, error) {
	resp, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return store.RunMeta{}, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return store.RunMeta{}, err
	}
	var meta store.RunMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return store.RunMeta{}, err
	}
	return meta, nil
}

func mergeRemoteMeta(r *RemoteRun, m store.RunMeta) {
	if m.SessionID == "" {
		m.SessionID = r.Meta.SessionID
	}
	if m.RunID == "" {
		m.RunID = r.Meta.RunID
	}
	if m.S3Bucket == "" {
		m.S3Bucket = r.Bucket
	}
	if m.S3Prefix == "" {
		m.S3Prefix = r.S3Prefix
	}
	if m.Status == "" {
		if r.Finalized {
			m.Status = "finished"
		} else {
			m.Status = "active"
		}
	}
	r.Meta = m
}

func sortRemoteRuns(runs []RemoteRun) {
	sort.Slice(runs, func(i, j int) bool {
		ti, tj := runs[i].Meta.StartTimeNS, runs[j].Meta.StartTimeNS
		if ti == 0 && !runs[i].LastModified.IsZero() {
			ti = runs[i].LastModified.UnixNano()
		}
		if tj == 0 && !runs[j].LastModified.IsZero() {
			tj = runs[j].LastModified.UnixNano()
		}
		if ti != tj {
			return ti > tj
		}
		return runs[i].Meta.RunID > runs[j].Meta.RunID
	})
}

// ParseS3SessionBase extracts the S3 bucket, base prefix (before <session>/<run>), and session ID
// from a run-level S3 URI (e.g. s3://bkt/sessions/my-sess/run-1/trace.db or .../live/trace.db).
func ParseS3SessionBase(s3URI string) (bucket, basePrefix, sessionID string, ok bool) {
	bkt, key, isS3 := ParseS3URI(s3URI)
	if !isS3 || bkt == "" {
		return "", "", "", false
	}
	key = strings.Trim(key, "/")
	for _, suffix := range []string{"/live/trace.db", "/trace.db", "/live"} {
		if strings.HasSuffix(key, suffix) {
			key = strings.TrimSuffix(key, suffix)
			break
		}
	}
	parts := strings.Split(strings.Trim(key, "/"), "/")
	if len(parts) < 2 {
		return "", "", "", false
	}
	sessionID = parts[len(parts)-2]
	if sessionID == "" {
		return "", "", "", false
	}
	if len(parts) > 2 {
		basePrefix = strings.Join(parts[:len(parts)-2], "/")
	}
	return bkt, basePrefix, sessionID, true
}

// ListRemoteChildRuns discovers direct child sub-agent runs in S3 under the same session
// whose ParentRunID matches parentRunID and Relation == "subagent", sorted chronologically.
func ListRemoteChildRuns(ctx context.Context, opts ListOptions, parentRunID string) ([]store.RunSummary, error) {
	if parentRunID == "" || opts.Bucket == "" || opts.SessionFilter == "" {
		return nil, nil
	}
	runs, err := ListRemoteRuns(ctx, opts)
	if err != nil {
		return nil, err
	}
	return filterChildRemoteRuns(runs, parentRunID), nil
}

func filterChildRemoteRuns(runs []RemoteRun, parentRunID string) []store.RunSummary {
	var children []store.RunSummary
	for _, r := range runs {
		if r.Meta.RunID == parentRunID {
			continue
		}
		if r.Meta.ParentRunID == parentRunID && r.Meta.Relation == "subagent" {
			meta := r.Meta
			if meta.StartTimeNS == 0 && !r.LastModified.IsZero() {
				meta.StartTimeNS = r.LastModified.UnixNano()
			}
			children = append(children, store.RunSummary{
				Meta:      meta,
				SizeBytes: r.SizeBytes,
			})
		}
	}
	sort.Slice(children, func(i, j int) bool {
		if children[i].Meta.StartTimeNS != children[j].Meta.StartTimeNS {
			return children[i].Meta.StartTimeNS < children[j].Meta.StartTimeNS
		}
		return children[i].Meta.RunID < children[j].Meta.RunID
	})
	return children
}
