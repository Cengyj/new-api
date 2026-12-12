package databasebackup

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

const (
	TaskBackup        = "database_backup"
	TaskRestore       = "database_restore"
	TaskCleanup       = "database_cleanup"
	TaskInventory     = "database_inventory"
	TaskPreflight     = "database_restore_preflight"
	TaskLocalRepair   = "database_local_repair"
	TaskLocalReupload = "database_local_reupload"
	taskLogLimit      = 1000
)

var ErrInvalidBackupLogSelection = errors.New("Invalid backup log selection")

var errBackupTaskNotFound = errors.New("Backup task was not found")

type Manager struct {
	projectionMu      sync.Mutex
	projectionRetryAt time.Time // Protected by projectionMu.
	store             *Store
	engine            Engine
	lifecycle         RestoreLifecycle
	remoteFactory     func(Config, string, func() error) (remote, error)
	wake              chan struct{}
	mu                sync.Mutex
	cancel            context.CancelFunc
	activeCancel      context.CancelFunc
	activeRevision    int64
	started, closed   bool
	wg                sync.WaitGroup
	recoveryRetryAt   time.Time
}

func NewManager(dir string, engine Engine, lifecycle RestoreLifecycle) (*Manager, error) {
	store, err := OpenStore(dir)
	if err != nil {
		return nil, err
	}
	return &Manager{store: store, engine: engine, lifecycle: lifecycle, remoteFactory: newR2, wake: make(chan struct{}, 1)}, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	if m.activeCancel != nil {
		m.activeCancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
	return m.store.Close()
}

func (m *Manager) notify() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) SaveConfig(input ConfigInput) (Config, error) {
	var result Config
	var changedTasks []Task
	err := m.store.update(func(state *controlState) error {
		if input.Revision != state.Config.Revision {
			return errors.New("Backup configuration changed; refresh before saving")
		}
		config := input.Config
		config.AccountID = strings.TrimSpace(config.AccountID)
		config.Bucket = strings.TrimSpace(config.Bucket)
		config.Prefix = strings.TrimSpace(config.Prefix)
		config.SecretAccessKey = state.Config.SecretAccessKey
		if input.Secret != "" {
			config.SecretAccessKey = input.Secret
		}
		if config.AccessKeyID == "" {
			config.AccessKeyID = state.Config.AccessKeyID
		}
		if err := validateConfig(config, config.Enabled); err != nil {
			return err
		}
		if state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" {
			return errors.New("Backup settings cannot change during database restoration")
		}
		if !state.Config.ScheduleEnabled && config.ScheduleEnabled || config.IntervalSeconds != state.Config.IntervalSeconds {
			state.NextBackupAt = time.Now().Unix() + config.IntervalSeconds
		}
		if !config.ScheduleEnabled {
			state.NextBackupAt = 0
		}
		destinationChanged := !state.Config.sameDestination(config)
		if destinationChanged {
			state.selectDestination(config, time.Now())
		}
		refresh := config.Enabled && !state.Config.Enabled
		config.Revision = state.Config.Revision + 1
		config.SecretConfigured = config.SecretAccessKey != ""
		state.Config = config
		// Destructive work is always replanned from the newly selected policy.
		if len(state.PendingManifestDeletes) != 0 {
			// A delete may already be in flight. The old revision owns its receipt.
			state.CapacityKnown, state.BucketUsageKnown = false, false
		}
		state.PendingManifestDeletes = map[string]Manifest{}
		state.UploadCheckFailures, state.UploadCheckAfter = 0, 0
		for i := range state.Backups {
			state.Backups[i].ExpiresAt = nil
			if config.RetentionDays != nil && state.Backups[i].SnapshotAt > 0 {
				expiry := state.Backups[i].SnapshotAt + int64(*config.RetentionDays)*86400
				state.Backups[i].ExpiresAt = &expiry
			}
		}
		state.Cleanup.NextRunAt = 0
		if config.Enabled && config.RetentionDays != nil {
			state.Cleanup.NextRunAt = time.Now().Unix()
		}
		for i := range state.Tasks {
			if state.Tasks[i].Status == "pending" {
				refresh = refresh || (config.Enabled && !state.Tasks[i].Manual && state.Tasks[i].Type == TaskInventory)
				state.Tasks[i].Status = "failed"
				state.Tasks[i].ProjectionPending = true
				state.Tasks[i].Phase = "failed"
				state.Tasks[i].Error = "Backup settings changed or R2 backups were disabled"
				state.Tasks[i].UpdatedAt = time.Now().Unix()
				changedTasks = append(changedTasks, state.Tasks[i])
			}
		}
		if refresh {
			changedTasks = append(changedTasks, appendTask(state, TaskInventory, ""))
		}
		result = config
		result.SecretAccessKey = ""
		return nil
	})
	if err == nil {
		m.mu.Lock()
		if m.activeCancel != nil && m.activeRevision < result.Revision {
			m.activeCancel()
		}
		m.mu.Unlock()
		m.notify()
		if len(changedTasks) > 0 {
			m.projectTasks(changedTasks...)
		}
	}
	return result, err
}

