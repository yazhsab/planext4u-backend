// Package accountexport coordinates authenticated, scoped account-data jobs.
// Dataset ownership and decryption remain with each source service.
package accountexport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const (
	Purpose                   = "ACCOUNT_DATA_EXPORT"
	FormatVersion             = "p4u-account-export-v1"
	Consistency               = "source-membership-current-values"
	MaxArtifactBytes    int64 = 32 << 20
	MaxPageBytes        int64 = 1 << 20
	MaxPageRecords            = 100
	ArtifactContentType       = "application/zip"
)

var (
	ErrInvalid          = errors.New("invalid account export request")
	ErrForbidden        = errors.New("account export authority is unavailable")
	ErrNotFound         = errors.New("account export was not found")
	ErrConflict         = errors.New("account export command changed")
	ErrNotReady         = errors.New("account export is not ready")
	ErrExpired          = errors.New("account export expired")
	ErrTooLarge         = errors.New("account export exceeds the technical size limit")
	ErrArtifactConflict = errors.New("account export artifact content changed")
	ErrUnavailable      = errors.New("account export is unavailable")
	ErrAuthRequired     = errors.New("account export requires current sign-in authority")
)

type Scope struct {
	TenantID  string `json:"tenant_id"`
	Country   string `json:"country"`
	SubjectID string `json:"subject_id"`
}

type Actor struct {
	Scope
	SessionID string   `json:"session_id"`
	Roles     []string `json:"roles"`
}

type ArtifactScope struct {
	Scope
	JobID string `json:"job_id"`
}

type Dataset struct {
	Scope          string          `json:"scope"`
	Membership     string          `json:"membership"`
	ID             string          `json:"id"`
	SchemaVersion  string          `json:"schema_version"`
	Fields         []Field         `json:"fields"`
	ExcludedFields []ExcludedField `json:"excluded_fields"`
}

type Field struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Optional bool   `json:"optional,omitempty"`
}

type ExcludedField struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// A source is implemented inside its data-owning service. Current roles cannot
// silently exclude historical records that still belong to this exact owner.
type Source interface {
	Ready(context.Context) error
	Datasets() []Dataset
	Page(context.Context, Actor, SourceRequest) (SourcePage, error)
}

type SourceRequest struct {
	JobID    string
	Dataset  string
	CutoffAt time.Time
	Cursor   string
	Limit    int
}

// Creation cutoff bounds membership; mutable values are observed during each
// page read. This is explicitly not a cross-service point-in-time snapshot.
type SourcePage struct {
	Dataset       string            `json:"dataset"`
	SchemaVersion string            `json:"schema_version"`
	CutoffAt      time.Time         `json:"cutoff_at"`
	ObservedAt    time.Time         `json:"observed_at"`
	Records       []json.RawMessage `json:"records"`
	NextCursor    string            `json:"next_cursor,omitempty"`
	Complete      bool              `json:"complete"`
}

type ChunkKey struct {
	Dataset string `json:"dataset"`
	Index   int64  `json:"index"`
}

type ChunkMetadata struct {
	SchemaVersion string    `json:"schema_version"`
	RequestCursor string    `json:"request_cursor"`
	NextCursor    string    `json:"next_cursor"`
	CutoffAt      time.Time `json:"cutoff_at"`
	ObservedAt    time.Time `json:"observed_at"`
	Complete      bool      `json:"complete"`
}

type Chunk struct {
	Key      ChunkKey          `json:"key"`
	Metadata ChunkMetadata     `json:"metadata"`
	Records  []json.RawMessage `json:"records"`
}

type ChunkReceipt struct {
	Key         ChunkKey      `json:"key"`
	Metadata    ChunkMetadata `json:"metadata"`
	SHA256      string        `json:"sha256"`
	ByteLength  int64         `json:"byte_length"`
	RecordCount int64         `json:"record_count"`
}

type Manifest struct {
	FormatVersion string         `json:"format_version"`
	Scope         ArtifactScope  `json:"scope"`
	CreatedAt     time.Time      `json:"created_at"`
	CutoffAt      time.Time      `json:"cutoff_at"`
	Consistency   string         `json:"consistency"`
	Datasets      []Dataset      `json:"datasets"`
	Chunks        []ChunkReceipt `json:"chunks"`
}

type ArtifactInfo struct {
	SHA256         string    `json:"sha256"`
	ByteLength     int64     `json:"byte_length"`
	ContentType    string    `json:"content_type"`
	FileName       string    `json:"file_name"`
	ExpiresAt      time.Time `json:"expires_at"`
	ManifestSHA256 string    `json:"manifest_sha256"`
}

// Chunks and credentials are encrypted at rest. Chunk lookup precedes any
// repeated source GET, retaining the original page after a lost write ACK.
// Seal is idempotent for the exact manifest; only a complete artifact is READY.
type ArtifactStore interface {
	Ready(context.Context) error
	LookupChunk(context.Context, ArtifactScope, ChunkKey) (ChunkReceipt, bool, error)
	PutChunk(context.Context, ArtifactScope, Chunk) (ChunkReceipt, error)
	Seal(context.Context, ArtifactScope, Manifest, time.Time) (ArtifactInfo, error)
	Stat(context.Context, ArtifactScope) (ArtifactInfo, bool, error)
	Open(context.Context, ArtifactScope) (io.ReadCloser, ArtifactInfo, error)
	Delete(context.Context, ArtifactScope) error
}

// Credential AAD binds purpose, owner, job, exact session and credential
// revision. Rotated key rings must retain keys needed by existing jobs.
type DelegationCipher interface {
	SealDelegation(context.Context, ArtifactScope, string, int64, []byte) ([]byte, error)
	OpenDelegation(context.Context, ArtifactScope, string, int64, []byte) ([]byte, error)
}

type Status string

const (
	Queued       Status = "QUEUED"
	Running      Status = "RUNNING"
	RetryWait    Status = "RETRY_WAIT"
	AuthRequired Status = "AUTH_REQUIRED"
	Ready        Status = "READY"
	Expired      Status = "EXPIRED"
	Failed       Status = "FAILED"
)

type CreateRequest struct {
	Purpose string `json:"purpose"`
}
type ResumeRequest struct {
	Purpose string `json:"purpose"`
}

type DatasetProgress struct {
	ID            string `json:"id"`
	SchemaVersion string `json:"schema_version"`
	Status        string `json:"status"`
	RecordCount   int64  `json:"record_count"`
	PageCount     int64  `json:"page_count"`
}

// Public jobs contain no delegated credential, provider access token, source
// cursor, filesystem location, signed download URL, or internal lease proof.
type Job struct {
	ID          string            `json:"id"`
	Status      Status            `json:"status"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	CutoffAt    time.Time         `json:"cutoff_at"`
	ExpiresAt   time.Time         `json:"expires_at"`
	Consistency string            `json:"consistency"`
	Datasets    []DatasetProgress `json:"datasets"`
	Artifact    *ArtifactInfo     `json:"artifact,omitempty"`
	ErrorCode   string            `json:"error_code,omitempty"`
	CanResume   bool              `json:"can_resume"`
	CanDownload bool              `json:"can_download"`
}

type JobPage struct {
	Items      []Job  `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}
