package databasebackup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

func (m *Manager) preflight(ctx context.Context, r remote, task Task, config Config) error {
	if err := CleanupEnginePreflights(ctx, filepath.Join(m.store.Dir, "work")); err != nil {
		return err
	}
	info, err := m.engine.Probe(ctx)
	if err != nil {
		return err
	}
	if !info.Supported {
		return errors.New(info.Reason)
	}
	inv, err := m.inventory(ctx, r, task.ID, config)
	if err != nil {
		return err
	}
	var selected *Backup
	for i := range inv.Backups {
		if inv.Backups[i].ID == task.BackupID && inv.Backups[i].Restorable {
			selected = &inv.Backups[i]
			break
		}
	}
	if selected == nil {
		return errors.New("The selected backup is not available for restoration")
	}
	if selected.Engine != info.Engine {
		return errors.New("The backup engine does not match the current main database")
	}
	if err = m.checkRestoreSpace(ctx, selected.Manifest, info.Name); err != nil {
		return err
	}
	path := filepath.Join(m.store.Dir, "work", task.ID+".restore")
	if err = m.taskPhase(task.ID, "downloading", 25); err != nil {
		return err
	}
	if err = r.Download(ctx, selected.Manifest, path); err != nil {
		if !errors.Is(err, ErrBackupSize) && !errors.Is(err, ErrBackupChecksum) {
			return err
		}
		// Record the rejection locally even if the manifest cannot be updated.
		// Both the control transaction and the R2 request check the task revision.
		localErr := m.store.update(func(state *controlState) error {
			if err := checkOperation(ctx, *state, config, false); err != nil {
				return err
			}
			state.InvalidBackups[selected.ID] = err.Error()
			state.BucketUsageKnown = false
			for i := range state.Backups {
				if state.Backups[i].ID == selected.ID {
					state.Backups[i].Restorable = false
					state.Backups[i].Reason = err.Error()
				}
			}
			return nil
		})
		invalid := selected.Manifest
		invalid.VerifiedAt = 0
		remoteErr := r.PutManifest(ctx, invalid)
		return errors.Join(err, localErr, remoteErr)
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(path)
		}
	}()
	if err = m.taskPhase(task.ID, "preflight", 75); err != nil {
		return err
	}
	if err = m.engine.ValidateArchive(ctx, path, selected.Manifest); err != nil {
		return err
	}
	if err = syncDirectory(filepath.Dir(path)); err != nil {
		return errors.New("The database backup could not be persisted to disk")
	}
	preflight := savedPreflight{Preflight: Preflight{ID: task.ID, BackupID: selected.ID, TargetFingerprint: info.Fingerprint, TargetName: info.Name, Manifest: selected.Manifest, ExpiresAt: time.Now().Add(15 * time.Minute).Unix()}, FilePath: path, Revision: config.Revision}
	if err = m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		state.Preflights[task.ID] = preflight
		return nil
	}); err != nil {
		return err
	}
	keep = true
	return m.taskPhase(task.ID, "awaiting_confirmation", 100)
}

func (m *Manager) Preflight(id string) (Preflight, error) {
	state, err := m.store.read()
	if err != nil {
		return Preflight{}, err
	}
	preflight, err := state.confirmablePreflight(id)
	return preflight.Preflight, err
}

func (state *controlState) confirmablePreflight(id string) (savedPreflight, error) {
	preflight, ok := state.Preflights[id]
	if !ok || preflight.ID != id || preflight.Manifest.ID != preflight.BackupID ||
		!slices.ContainsFunc(state.Tasks, func(t Task) bool {
			return t.ID == id && t.Type == TaskPreflight && t.Status == "succeeded" && t.BackupID == preflight.BackupID
		}) {
		return savedPreflight{}, errors.New("Restore preflight is not ready")
	}
	if preflight.ExpiresAt <= time.Now().Unix() || preflight.Revision != state.Config.Revision {
		return savedPreflight{}, errors.New("Restore preflight expired; run it again")
	}
	return preflight, nil
}

