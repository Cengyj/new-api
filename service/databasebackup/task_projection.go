package databasebackup

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm/clause"
)

// The main database is a disposable view of the control store's task history.
// These task types are never claimed by the ordinary main-database scheduler.
func (m *Manager) projectTasks(tasks ...Task) {
	m.projectionMu.Lock()
	defer m.projectionMu.Unlock()
	if m.projectionRetryAt.IsZero() {
		m.projectionRetryAt = time.Now().Add(time.Minute)
	}
	if model.DB == nil || common.BusinessWork.Status().Phase != common.MaintenanceOpen {
		return
	}
	refreshHistory := len(tasks) == 0
	var currentTasks map[string]Task
	if refreshHistory || len(tasks) > 1 {
		state, err := m.store.read()
		if err != nil {
			common.SysError(common.LogText("Database backup task history could not be read for projection"))
			return
		}
		currentTasks = make(map[string]Task, len(state.Tasks))
		for i, task := range state.Tasks {
			currentTasks[task.ID] = task
			if refreshHistory && (task.ProjectionPending || i >= len(state.Tasks)-100) {
				tasks = append(tasks, task)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	acknowledged := map[string][]byte{}
	defer func() {
		if len(acknowledged) == 0 {
			return
		}
		// A whole batch gets one control commit. Compare the complete receipt;
		// two task transitions can share the same second in UpdatedAt.
		err := m.store.update(func(state *controlState) error {
			for i := range state.Tasks {
				task := &state.Tasks[i]
				previous, ok := acknowledged[task.ID]
				if !ok || !task.ProjectionPending {
					continue
				}
				current, err := common.Marshal(task)
				if err != nil {
					return err
				}
				if bytes.Equal(previous, current) {
					task.ProjectionPending = false
				}
			}
			return nil
		})
		if err != nil {
			common.SysError(common.LogText("Database backup task projection receipt could not be saved"))
		}
	}()
	for _, task := range tasks {
		// Earlier queued/progress notifications can arrive after completion.
		// Older terminal notifications can also arrive after a new receipt.
		current, found := currentTasks[task.ID]
		err := errBackupTaskNotFound
		if found {
			err = nil
		} else if currentTasks == nil {
			current, err = m.Task(task.ID)
		}
		if err != nil {
			if errors.Is(err, errBackupTaskNotFound) && (!task.terminal() || task.ProjectionPending) {
				// New receipts can only be cleared after a successful ACK. An
				// older notification must not overwrite that acknowledged result.
				continue
			}
			if !errors.Is(err, errBackupTaskNotFound) {
				common.SysError(common.LogText("Database backup task %s could not be read for projection", task.ID))
				return
			}
		} else {
			task = current
		}
		if err := projectTask(ctx, task); err != nil {
			common.SysError(common.LogText("Database backup task %s could not be projected to the main database", task.ID))
			return
		}
		if task.ProjectionPending {
			data, err := common.Marshal(task)
			if err != nil {
				return
			}
			acknowledged[task.ID] = data
		}
	}
}

func (state *controlState) invalidateTaskProjections() {
	for i := range state.Tasks {
		if state.Tasks[i].terminal() {
			state.Tasks[i].ProjectionPending = true
		}
	}
}

func projectTask(ctx context.Context, task Task) error {
	progress, err := common.Marshal(map[string]any{"phase": task.Phase, "progress": task.Progress, "backup_id": task.BackupID, "error_message": task.ErrorMessage})
	if err != nil {
		return err
	}
	result, err := common.Marshal(map[string]any{"message": task.Result})
	if err != nil {
		return err
	}
	projection := model.SystemTask{TaskID: task.ID, Type: task.Type, Status: model.SystemTaskStatus(task.Status), State: string(progress), Result: string(result), Payload: "{}", Error: task.Error, CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt}
	return model.DB.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task_id"}}, DoUpdates: clause.AssignmentColumns([]string{"type", "status", "state", "result", "error", "updated_at"})}).Create(&projection).Error
}
