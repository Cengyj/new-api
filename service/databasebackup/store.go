package databasebackup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type controlDocument struct {
	ID    int    `gorm:"primaryKey"`
	Value string `gorm:"type:text;not null"`
}

type uploadIntent struct {
	ReservedAt   int64    `json:"reserved_at,omitempty"`
	ReceiptOnly  bool     `json:"receipt_only,omitempty"`
	Manifest     Manifest `json:"manifest"`
	Bucket       string   `json:"bucket"`
	Prefix       string   `json:"prefix"`
	Jurisdiction string   `json:"jurisdiction"`
	AccountID    string   `json:"account_id"`
	Path         string   `json:"path"`
	Attempts     int      `json:"attempts"`
	RetryAt      int64    `json:"retry_at"`
}

func (u uploadIntent) matches(config Config) bool {
	return u.AccountID == config.AccountID && u.Jurisdiction == config.Jurisdiction && u.Prefix == config.Prefix && u.Bucket == config.Bucket
}

type savedPreflight struct {
	Preflight
	FilePath string `json:"file_path"`
	Revision int64  `json:"revision"`
}

type recoveryRecord struct {
	TaskID               string          `json:"task_id"`
	Phase                string          `json:"phase"`
	Preflight            savedPreflight  `json:"preflight"`
	Rollback             Manifest        `json:"rollback"`
	RollbackPath         string          `json:"rollback_path"`
	Failure              *common.Message `json:"failure,omitempty"`
	StatusTokenHash      string          `json:"status_token_hash"`
	StatusTokenExpiresAt int64           `json:"status_token_expires_at"`
}

type controlState struct {
	DeploymentID            string                    `json:"deployment_id"`
	Config                  Config                    `json:"config"`
	SecretCipher            string                    `json:"secret_cipher"`
	Tasks                   []Task                    `json:"tasks"`
	Backups                 []Backup                  `json:"backups"`
	SuccessfulUploads       map[string]int64          `json:"successful_uploads"`
	Uploads                 map[string]uploadIntent   `json:"uploads"`
	DetachedUploads         []uploadIntent            `json:"detached_uploads,omitempty"`
	UploadCheckFailures     int                       `json:"upload_check_failures,omitempty"`
	UploadCheckAfter        int64                     `json:"upload_check_after,omitempty"`
	PendingManifestDeletes  map[string]Manifest       `json:"pending_manifest_deletes"`
	InvalidBackups          map[string]string         `json:"invalid_backups"`
	Preflights              map[string]savedPreflight `json:"preflights"`
	ConsumedProofs          map[string]string         `json:"consumed_proofs"`
	Local                   *LocalCopy                `json:"local"`
	RetiredLocalIDs         []string                  `json:"retired_local_ids,omitempty"`
	LocalError              string                    `json:"local_error"`
	Cleanup                 CleanupResult             `json:"cleanup"`
	UsedBytes               int64                     `json:"used_bytes"`
	MetadataBytes           int64                     `json:"metadata_bytes"`
	CapacityKnown           bool                      `json:"capacity_known"`
	BucketUsedBytes         int64                     `json:"bucket_used_bytes"`
	BucketUsageKnown        bool                      `json:"bucket_usage_known"`
	BucketUsageCheckedAt    int64                     `json:"bucket_usage_checked_at"`
	BucketUsageError        string                    `json:"bucket_usage_error"`
	BucketUsageErrorMessage *common.Message           `json:"bucket_usage_error_message,omitempty"`
	NextBackupAt            int64                     `json:"next_backup_at"`
	Recovery                *recoveryRecord           `json:"recovery"`
}

// The process lock gives this store a single writer. The HTTP transport only
// needs these committed, non-secret fields to recheck each R2 page and part.
type operationPolicy struct {
	revision           int64
	enabled, retention bool
	manualTask         string
}

func (state *controlState) operationPolicy() operationPolicy {
	policy := operationPolicy{revision: state.Config.Revision, enabled: state.Config.Enabled, retention: state.Config.RetentionDays != nil}
	if !policy.enabled {
		for _, task := range state.Tasks {
			if task.Status == "running" && task.manualAllowed(state.Config) {
				policy.manualTask = task.ID
				break
			}
		}
	}
	return policy
}

// The executor runs one task at a time. Keep its public receipt (or the newest
// queued/completed receipt when idle) separate from the quota and proof ledgers.
// Encoding this one task detaches mutable error parameters from callers.
type taskReceipt struct {
	id   string
	data []byte
}