// RestorePreflightStatus reconciles a lost execute response using one committed
// view of the preflight, its task and the resulting restore. No proof is issued.
func (m *Manager) RestorePreflightStatus(id string) (Preflight, *Task, error) {
	if id == "" {
		return Preflight{}, nil, errBackupTaskNotFound
	}
	if task, found, err := m.cachedTask(id); found && err == nil && task.Type == TaskPreflight && (task.Status == "pending" || task.Status == "running") {
		return Preflight{}, &task, nil
	}
	state, err := m.store.read()
	if err != nil {
		return Preflight{}, nil, err
	}
	var legacyTaskID string
	if record := state.Recovery; record != nil && record.Preflight.ID == id {
		legacyTaskID = record.TaskID
	}
	var original *Task
	for i := range state.Tasks {
		task := &state.Tasks[i]
		if task.Type == TaskRestore && (task.PreflightID == id || task.ID == legacyTaskID) {
			return Preflight{}, task, nil
		}
		if task.ID == id && task.Type == TaskPreflight {
			original = task
		}
	}
	if original == nil {
		return Preflight{}, nil, errBackupTaskNotFound
	}
	if original.Status == "pending" || original.Status == "running" {
		return Preflight{}, original, nil
	}
	if original.ErrorMessage != nil {
		return Preflight{}, nil, original.ErrorMessage
	}
	if original.Error != "" {
		return Preflight{}, nil, errors.New(original.Error)
	}
	preflight, err := state.confirmablePreflight(id)
	return preflight.Preflight, nil, err
}

func (m *Manager) checkRestoreSpace(ctx context.Context, manifest Manifest, targetName string) error {
	needed := manifest.Size * 2
	if engine, ok := m.engine.(interface {
		RestoreSpace(context.Context) (RestoreSpaceInfo, error)
	}); ok {
		space, err := engine.RestoreSpace(ctx)
		if err != nil {
			return err
		}
		if manifest.Engine == string(common.DatabaseTypeSQLite) {
			// The atomic replacement is staged on the target database's volume.
			// Either the selected snapshot or the current database (on rollback)
			// must fit there even when the backup volume has ample space.
			if err := checkDatabaseDiskSpace(targetName, max(manifest.Size, space.CurrentDatabaseBytes)); err != nil {
				return err
			}
		}
		needed = max(needed, manifest.Size+space.LocalRequiredBytes, manifest.Size+manifest.DatabaseBytes*3+(256<<20))
	}
	return checkSpace(m.store.Dir, needed)
}

var errRestoreTargetChanged = errors.New("The target database changed after restore preflight")

func (info DatabaseInfo) checkRestoreTarget(fingerprint string) error {
	if fingerprint == "" || info.Fingerprint != fingerprint {
		return errRestoreTargetChanged
	}
	if !info.Supported {
		return errors.New(info.Reason)
	}
	return nil
}

func tokenHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

// BeginRestore runs only after the caller has consumed a session-bound step-up
// proof. The independent receipt prevents replay across a main-DB rollback.
func (m *Manager) BeginRestore(ctx context.Context, preflightID, proof string) (Task, string, error) {
	if m.lifecycle == nil {
		return Task{}, "", errors.New("Database restore coordination is unavailable")
	}
	if err := m.lifecycle.Ready(ctx); err != nil {
		return Task{}, "", err
	}
	info, err := m.engine.Probe(ctx)
	if err != nil {
		return Task{}, "", err
	}
	if !info.Supported {
		return Task{}, "", errors.New(info.Reason)
	}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return Task{}, "", err
	}
	token := hex.EncodeToString(secret)
	proofDigest := tokenHash(proof)
	var task Task
	err = m.store.update(func(state *controlState) error {
		if proof == "" {
			return errors.New("A database restore authorization is required")
		}
		if _, used := state.ConsumedProofs[proofDigest]; used {
			return errors.New("This restore authorization has already been used")
		}
		if state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" {
			return errors.New("A database restore is already in progress")
		}
		preflight, err := state.confirmablePreflight(preflightID)
		if err != nil {
			return errors.New("Restore preflight expired; run it again")
		}
		if err := info.checkRestoreTarget(preflight.TargetFingerprint); err != nil {
			return err
		}
		task = appendTask(state, TaskRestore, preflight.BackupID)
		task.PreflightID = preflightID
		// Only this proof-consuming path can authorize an actual restore. The
		// scheduling switch controls unattended work, not this confirmed action.
		task.Manual = true
		state.Tasks[len(state.Tasks)-1] = task
		state.Recovery = &recoveryRecord{TaskID: task.ID, Phase: "queued", Preflight: preflight, StatusTokenHash: tokenHash(token), StatusTokenExpiresAt: time.Now().Add(24 * time.Hour).Unix()}
		state.ConsumedProofs[proofDigest] = task.ID
		delete(state.Preflights, preflightID)
		return nil
	})
	if err != nil {
		return Task{}, "", err
	}
	m.notify()
	return task, token, nil
}

