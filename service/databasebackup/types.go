// Package databasebackup owns database backups independently of the database
// being backed up. Its control store must never be restored with the main DB.
package databasebackup

import (
	"context"

	"github.com/QuantumNous/new-api/common"
)

const ArchiveVersion = 1

type Config struct {
	Enabled          bool   `json:"enabled"`
	AccountID        string `json:"account_id"`
	Bucket           string `json:"bucket"`
	AccessKeyID      string `json:"access_key_id"`
	SecretAccessKey  string `json:"-"`
	SecretConfigured bool   `json:"secret_configured"`
	Jurisdiction     string `json:"jurisdiction"`
	Prefix           string `json:"prefix"`
	CapacityBytes    int64  `json:"capacity_bytes"`
	DailyLimit       int    `json:"daily_limit"`
	RetentionDays    *int   `json:"retention_days"`
	ScheduleEnabled  bool   `json:"schedule_enabled"`
	IntervalSeconds  int64  `json:"interval_seconds"`
	Timezone         string `json:"timezone"`
	Revision         int64  `json:"revision"`
}

// Credentials and policy can change without changing the physical namespace.
func (c Config) sameDestination(other Config) bool {
	return c.AccountID == other.AccountID && c.Jurisdiction == other.Jurisdiction && c.Bucket == other.Bucket && c.Prefix == other.Prefix
}

type ConfigInput struct {
	Config
	Secret string `json:"secret_access_key"`
}

type DatabaseInfo struct {
	Engine              string `json:"engine"`
	Name                string `json:"name"`
	Version             string `json:"version"`
	VersionNumber       int    `json:"version_number"`
	ToolVersion         string `json:"tool_version"`
	ToolPath            string `json:"tool_path"`
	Fingerprint         string `json:"fingerprint"`
	Supported           bool   `json:"supported"`
	Reason              string `json:"reason"`
	SeparateLogDatabase bool   `json:"separate_log_database"`
}

type ArchiveInfo struct {
	DatabaseBytes int64  `json:"database_bytes"`
	SnapshotAt    int64  `json:"snapshot_at"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	ToolVersion   string `json:"tool_version"`
	Format        string `json:"format"`
}

type Manifest struct {
	DatabaseBytes      int64  `json:"database_bytes,omitempty"`
	ID                 string `json:"id"`
	DeploymentID       string `json:"deployment_id"`
	Engine             string `json:"engine"`
	DatabaseName       string `json:"database_name"`
	DatabaseVersion    string `json:"database_version"`
	ToolVersion        string `json:"tool_version"`
	ApplicationVersion string `json:"application_version"`
	ArchiveVersion     int    `json:"archive_version"`
	ArchiveFormat      string `json:"archive_format"`
	SnapshotAt         int64  `json:"snapshot_at"`
	UploadedAt         int64  `json:"uploaded_at"`
	VerifiedAt         int64  `json:"verified_at"`
	Size               int64  `json:"size"`
	SHA256             string `json:"sha256"`
}

type Backup struct {
	Manifest
	ActualSize int64  `json:"actual_size"`
	Restorable bool   `json:"restorable"`
	Reason     string `json:"reason"`
	ExpiresAt  *int64 `json:"expires_at"`
}

type Task struct {
	// Kept in the independent control store until the main database confirms
	// this terminal receipt. Older records retain their existing cleanup policy.
	ProjectionPending bool            `json:"projection_pending,omitempty"`
	Cleanup           *CleanupResult  `json:"cleanup,omitempty"`
	Manual            bool            `json:"manual,omitempty"`
	ConfigRevision    int64           `json:"config_revision,omitempty"`
	ID                string          `json:"task_id"`
	Type              string          `json:"type"`
	Status            string          `json:"status"`
	Phase             string          `json:"phase"`
	Progress          int             `json:"progress"`
	BackupID          string          `json:"backup_id"`
	PreflightID       string          `json:"preflight_id,omitempty"`
	CreatedAt         int64           `json:"created_at"`
	UpdatedAt         int64           `json:"updated_at"`
	Error             string          `json:"error"`
	ErrorMessage      *common.Message `json:"error_message,omitempty"`
	Result            string          `json:"result"`
}

func (task Task) terminal() bool {
	return task.Status == "succeeded" || task.Status == "failed"
}

type LocalCopy struct {
	Manifest
	Path  string `json:"path"`
	Valid bool   `json:"valid"`
	Error string `json:"error"`
}

type CleanupResult struct {
	LastRunAt    int64  `json:"last_run_at"`
	DeletedCount int    `json:"deleted_count"`
	FreedBytes   int64  `json:"freed_bytes"`
	Error        string `json:"error"`
	NextRunAt    int64  `json:"next_run_at"`
}

type Status struct {
	Config                  Config          `json:"config"`
	Database                DatabaseInfo    `json:"database"`
	Backups                 []Backup        `json:"backups"`
	Tasks                   []Task          `json:"tasks"`
	ClearableTaskIDs        []string        `json:"clearable_task_ids"`
	Local                   *LocalCopy      `json:"local"`
	LocalError              string          `json:"local_error"`
	Cleanup                 CleanupResult   `json:"cleanup"`
	UsedBytes               int64           `json:"used_bytes"`
	MetadataBytes           int64           `json:"metadata_bytes"`
	CapacityKnown           bool            `json:"capacity_known"`
	BucketUsedBytes         int64           `json:"bucket_used_bytes"`
	BucketUsageKnown        bool            `json:"bucket_usage_known"`
	BucketUsageCheckedAt    int64           `json:"bucket_usage_checked_at"`
	BucketUsageError        string          `json:"bucket_usage_error"`
	BucketUsageErrorMessage *common.Message `json:"bucket_usage_error_message,omitempty"`
	DailyUsed               int             `json:"daily_used"`
	DailyReserved           int             `json:"daily_reserved"`
	NextBackupAt            int64           `json:"next_backup_at"`
	Executor                string          `json:"executor"`
	RestoreAvailable        bool            `json:"restore_available"`
	RestoreReason           string          `json:"restore_reason"`
	RestoreReasonMessage    *common.Message `json:"restore_reason_message,omitempty"`
	Error                   string          `json:"error"`
}

type Preflight struct {
	ID                string   `json:"preflight_id"`
	BackupID          string   `json:"backup_id"`
	TargetFingerprint string   `json:"target_fingerprint"`
	TargetName        string   `json:"target_name"`
	Manifest          Manifest `json:"manifest"`
	ExpiresAt         int64    `json:"expires_at"`
}

type Engine interface {
	Probe(context.Context) (DatabaseInfo, error)
	Export(context.Context, string) (ArchiveInfo, error)
	// ValidateArchive checks the bytes on disk (size and SHA-256), archive
	// readability, and whether this target can restore the archive.
	ValidateArchive(context.Context, string, Manifest) error
	Restore(ctx context.Context, path string, manifest Manifest, targetFingerprint string) error
	VerifyPostRestore(context.Context) error
}

// RestoreLifecycle coordinates all business writers. Implementations may only
// advertise Ready after every write path and participating node is covered.
type RestoreLifecycle interface {
	Ready(context.Context) error
	Freeze(context.Context, string) error
	Reload(context.Context, string) error
	Resume(context.Context, string) error
}