func (state *controlState) currentTaskReceipt() taskReceipt {
	if len(state.Tasks) == 0 {
		return taskReceipt{}
	}
	task := &state.Tasks[len(state.Tasks)-1]
	for i := range state.Tasks {
		if state.Tasks[i].Status == "running" {
			task = &state.Tasks[i]
			break
		}
	}
	data, err := common.Marshal(task)
	if err != nil {
		return taskReceipt{} // The durable task remains available through read().
	}
	return taskReceipt{id: task.ID, data: data}
}

type Store struct {
	receipt taskReceipt
	policy  operationPolicy
	db      *gorm.DB
	lock    *flock.Flock
	aead    cipher.AEAD
	mu      sync.Mutex
	Dir     string
}

// A missing database is only a first startup when no credentials, SQLite
// sidecars, or recovery material from a previous installation remain.
func controlDatabaseExists(dir string, newLock bool) (bool, error) {
	path := filepath.Join(dir, "control", "state.sqlite")
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return false, errors.New("The persistent backup control database is not a regular file")
		}
		return true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	// The executor lock survives a normal shutdown. Even a volume with no
	// retained archives must not lose its receipts if both DB and key vanish.
	if !newLock {
		if _, err := os.Lstat(filepath.Join(dir, "control", "executor.lock")); !errors.Is(err, os.ErrNotExist) {
			return false, errors.New("The persistent backup control database is missing")
		}
	}
	for _, name := range []string{"credential.key", "credential.key.tmp", "state.sqlite-wal", "state.sqlite-shm", "state.sqlite-journal"} {
		if _, err := os.Lstat(filepath.Join(dir, "control", name)); !errors.Is(err, os.ErrNotExist) {
			return false, errors.New("The persistent backup control database is missing")
		}
	}
	for _, name := range []string{"latest", "work"} {
		entries, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if len(entries) != 0 {
			return false, errors.New("The persistent backup control database is missing")
		}
	}
	return false, nil
}

func (doc controlDocument) state() (controlState, error) {
	// Every version stores an explicit null when recovery is inactive. An
	// absent field in a truncated/replaced document cannot authorize writes.
	state := controlState{Recovery: &recoveryRecord{}}
	if err := common.UnmarshalJsonStr(doc.Value, &state); err != nil {
		return controlState{}, err
	}
	if uuid.Validate(state.DeploymentID) != nil || state.Recovery != nil && state.Recovery.Phase == "" {
		return controlState{}, errors.New("The persistent backup control document is incomplete")
	}
	return state, nil
}

// InspectRecoveryRequired is a read-only startup check. An unreadable existing
// control store is never treated as an empty, safely disabled installation.
func InspectRecoveryRequired(dir string) (bool, error) {
	_, phase, err := InspectRecovery(dir)
	return err != nil || phase != "" && phase != "completed" && phase != "failed", err
}