var ErrRestoreProgressAuthorization = errors.New("Restore progress authorization expired")

func (m *Manager) RestoreStatus(taskID, token string) (Task, error) {
	if len(token) != 2*sha256.Size {
		return Task{}, ErrRestoreProgressAuthorization
	}
	state, err := m.store.read()
	if err != nil {
		return Task{}, err
	}
	r := state.Recovery
	if r == nil || r.TaskID != taskID || r.StatusTokenExpiresAt <= time.Now().Unix() || subtle.ConstantTimeCompare([]byte(r.StatusTokenHash), []byte(tokenHash(token))) != 1 {
		return Task{}, ErrRestoreProgressAuthorization
	}
	i := slices.IndexFunc(state.Tasks, func(task Task) bool { return task.ID == taskID })
	if i < 0 {
		return Task{}, errors.New("Backup task was not found")
	}
	return state.Tasks[i], nil
}

func (m *Manager) recoveryPhase(taskID, phase string) error {
	return m.store.update(func(state *controlState) error {
		r := state.Recovery
		if r == nil || r.TaskID != taskID {
			return errors.New("Restore recovery record is missing")
		}
		i := slices.IndexFunc(state.Tasks, func(t Task) bool { return t.ID == taskID && t.Type == TaskRestore })
		if i < 0 {
			return errBackupTaskNotFound
		}
		task := &state.Tasks[i]
		switch {
		case phase == "draining" && r.Phase == "queued":
			task.Phase, task.Progress = phase, 15
		case phase == "frozen" && r.Phase == "draining":
			task.Phase, task.Progress = "rollback_point", 25
		case phase == "committed" && r.Phase == "restoring", phase == "rollback_committed" && r.Phase == "rolling_back":
			task.Phase, task.Progress = phase, 95
		default:
			return errors.New("Unknown database restore recovery phase")
		}
		task.UpdatedAt = time.Now().Unix()
		r.Phase = phase
		return nil
	})
}

// A failed release is retried without changing the committed database.
func (r *recoveryRecord) retryPhase() string {
	switch r.Phase {
	case "committed", "rollback_committed":
		return r.Phase
	case "queued", "draining", "frozen":
		return "aborting"
	default:
		return "rolling_back"
	}
}

func (m *Manager) recheckRestore(ctx context.Context, preflight savedPreflight, revision int64) error {
	if preflight.ExpiresAt <= time.Now().Unix() || preflight.Revision != revision {
		return errors.New("Restore preflight expired; run it again")
	}
	info, err := m.engine.Probe(ctx)
	if err != nil {
		return err
	}
	if err = info.checkRestoreTarget(preflight.TargetFingerprint); err != nil {
		return err
	}
	if err = m.checkRestoreSpace(ctx, preflight.Manifest, info.Name); err != nil {
		return err
	}
	return m.engine.ValidateArchive(ctx, preflight.FilePath, preflight.Manifest)
}