func (m *Manager) Status(ctx context.Context) (Status, error) {
	state, err := m.store.read()
	if err != nil {
		return Status{}, err
	}
	now := time.Now()
	status := Status{Config: state.Config, Backups: state.Backups, Tasks: state.Tasks, Local: state.Local, Cleanup: state.Cleanup, UsedBytes: state.UsedBytes, MetadataBytes: state.MetadataBytes, CapacityKnown: state.CapacityKnown, DailyUsed: dailyUsed(state, now), DailyReserved: state.reservedUploads("", now), NextBackupAt: state.NextBackupAt, Executor: common.NodeName}
	status.LocalError = state.LocalError
	status.BucketUsedBytes = state.BucketUsedBytes
	status.BucketUsageKnown = state.BucketUsageKnown
	status.BucketUsageCheckedAt = state.BucketUsageCheckedAt
	status.BucketUsageError = state.BucketUsageError
	status.BucketUsageErrorMessage = state.BucketUsageErrorMessage
	status.Config.SecretAccessKey = ""
	status.Database, err = m.engine.Probe(ctx)
	if err != nil {
		status.Error = "Cannot inspect the current main database"
	}
	if m.lifecycle == nil {
		status.RestoreReason = "Database restore coordination is unavailable"
	} else if err := m.lifecycle.Ready(ctx); err != nil {
		status.RestoreReason = err.Error()
		_ = errors.As(err, &status.RestoreReasonMessage)
	} else {
		status.RestoreAvailable = status.Database.Supported
	}
	if !status.Database.Supported && status.RestoreReason == "" {
		status.RestoreReason = status.Database.Reason
	}
	slices.Reverse(status.Tasks)
	status.ClearableTaskIDs = []string{}
	for _, task := range status.Tasks {
		if state.canClearTaskLog(task, now.Unix()) {
			status.ClearableTaskIDs = append(status.ClearableTaskIDs, task.ID)
			if len(status.ClearableTaskIDs) == taskLogLimit {
				break
			}
		}
	}
	return status, nil
}

func (m *Manager) testRemote(input ConfigInput, bucketRequired bool) (remote, error) {
	state, err := m.store.read()
	if err != nil {
		return nil, err
	}
	if input.Revision != 0 && input.Revision != state.Config.Revision {
		return nil, errors.New("Backup configuration changed; refresh before saving")
	}
	config := input.Config
	if input.Secret != "" {
		config.SecretAccessKey = input.Secret
	} else {
		config.SecretAccessKey = state.Config.SecretAccessKey
	}
	if config.AccessKeyID == "" {
		config.AccessKeyID = state.Config.AccessKeyID
	}
	if config.Prefix == "" {
		config.Prefix = state.Config.Prefix
	}
	config.AccountID = strings.TrimSpace(config.AccountID)
	config.Bucket = strings.TrimSpace(config.Bucket)
	config.Prefix = strings.TrimSpace(config.Prefix)
	if _, err := r2Endpoint(config); err != nil {
		return nil, err
	}
	if config.SecretAccessKey == "" || config.AccessKeyID == "" {
		return nil, errors.New("R2 credentials are not configured")
	}
	if bucketRequired {
		if !bucketPattern.MatchString(config.Bucket) {
			return nil, errors.New("Invalid R2 bucket name")
		}
		if err := validatePrefix(config.Prefix); err != nil {
			return nil, err
		}
	}
	return m.remoteFactory(config, state.DeploymentID, nil)
}
func (m *Manager) TestConnection(ctx context.Context, input ConfigInput) error {
	r, err := m.testRemote(input, true)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Test(ctx)
}
func (m *Manager) ListBuckets(ctx context.Context, input ConfigInput) ([]string, bool, error) {
	r, err := m.testRemote(input, false)
	if err != nil {
		return nil, false, err
	}
	defer r.Close()
	return r.Buckets(ctx)
}

type manualTaskContextKey struct{}

// A manual request authorizes only its persisted task and configuration. It
// cannot authorize scheduled work or survive a configuration change/restart.
func (task Task) manualAllowed(config Config) bool {
	return task.Manual && task.ConfigRevision == config.Revision && slices.Contains([]string{TaskBackup, TaskInventory, TaskPreflight, TaskRestore, TaskLocalRepair, TaskLocalReupload}, task.Type)
}