// InspectRecovery reads only the identity and phase needed to check the
// executor's durable command before any participant can receive it.
func InspectRecovery(dir string) (string, string, error) {
	path, err := filepath.Abs(filepath.Join(dir, "control", "state.sqlite"))
	if err != nil {
		return "", "", err
	}
	exists, err := controlDatabaseExists(dir, false)
	if err != nil || !exists {
		return "", "", err
	}
	uri := url.URL{Scheme: "file", Path: path}
	db, err := gorm.Open(sqlite.Open(uri.String()+"?mode=ro"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return "", "", err
	}
	pool, err := db.DB()
	if err != nil {
		return "", "", err
	}
	defer pool.Close()
	var document controlDocument
	if err = db.First(&document, 1).Error; err != nil {
		return "", "", err
	}
	state, err := document.state()
	if err != nil || state.Recovery == nil {
		return "", "", err
	}
	return state.Recovery.TaskID, state.Recovery.Phase, nil
}

// OpenStore acquires a process lock before opening the independent SQLite
// control database. Losing its encryption key must never silently rotate it.
func OpenStore(dir string) (*Store, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, child := range []string{"", "control", "latest", "work"} {
		path := filepath.Join(abs, child)
		if err = os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("Backup directory must be a private persistent directory")
		}
		if err = os.Chmod(path, 0700); err != nil {
			return nil, err
		}
	}
	lockPath := filepath.Join(abs, "control", "executor.lock")
	lockInfo, lockErr := os.Lstat(lockPath)
	newLock := errors.Is(lockErr, os.ErrNotExist)
	if !newLock && (lockErr != nil || !lockInfo.Mode().IsRegular()) {
		return nil, errors.New("The backup executor lock must be a regular file")
	}
	lock := flock.New(lockPath)
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, errors.New("The backup volume is already owned by another executor")
	}
	s := &Store{Dir: abs, lock: lock}
	ok := false
	defer func() {
		if !ok {
			_ = s.Close()
		}
	}()
	keyPath := filepath.Join(abs, "control", "credential.key")
	dbPath := filepath.Join(abs, "control", "state.sqlite")
	existing, err := controlDatabaseExists(abs, newLock)
	if err != nil {
		return nil, err
	}
	keyInfo, err := os.Lstat(keyPath)
	var key []byte
	if errors.Is(err, os.ErrNotExist) {
		if existing {
			return nil, errors.New("The persistent backup credential key is missing")
		}
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		if err = writePrivateFile(keyPath, key); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		if !keyInfo.Mode().IsRegular() || keyInfo.Mode().Perm()&0077 != 0 || keyInfo.Size() != 32 {
			return nil, errors.New("The persistent backup credential key must be a private regular file of 32 bytes")
		}
		key, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, err
		}
	}
	if len(key) != 32 {
		return nil, errors.New("The persistent backup credential key is invalid")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	s.aead, err = cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: dbPath}
	mode := "rwc"
	if existing {
		mode = "rw"
	}
	s.db, err = gorm.Open(sqlite.Open(uri.String()+"?mode="+mode+"&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, errors.New("Cannot open the persistent backup control database")
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	if err = os.Chmod(dbPath, 0600); err != nil {
		return nil, err
	}
	if !existing {
		if err = s.db.AutoMigrate(&controlDocument{}); err != nil {
			return nil, err
		}
		id := uuid.NewString()
		state := controlState{DeploymentID: id, Config: Config{Prefix: "new-api/backups/" + id, IntervalSeconds: 21600, Timezone: "UTC"}, SuccessfulUploads: map[string]int64{}, Uploads: map[string]uploadIntent{}, Preflights: map[string]savedPreflight{}, ConsumedProofs: map[string]string{}, Tasks: []Task{}, Backups: []Backup{}}
		data, marshalErr := common.Marshal(state)
		if marshalErr != nil {
			return nil, marshalErr
		}
		if err = s.db.Create(&controlDocument{ID: 1, Value: string(data)}).Error; err != nil {
			return nil, err
		}
		if err = syncDirectory(filepath.Dir(dbPath)); err != nil {
			return nil, err
		}
	}
	state, err := s.read()
	if err != nil {
		return nil, err
	}
	if err := validateConfig(state.Config, state.Config.Enabled); err != nil {
		return nil, err
	}
	// A control document produced before reservations had a timestamp gets a
	// single conservative day. Persist it once so reopening cannot renew it.
	missingReservation := slices.ContainsFunc(state.DetachedUploads, func(u uploadIntent) bool { return u.ReservedAt == 0 })
	for _, intent := range state.Uploads {
		if intent.ReservedAt == 0 {
			missingReservation = true
			break
		}
	}
	if missingReservation {
		if err := s.update(func(current *controlState) error {
			now := time.Now().Unix()
			for id, intent := range current.Uploads {
				if intent.ReservedAt == 0 {
					intent.ReservedAt = now
					current.Uploads[id] = intent
				}
			}
			for i := range current.DetachedUploads {
				if current.DetachedUploads[i].ReservedAt == 0 {
					current.DetachedUploads[i].ReservedAt = now
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	s.policy = state.operationPolicy()
	s.receipt = state.currentTaskReceipt()
	ok = true
	return s, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy = operationPolicy{}
	s.receipt = taskReceipt{}
	var closeErr error
	if s.db != nil {
		pool, err := s.db.DB()
		if err != nil {
			closeErr = err
		} else {
			closeErr = pool.Close()
		}
	}
	if s.lock != nil {
		return errors.Join(closeErr, s.lock.Unlock())
	}
	return closeErr
}

func (s *Store) decode(doc controlDocument) (controlState, error) {
	state, err := doc.state()
	if err != nil {
		return state, err
	}
	// These ledgers were explicit empty objects even in the first control
	// document. Never replace damaged quota or authorization evidence.
	if state.SuccessfulUploads == nil || state.Uploads == nil || state.Preflights == nil || state.ConsumedProofs == nil ||
		state.Config.IntervalSeconds <= 0 || state.Config.Timezone == "" {
		return controlState{}, errors.New("The persistent backup control document is incomplete")
	}
	if state.SecretCipher != "" {
		sealed, err := base64.StdEncoding.DecodeString(state.SecretCipher)
		if err != nil || len(sealed) < s.aead.NonceSize() {
			return state, errors.New("Cannot decrypt the backup credentials")
		}
		plain, err := s.aead.Open(nil, sealed[:s.aead.NonceSize()], sealed[s.aead.NonceSize():], []byte(state.DeploymentID))
		if err != nil {
			return state, errors.New("Cannot decrypt the backup credentials")
		}
		state.Config.SecretAccessKey = string(plain)
	}
	state.Config.SecretConfigured = state.Config.SecretAccessKey != ""
	if state.PendingManifestDeletes == nil {
		state.PendingManifestDeletes = map[string]Manifest{}
	}
	if state.InvalidBackups == nil {
		state.InvalidBackups = map[string]string{}
	}
	if state.Tasks == nil {
		state.Tasks = []Task{}
	}
	if state.Backups == nil {
		state.Backups = []Backup{}
	}
	return state, nil
}

func (s *Store) read() (controlState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var doc controlDocument
	if err := s.db.First(&doc, 1).Error; err != nil {
		return controlState{}, err
	}
	return s.decode(doc)
}

func (s *Store) update(change func(*controlState) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var policy operationPolicy
	var receipt taskReceipt
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var doc controlDocument
		if err := tx.First(&doc, 1).Error; err != nil {
			return err
		}
		state, err := s.decode(doc)
		if err != nil {
			return err
		}
		oldSecret := state.Config.SecretAccessKey
		if err = change(&state); err != nil {
			return err
		}
		if state.Config.SecretAccessKey != oldSecret {
			state.SecretCipher = ""
			if state.Config.SecretAccessKey != "" {
				nonce := make([]byte, s.aead.NonceSize())
				if _, err = rand.Read(nonce); err != nil {
					return err
				}
				state.SecretCipher = base64.StdEncoding.EncodeToString(s.aead.Seal(nonce, nonce, []byte(state.Config.SecretAccessKey), []byte(state.DeploymentID)))
			}
		}
		data, err := common.Marshal(state)
		if err != nil {
			return err
		}
		policy = state.operationPolicy()
		receipt = state.currentTaskReceipt()
		if string(data) == doc.Value {
			return nil
		}
		return tx.Model(&controlDocument{}).Where("id = ?", 1).Update("value", string(data)).Error
	})
	if err == nil {
		s.policy = policy
		s.receipt = receipt
	}
	return err
}

func writePrivateFile(path string, data []byte) error {
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(path + ".tmp")
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func sameQuotaDay(timestamp int64, local time.Time) bool {
	day := time.Unix(timestamp, 0).In(local.Location())
	return day.Year() == local.Year() && day.YearDay() == local.YearDay()
}

func dailyUsed(state controlState, now time.Time) int {
	loc, err := time.LoadLocation(state.Config.Timezone)
	if err != nil {
		return 0
	}
	local := now.In(loc)
	count := 0
	for _, ts := range state.SuccessfulUploads {
		if sameQuotaDay(ts, local) {
			count++
		}
	}
	return count
}

// An uncertain upload holds one slot per ID on its attempt or detachment day.
// Its evidence survives the day boundary; settlement still checks the quota
// of the day when the original namespace can be verified.
func (s *controlState) reservedUploads(exceptID string, now time.Time) int {
	if len(s.Uploads) == 0 && len(s.DetachedUploads) == 0 {
		return 0
	}
	loc, err := time.LoadLocation(s.Config.Timezone)
	if err != nil {
		return 0
	}
	local := now.In(loc)
	pending := map[string]struct{}{}
	reserve := func(intent uploadIntent) {
		id := intent.Manifest.ID
		if _, settled := s.SuccessfulUploads[id]; !settled && id != "" && id != exceptID && sameQuotaDay(intent.ReservedAt, local) {
			pending[id] = struct{}{}
		}
	}
	for _, intent := range s.Uploads {
		reserve(intent)
	}
	for _, intent := range s.DetachedUploads {
		reserve(intent)
	}
	return len(pending)
}

// Receipts and the verified local copy belong to the deployment. A namespace
// switch preserves incomplete receipts, but only the newly selected namespace
// may be checked and no PUT from a previous configuration is resumed.
func (s *controlState) selectDestination(config Config, now time.Time) {
	for _, intent := range s.Uploads {
		if !intent.ReceiptOnly || intent.ReservedAt == 0 {
			intent.ReservedAt = now.Unix()
		}
		intent.ReceiptOnly = true
		s.DetachedUploads = append(s.DetachedUploads, intent)
	}
	s.Uploads = map[string]uploadIntent{}
	s.DetachedUploads = slices.DeleteFunc(s.DetachedUploads, func(intent uploadIntent) bool {
		if !intent.matches(config) {
			return false
		}
		intent.RetryAt = 0
		s.Uploads[intent.Manifest.ID] = intent
		return true
	})
	s.Backups = []Backup{}
	s.UsedBytes, s.MetadataBytes = 0, 0
	s.InvalidBackups = map[string]string{}
	s.Cleanup = CleanupResult{}
	s.CapacityKnown = false
	s.BucketUsedBytes = 0
	s.BucketUsageKnown = false
	s.BucketUsageCheckedAt = 0
	s.BucketUsageError = ""
	s.BucketUsageErrorMessage = nil
}