func (m *Manager) executeRestore(ctx context.Context, task Task) error {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	record := state.Recovery
	if record == nil || record.TaskID != task.ID || record.Phase != "queued" {
		return errors.New("Restore recovery record is missing")
	}
	if err = m.recheckRestore(ctx, record.Preflight, state.Config.Revision); err != nil {
		return errors.Join(err, m.finishRestore(task.ID, err))
	}
	if err = m.recoveryPhase(task.ID, "draining"); err != nil {
		return err
	}
	m.projectTasks(task)
	drainCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err = m.lifecycle.Freeze(drainCtx, task.ID)
	cancel()
	if err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	// From here on neither request cancellation nor R2 availability may abandon
	// the database halfway through replacement. Recovery is exclusively local.
	ctx, stop := context.WithTimeout(common.MaintenanceContext(context.WithoutCancel(ctx)), 6*time.Hour)
	defer stop()
	if err = m.recoveryPhase(task.ID, "frozen"); err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	if err = m.checkRestoreSpace(ctx, record.Preflight.Manifest, record.Preflight.TargetName); err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	rollbackPath := filepath.Join(m.store.Dir, "work", task.ID+".rollback")
	archive, err := m.engine.Export(ctx, rollbackPath)
	if err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	info, err := m.engine.Probe(ctx)
	if err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	if err = info.checkRestoreTarget(record.Preflight.TargetFingerprint); err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	rollback := Manifest{ID: uuid.NewString(), DeploymentID: state.DeploymentID, Engine: info.Engine, DatabaseName: info.Name, DatabaseVersion: info.Version, ToolVersion: archive.ToolVersion, ApplicationVersion: common.Version, ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, SnapshotAt: archive.SnapshotAt, Size: archive.Size, SHA256: archive.SHA256}
	rollback.DatabaseBytes = archive.DatabaseBytes
	if err = m.engine.ValidateArchive(ctx, rollbackPath, rollback); err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	if lifecycle, ok := m.lifecycle.(interface {
		PrepareOverwrite(context.Context, string) error
	}); ok {
		if err = lifecycle.PrepareOverwrite(ctx, task.ID); err != nil {
			return m.cancelBeforeOverwrite(ctx, task.ID, err)
		}
	}
	// Serialize with projection acknowledgments from the previous database.
	// The frozen gate prevents any new projection until the replacement is safe.
	m.projectionMu.Lock()
	err = m.store.update(func(state *controlState) error {
		if state.Recovery == nil || state.Recovery.TaskID != task.ID || state.Recovery.Phase != "frozen" {
			return errors.New("Restore recovery record is missing")
		}
		state.Recovery.Rollback = rollback
		state.Recovery.RollbackPath = rollbackPath
		state.Recovery.Phase = "restoring"
		state.invalidateTaskProjections()
		return nil
	})
	m.projectionMu.Unlock()
	if err != nil {
		return m.cancelBeforeOverwrite(ctx, task.ID, err)
	}
	ctx = context.WithValue(ctx, sqliteStageKey{}, rollback.ID)
	if err = m.applyRestore(ctx, task.ID, record.Preflight); err != nil {
		if rollbackErr := m.rollback(ctx, task.ID, err); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	if err = m.lifecycle.Resume(ctx, task.ID); err != nil {
		return errors.New("Database restored; some nodes are waiting to resume")
	}
	return m.finishRestore(task.ID, nil)
}

func (m *Manager) applyRestore(ctx context.Context, taskID string, preflight savedPreflight) error {
	if err := m.taskPhase(taskID, "restoring", 45); err != nil {
		return err
	}
	if err := m.engine.Restore(ctx, preflight.FilePath, preflight.Manifest, preflight.TargetFingerprint); err != nil {
		return err
	}
	if err := m.taskPhase(taskID, "validating", 75); err != nil {
		return err
	}
	if err := m.engine.VerifyPostRestore(ctx); err != nil {
		return err
	}
	if err := m.taskPhase(taskID, "refreshing", 85); err != nil {
		return err
	}
	if err := m.lifecycle.Reload(ctx, taskID); err != nil {
		return err
	}
	return m.recoveryPhase(taskID, "committed")
}

func (m *Manager) cancelBeforeOverwrite(ctx context.Context, taskID string, cause error) error {
	saveErr := m.store.update(func(state *controlState) error {
		r := state.Recovery
		if r == nil || r.TaskID != taskID || (r.Phase != "draining" && r.Phase != "frozen") {
			return errors.New("Restore recovery record is missing")
		}
		if !errors.As(cause, &r.Failure) {
			r.Failure = common.NewMessage(cause.Error())
		}
		return nil
	})
	if saveErr != nil {
		return errors.Join(cause, saveErr)
	}
	if err := m.lifecycle.Resume(context.WithoutCancel(ctx), taskID); err != nil {
		return errors.New("Restore precheck failed; some nodes remain paused")
	}
	return errors.Join(cause, m.finishRestore(taskID, cause))
}

func (m *Manager) rollback(ctx context.Context, taskID string, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Hour)
	defer cancel()
	var record recoveryRecord
	m.projectionMu.Lock()
	err := m.store.update(func(state *controlState) error {
		r := state.Recovery
		if r == nil || r.TaskID != taskID {
			return errors.New("Restore recovery record is missing")
		}
		if r.Phase != "restoring" && r.Phase != "rolling_back" {
			return errors.New("Unknown database restore recovery phase")
		}
		r.Phase = "rolling_back"
		state.invalidateTaskProjections()
		if r.Failure == nil && !errors.As(cause, &r.Failure) {
			r.Failure = common.NewMessage(cause.Error())
		}
		record = *r
		return nil
	})
	m.projectionMu.Unlock()
	if err != nil {
		return err
	}
	if err = m.taskPhase(taskID, "rolling_back", 80); err != nil {
		return err
	}
	if err = verifyLocal(ctx, record.RollbackPath, record.Rollback); err != nil {
		return errors.New("Rollback copy verification failed; service remains paused")
	}
	if lifecycle, ok := m.lifecycle.(interface {
		PrepareOverwrite(context.Context, string) error
	}); ok {
		if err = lifecycle.PrepareOverwrite(ctx, taskID); err != nil {
			return err
		}
	}
	ctx = context.WithValue(ctx, sqliteStageKey{}, record.Rollback.ID)
	if err = m.engine.Restore(ctx, record.RollbackPath, record.Rollback, record.Preflight.TargetFingerprint); err != nil {
		if errors.Is(err, errRestoreTargetChanged) {
			return err
		}
		return errors.New("Database rollback failed; service remains paused")
	}
	if err = m.engine.VerifyPostRestore(ctx); err != nil {
		return errors.New("Database rollback validation failed; service remains paused")
	}
	if err = m.lifecycle.Reload(ctx, taskID); err != nil {
		return errors.New("Rollback cache refresh failed; service remains paused")
	}
	if err = m.recoveryPhase(taskID, "rollback_committed"); err != nil {
		return err
	}
	if err = m.lifecycle.Resume(ctx, taskID); err != nil {
		return errors.New("Database rolled back; some nodes are waiting to resume")
	}
	return m.finishRestore(taskID, cause)
}

