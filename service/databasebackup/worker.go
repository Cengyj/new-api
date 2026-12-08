package databasebackup

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
)

func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started || m.closed {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	m.started, m.cancel = true, cancel
	m.wg.Go(func() {
		m.projectTasks()
		timer := time.NewTimer(time.Hour)
		defer timer.Stop()
		for ctx.Err() == nil {
			deadline := m.runNext(ctx)
			var next <-chan time.Time
			timer.Stop()
			if !deadline.IsZero() {
				timer.Reset(time.Until(deadline))
				next = timer.C
			}
			select {
			case <-ctx.Done():
				return
			case <-m.wake:
			case <-next:
			}
		}
	})
}

func (m *Manager) schedule(state *controlState) {
	if !state.Config.Enabled {
		return
	}
	active := map[string]bool{}
	for _, task := range state.Tasks {
		if task.Status == "pending" || task.Status == "running" {
			active[task.Type] = true
		}
	}
	now := time.Now().Unix()
	if check := state.nextUploadCheck(); check > 0 && check <= now && !active[TaskInventory] {
		appendTask(state, TaskInventory, "")
	}
	if state.Config.RetentionDays != nil && state.Cleanup.NextRunAt > 0 && state.Cleanup.NextRunAt <= now && !active[TaskCleanup] {
		appendTask(state, TaskCleanup, "")
		state.Cleanup.NextRunAt = now + 300
	}
	if state.Config.ScheduleEnabled && state.NextBackupAt > 0 && state.NextBackupAt <= now && !active[TaskBackup] {
		appendTask(state, TaskBackup, "")
		state.NextBackupAt += ((now-state.NextBackupAt)/state.Config.IntervalSeconds + 1) * state.Config.IntervalSeconds
	}
}

// A zero deadline means no unattended work is pending. Configuration, explicit
// tasks and confirmations wake the single executor through its buffered channel.
func (m *Manager) runNext(ctx context.Context) time.Time {
	state, readErr := m.store.read()
	if readErr != nil {
		common.SysError(common.LogText("Database backup control state could not be read"))
		return time.Now().Add(time.Minute)
	}
	restoreQueued := state.Recovery != nil && state.Recovery.Phase == "queued" && slices.ContainsFunc(state.Tasks, func(task Task) bool { return task.ID == state.Recovery.TaskID && task.Status == "pending" })
	if state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" && !restoreQueued {
		if time.Now().Before(m.recoveryRetryAt) {
			return m.recoveryRetryAt
		}
		m.recoveryRetryAt = time.Now().Add(time.Minute)
		// Recovery uses local rollback material and node coordination only. It
		// must continue even when R2 is unreachable or its switch is disabled.
		if err := m.recoverRestore(ctx, state.Recovery); err != nil {
			storeErr := m.store.update(func(state *controlState) error {
				for i := range state.Tasks {
					if state.Tasks[i].ID == state.Recovery.TaskID {
						state.Tasks[i].Error = err.Error()
						state.Tasks[i].UpdatedAt = time.Now().Unix()
						_ = errors.As(err, &state.Tasks[i].ErrorMessage)
					}
				}
				return nil
			})
			if storeErr != nil {
				common.SysError(common.LogText("Database restore retry status could not be saved"))
			}
			return m.recoveryRetryAt
		}
		if err := m.cleanupLocalWork(ctx, false); err != nil {
			common.SysError(common.LogText("Database backup work directory could not be reconciled after restore"))
		}
		m.projectTasks()
		return time.Now()
	}
	now := time.Now()
	var projections []Task
	for _, task := range state.Tasks {
		if task.ProjectionPending {
			projections = append(projections, task)
		}
	}
	var projectionDeadline time.Time
	if len(projections) != 0 {
		m.projectionMu.Lock()
		projectionDeadline = m.projectionRetryAt
		if !projectionDeadline.After(now) {
			// Only a scheduled retry advances the deadline. Unrelated task
			// notifications must never postpone an older unacknowledged receipt.
			m.projectionRetryAt = now.Add(time.Minute)
		}
		m.projectionMu.Unlock()
		if !projectionDeadline.After(now) {
			m.projectTasks(projections...)
			return time.Now()
		}
	}
	deadline := nextWork(state, now)
	if !projectionDeadline.IsZero() && (deadline.IsZero() || projectionDeadline.Before(deadline)) {
		deadline = projectionDeadline
	}
	var expiry time.Time
	for _, preflight := range state.Preflights {
		at := time.Unix(preflight.ExpiresAt, 0)
		if expiry.IsZero() || at.Before(expiry) {
			expiry = at
		}
	}
	// A consumed preflight belongs to Recovery. Only unconfirmed preflights
	// have a local expiry, independent of the remote switches.
	if !expiry.IsZero() && (deadline.IsZero() || expiry.Before(deadline)) {
		if expiry.After(now) {
			return expiry
		}
		if err := m.cleanupLocalWork(ctx, false); err != nil {
			common.SysError(common.LogText("Expired database restore preflights could not be removed"))
			return time.Now().Add(time.Minute)
		}
		return time.Now()
	}
	if deadline.IsZero() || deadline.After(now) {
		return deadline
	}
	var task Task
	var config Config
	err := m.store.update(func(state *controlState) error {
		if state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" && state.Recovery.Phase != "queued" {
			return nil
		}
		m.schedule(state)
		for i := range state.Tasks {
			if state.Tasks[i].Status == "pending" && (state.Config.Enabled || state.Tasks[i].manualAllowed(state.Config)) {
				state.Tasks[i].Status = "running"
				task = state.Tasks[i]
				config = state.Config
				break
			}
		}
		return nil
	})
	if err != nil {
		common.SysError(common.LogText("Database backup task could not be claimed"))
		return time.Now().Add(time.Minute)
	}
	if task.ID == "" {
		return time.Now().Add(time.Second)
	}
	operationCtx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	m.mu.Lock()
	m.activeCancel = cancel
	m.activeRevision = config.Revision
	m.mu.Unlock()
	// Never allow a worker panic to leave the control store pretending success.
	func() {
		defer func() {
			if recover() != nil {
				err = errors.New("Database backup task stopped unexpectedly")
			}
		}()
		err = m.execute(operationCtx, task, config)
	}()
	cancel()
	m.mu.Lock()
	m.activeCancel = nil
	m.mu.Unlock()
	if cleanupErr := m.cleanupLocalWork(ctx, false); cleanupErr != nil {
		err = errors.Join(err, cleanupErr)
	}
	// The operation may already have performed irreversible work. On a control
	// database write failure retry only its terminal receipt, never the operation.
	for {
		storeErr := m.finishTask(task, err)
		if storeErr == nil {
			break
		}
		common.SysError(common.LogText("Database backup task %s completion could not be saved", task.ID))
		select {
		case <-ctx.Done():
			return time.Time{}
		case <-time.After(time.Minute):
		}
	}
	if task.Type == TaskRestore {
		m.projectTasks()
	}
	return time.Now()
}

