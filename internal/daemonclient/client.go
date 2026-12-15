package daemonclient

import (
	"encoding/json"
	"net"
	"path/filepath"
	"time"

	"github.com/DeNeutoy/drifting/internal/store"
)

// Request is an NDJSON control request sent to driftingd over Unix socket.
type Request struct {
	Action      string `json:"action"`
	SessionID   string `json:"session_id,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	ParentRunID string `json:"parent_run_id,omitempty"`
	Name        string `json:"name,omitempty"`
	DBPath      string `json:"db_path,omitempty"`
	S3Prefix    string `json:"s3_prefix,omitempty"`
}

// Response is an NDJSON control response from driftingd.
type Response struct {
	OK             bool   `json:"ok"`
	Error          string `json:"error,omitempty"`
	Version        string `json:"version,omitempty"`
	OTLPAddr       string `json:"otlp_addr,omitempty"`
	SessionTimeout string `json:"session_timeout,omitempty"`
	ActiveRuns     int    `json:"active_runs,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	ParentRunID    string `json:"parent_run_id,omitempty"`
	DBPath         string `json:"db_path,omitempty"`
}

// DefaultSocketPath returns ~/.drifting/driftingd.sock.
func DefaultSocketPath() string {
	return filepath.Join(store.DefaultBaseDir(), "driftingd.sock")
}

// Send sends a single control request to driftingd over the Unix domain socket.
func Send(socketPath string, req Request) (*Response, error) {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	conn, err := net.DialTimeout("unix", socketPath, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return nil, err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