// The recovery marker and the task visible to the operator reach their final
// state in one control-store transaction. The original failure survives a
// second interruption while the coordinator is releasing the rollback.
func (m *Manager) finishRestore(taskID string, cause error) error {
	var receipt Task
	err := m.store.update(func(state *controlState) error {
		r := state.Recovery
		if r == nil || r.TaskID != taskID {
			return errors.New("Restore recovery record is missing")
		}
		i := slices.IndexFunc(state.Tasks, func(task Task) bool { return task.ID == taskID })
		if i < 0 {
			return errors.New("Backup task was not found")
		}
		rolledBack := r.Phase == "rollback_committed"
		switch r.Phase {
		case "committed":
			r.Phase = "completed"
		case "queued", "draining", "frozen", "rollback_committed":
			if r.Failure == nil {
				if cause == nil {
					cause = errRestoreInterrupted
				}
				if !errors.As(cause, &r.Failure) {
					r.Failure = common.NewMessage(cause.Error())
				}
			}
			r.Phase = "failed"
		default:
			return errors.New("Unknown database restore recovery phase")
		}
		r.finishTask(&state.Tasks[i], rolledBack)
		receipt = state.Tasks[i]
		return nil
	})
	if err == nil {
		m.projectTasks(receipt)
	}
	return err
}

var errRestoreInterrupted = errors.New("The database restore was interrupted")

func (r *recoveryRecord) finishTask(task *Task, rolledBack bool) {
	task.ProjectionPending = true
	task.UpdatedAt = time.Now().Unix()
	task.Phase = r.Phase
	if r.Phase == "completed" {
		task.Status, task.Progress = "succeeded", 100
		task.Error, task.ErrorMessage = "", nil
		return
	}
	task.Status = "failed"
	task.ErrorMessage = r.Failure
	task.Error = errRestoreInterrupted.Error()
	if r.Failure != nil {
		task.Error = r.Failure.Error()
	}
	if rolledBack {
		task.Result = "The previous database was recovered"
	}
}