func checkOperation(ctx context.Context, state controlState, config Config, retention bool) error {
	return state.operationPolicy().check(ctx, config.Revision, retention)
}

func (p operationPolicy) check(ctx context.Context, revision int64, retentionRequired bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if revision != p.revision {
		return errors.New("Backup settings changed or R2 backups were disabled")
	}
	if retentionRequired && (!p.enabled || !p.retention) {
		return errors.New("R2 retention cleanup is disabled")
	}
	id, _ := ctx.Value(manualTaskContextKey{}).(string)
	if p.enabled || id != "" && id == p.manualTask {
		return nil
	}
	return errors.New("Backup settings changed or R2 backups were disabled")
}

func (m *Manager) remoteFor(ctx context.Context, config Config) (remote, error) {
	state, err := m.store.read()
	if err != nil {
		return nil, err
	}
	// HTTP requests own cancellation. A probe's bounded cleanup context may
	// outlive its task, but it must still obey the committed revision and switch.
	policyCtx := context.WithoutCancel(ctx)
	guard := func() error { return m.checkConfig(policyCtx, config, false) }
	if err = checkOperation(ctx, state, config, false); err != nil {
		return nil, err
	}
	r, err := m.remoteFactory(config, state.DeploymentID, guard)
	if err != nil {
		return nil, err
	}
	return &taskRemote{remote: r}, nil
}

func appendTask(state *controlState, kind, backupID string) Task {
	now := time.Now().Unix()
	task := Task{ID: uuid.NewString(), ConfigRevision: state.Config.Revision, Type: kind, Status: "pending", Phase: "queued", BackupID: backupID, CreatedAt: now, UpdatedAt: now}
	state.Tasks = append(state.Tasks, task)
	if excess := len(state.Tasks) - taskLogLimit; excess > 0 {
		// Projection outages can temporarily protect more than the limit.
		// Once acknowledged, remove the oldest eligible receipts in one pass.
		state.Tasks = slices.DeleteFunc(state.Tasks, func(t Task) bool {
			if excess == 0 || !state.canClearTaskLog(t, now) {
				return false
			}
			excess--
			return true
		})
	}
	return task
}

// Finished preflights can still be confirmed. A restore also owns its task
// receipt until recovery is final and its independent progress cookie expires.
func (state *controlState) canClearTaskLog(task Task, now int64) bool {
	if !task.terminal() || task.ProjectionPending {
		return false
	}
	if preflight, ok := state.Preflights[task.ID]; ok && preflight.ExpiresAt > now && preflight.Revision == state.Config.Revision {
		return false
	}
	if recovery := state.Recovery; recovery != nil && recovery.TaskID == task.ID {
		return (recovery.Phase == "completed" || recovery.Phase == "failed") && recovery.StatusTokenExpiresAt <= now
	}
	return true
}