func (m *Manager) finishTask(task Task, err error) error {
	var receipt Task
	storeErr := m.store.update(func(state *controlState) error {
		for i := range state.Tasks {
			current := &state.Tasks[i]
			if current.ID != task.ID {
				continue
			}
			if task.Type == TaskRestore && current.terminal() {
				return nil
			}
			current.UpdatedAt = time.Now().Unix()
			if err == nil {
				current.Status, current.Phase, current.Progress = "succeeded", "completed", 100
				if task.Type == TaskPreflight {
					current.Phase = "awaiting_confirmation"
				}
			} else {
				current.Status, current.Phase, current.Error = "failed", "failed", err.Error()
				current.ErrorMessage = nil
				_ = errors.As(err, &current.ErrorMessage)
				if task.Type == TaskRestore && state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" {
					current.Status, current.Phase = "running", "rolling_back"
					if state.Recovery.Phase == "committed" || state.Recovery.Phase == "rollback_committed" {
						current.Phase = "refreshing"
					}
				}
			}
			current.ProjectionPending = current.terminal()
			receipt = *current
			return nil
		}
		// A lengthy restore may finish after its progress cookie expires.
		// Its already-committed receipt can then be cleared before this pass.
		if recovery := state.Recovery; task.Type == TaskRestore && recovery != nil &&
			(recovery.TaskID != task.ID || recovery.Phase == "completed" || recovery.Phase == "failed") {
			return nil
		}
		return errBackupTaskNotFound
	})
	if storeErr == nil && receipt.ID != "" {
		m.projectTasks(receipt)
	}
	return storeErr
}

func nextWork(state controlState, now time.Time) time.Time {
	for _, task := range state.Tasks {
		if task.Status == "pending" && (state.Config.Enabled || task.manualAllowed(state.Config)) {
			return now
		}
	}
	if !state.Config.Enabled {
		return time.Time{}
	}
	var next int64
	if state.Config.ScheduleEnabled {
		next = state.NextBackupAt
	}
	if expiry := state.Cleanup.NextRunAt; state.Config.RetentionDays != nil && expiry > 0 && (next == 0 || expiry < next) {
		next = expiry
	}
	if check := state.nextUploadCheck(); check > 0 && (next == 0 || check < next) {
		next = check
	}
	if next == 0 {
		return time.Time{}
	}
	return time.Unix(next, 0)
}

// RetryAt=0 in older control documents means immediately eligible. A legacy
// Attempts=4 marks an exhausted background retry; an explicit upload can still
// settle an existing object's receipt.
func (state *controlState) nextUploadCheck() int64 {
	if state.UploadCheckFailures >= 3 {
		return 0
	}
	var next int64
	for _, intent := range state.Uploads {
		if !intent.ReceiptOnly && intent.Attempts >= 4 || !intent.matches(state.Config) {
			continue
		}
		at := max(int64(1), intent.RetryAt, state.UploadCheckAfter)
		if next == 0 || at < next {
			next = at
		}
	}
	return next
}