func (m *Manager) recoverRestore(ctx context.Context, record *recoveryRecord) error {
	if m.lifecycle == nil {
		return errors.New("Unfinished database restore requires its coordinator")
	}
	ctx = common.MaintenanceContext(ctx)
	switch record.Phase {
	case "restoring", "rolling_back":
		return m.rollback(ctx, record.TaskID, errRestoreInterrupted)
	case "queued", "draining", "frozen", "committed", "rollback_committed":
		if err := m.lifecycle.Resume(ctx, record.TaskID); err != nil {
			if common.BusinessWork.Status().Phase != common.MaintenanceOpen {
				return err
			}
			// The local database is safe for normal startup. Keep the release
			// pending until the other nodes acknowledge the same generation.
			return m.store.update(func(state *controlState) error {
				for i := range state.Tasks {
					task := &state.Tasks[i]
					if task.ID == record.TaskID {
						task.Status, task.Phase = "running", record.retryPhase()
						task.UpdatedAt, task.Error = time.Now().Unix(), err.Error()
						task.ErrorMessage = nil
						_ = errors.As(err, &task.ErrorMessage)
						return nil
					}
				}
				return errors.New("Backup task was not found")
			})
		}
		return m.finishRestore(record.TaskID, errRestoreInterrupted)
	default:
		return errors.New("Unknown database restore recovery phase")
	}
}

// Recover owns boot-time reconciliation. A running executor retries only its
// outstanding restore, leaving manual tasks admitted since boot in the queue.
func (m *Manager) Recover(ctx context.Context) error {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	// Older executors may have committed the database without persisting
	// projection invalidation. Persist it before the committed marker can be
	// finalized, so another restart cannot lose the reconstruction obligation.
	committed := state.Recovery != nil && (state.Recovery.Phase == "committed" || state.Recovery.Phase == "rollback_committed")
	if committed {
		m.projectionMu.Lock()
		err = m.store.update(func(state *controlState) error {
			state.invalidateTaskProjections()
			return nil
		})
		m.projectionMu.Unlock()
		if err != nil {
			return err
		}
	}
	if record := state.Recovery; record != nil && record.Phase != "completed" && record.Phase != "failed" {
		if err = m.recoverRestore(ctx, record); err != nil {
			return err
		}
	}
	err = m.store.update(func(state *controlState) error {
		for i := range state.Tasks {
			task := &state.Tasks[i]
			if task.Status != "running" && task.Status != "pending" {
				continue
			}
			if record := state.Recovery; record != nil && task.ID == record.TaskID {
				// Older executors committed the terminal marker and the task in
				// separate writes. Repair an interrupted handoff on first boot.
				if record.Phase == "completed" || record.Phase == "failed" {
					record.finishTask(task, record.Phase == "failed" && record.RollbackPath != "")
				}
				continue
			}
			task.Status, task.Phase = "failed", "failed"
			task.ProjectionPending = true
			task.Error = "The executor restarted; remote uploads will be reconciled when enabled"
			task.UpdatedAt = time.Now().Unix()
		}
		state.Cleanup.NextRunAt = 0
		if state.Config.Enabled {
			appendTask(state, TaskInventory, "")
			if state.Config.RetentionDays != nil {
				state.Cleanup.NextRunAt = time.Now().Unix()
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Scratch cleanup failures affect future restore preflight, never the
	// availability of a healthy main database. Keep their durable markers.
	if cleanupErr := CleanupEnginePreflights(ctx, filepath.Join(m.store.Dir, "work")); cleanupErr != nil {
		if err := m.store.update(func(state *controlState) error {
			appendTask(state, TaskPreflight, "")
			task := &state.Tasks[len(state.Tasks)-1]
			task.Status, task.Phase, task.Error = "failed", "failed", cleanupErr.Error()
			task.ProjectionPending = true
			_ = errors.As(cleanupErr, &task.ErrorMessage)
			return nil
		}); err != nil {
			common.SysError(common.LogText("Database restore preflight cleanup failure could not be recorded"))
		}
	}
	return m.cleanupLocalWork(ctx, true)
}