// ClearTaskLogs rechecks the confirmed selection against the committed queue.
// The independent system task history keeps its own retention policy.
func (m *Manager) ClearTaskLogs(ids []string) (int, error) {
	if len(ids) == 0 || len(ids) > taskLogLimit {
		return 0, ErrInvalidBackupLogSelection
	}
	selected := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if uuid.Validate(id) != nil {
			return 0, ErrInvalidBackupLogSelection
		}
		selected[id] = struct{}{}
	}
	var deleted int
	err := m.store.update(func(state *controlState) error {
		now := time.Now().Unix()
		before := len(state.Tasks)
		state.Tasks = slices.DeleteFunc(state.Tasks, func(task Task) bool {
			_, requested := selected[task.ID]
			return requested && state.canClearTaskLog(task, now)
		})
		deleted = before - len(state.Tasks)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (m *Manager) Enqueue(ctx context.Context, kind, backupID string) (Task, error) {
	if !slices.Contains([]string{TaskBackup, TaskInventory, TaskCleanup, TaskPreflight, TaskLocalRepair, TaskLocalReupload}, kind) {
		return Task{}, errors.New("Unknown database backup operation")
	}
	if kind == TaskBackup || kind == TaskPreflight || kind == TaskLocalReupload {
		info, err := m.engine.Probe(ctx)
		if err != nil {
			return Task{}, err
		}
		if !info.Supported {
			return Task{}, errors.New(info.Reason)
		}
	}
	if kind == TaskPreflight {
		if _, err := uuid.Parse(backupID); err != nil {
			return Task{}, errors.New("Invalid backup ID")
		}
		if m.lifecycle == nil {
			return Task{}, errors.New("Database restore coordination is unavailable")
		}
		if err := m.lifecycle.Ready(ctx); err != nil {
			return Task{}, err
		}
	}
	var task Task
	err := m.store.update(func(state *controlState) error {
		manual := kind == TaskBackup || kind == TaskInventory || kind == TaskPreflight || kind == TaskLocalRepair || kind == TaskLocalReupload
		if !state.Config.Enabled && !manual {
			return errors.New("R2 backups are disabled")
		}
		connectionOnly := kind == TaskInventory || kind == TaskPreflight || kind == TaskLocalRepair
		if err := validateConfig(state.Config, !connectionOnly); err != nil {
			return err
		}
		if connectionOnly {
			if err := validateR2Connection(state.Config); err != nil {
				return err
			}
		}
		for i, existing := range state.Tasks {
			if existing.ConfigRevision == state.Config.Revision && existing.Type == kind && existing.BackupID == backupID && (existing.Status == "pending" || existing.Status == "running") {
				if manual && existing.Status == "pending" {
					existing.Manual = true
					state.Tasks[i] = existing
				}
				task = existing
				return nil
			}
		}
		task = appendTask(state, kind, backupID)
		task.Manual = manual
		state.Tasks[len(state.Tasks)-1] = task
		return nil
	})
	if err == nil {
		m.projectTasks(task)
		m.notify()
	}
	return task, err
}

func (m *Manager) cachedTask(id string) (Task, bool, error) {
	m.store.mu.Lock()
	receipt := m.store.receipt
	m.store.mu.Unlock()
	if receipt.id == id && receipt.data != nil {
		var task Task
		err := common.Unmarshal(receipt.data, &task)
		return task, true, err
	}
	return Task{}, false, nil
}

func (m *Manager) Task(id string) (Task, error) {
	if task, found, err := m.cachedTask(id); found {
		return task, err
	}
	state, err := m.store.read()
	if err != nil {
		return Task{}, err
	}
	for _, task := range state.Tasks {
		if task.ID == id {
			return task, nil
		}
	}
	return Task{}, errBackupTaskNotFound
}

func (m *Manager) taskPhase(taskID, phase string, progress int) error {
	var receipt Task
	err := m.store.update(func(state *controlState) error {
		for i := range state.Tasks {
			if state.Tasks[i].ID == taskID {
				state.Tasks[i].Phase = phase
				state.Tasks[i].Progress = progress
				state.Tasks[i].UpdatedAt = time.Now().Unix()
				receipt = state.Tasks[i]
				return nil
			}
		}
		return errors.New("Backup task was not found")
	})
	if err == nil {
		m.projectTasks(receipt)
	}
	return err
}

func (m *Manager) execute(ctx context.Context, task Task, config Config) error {
	if task.Manual && !task.manualAllowed(config) {
		return errors.New("Backup settings changed or R2 backups were disabled")
	}
	if task.Type == TaskRestore {
		return m.executeRestore(ctx, task)
	}
	if task.manualAllowed(config) {
		ctx = context.WithValue(ctx, manualTaskContextKey{}, task.ID)
	}
	r, err := m.remoteFor(ctx, config)
	if err != nil {
		return err
	}
	defer r.Close()
	if task.Type == TaskInventory || task.Type == TaskCleanup && config.Enabled && config.RetentionDays != nil {
		if err = m.invalidateBucketUsage(ctx, config); err != nil {
			return err
		}
		defer m.refreshBucketUsage(ctx, r, config)
	}
	// Retention and restore preflight remain independent of upload retries.
	// New uploads first reconcile receipts so a lost response cannot evade quota.
	// Explicit history refresh only reads the inventory, even when automatic
	// work is enabled. With automation off, an explicit backup reconciles
	// completed uploads for quota accounting but never retries absent objects.
	if task.Type == TaskInventory && !task.Manual || task.Type == TaskBackup || task.Type == TaskLocalReupload {
		if err = m.reconcileUploads(ctx, r, task, config); err != nil {
			return err
		}
	}
	switch task.Type {
	case TaskInventory:
		_, err = m.inventory(ctx, r, task.ID, config)
		return err
	case TaskCleanup:
		_, err = m.cleanup(ctx, r, task.ID, config, nil)
		return err
	case TaskBackup:
		return m.backup(ctx, r, task, config, false)
	case TaskLocalReupload:
		return m.backup(ctx, r, task, config, true)
	case TaskPreflight:
		return m.preflight(ctx, r, task, config)
	case TaskLocalRepair:
		state, err := m.store.read()
		if err != nil {
			return err
		}
		inv, err := m.inventory(ctx, r, task.ID, config)
		if err != nil {
			return err
		}
		for _, backup := range inv.Backups {
			if backup.Restorable {
				return m.retainLocal(ctx, r, backup.Manifest, state.Local, config)
			}
		}
		return errors.New("No verified cloud backup is available for local repair")
	default:
		return errors.New("Unknown database backup operation")
	}
}
