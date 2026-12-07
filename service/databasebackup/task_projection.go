package databasebackup

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm/clause"
)

// The main database is a disposable view of the control store's task history.
// These task types are never claimed by the ordinary main-database scheduler.
func (m *Manager) projectTasks(tasks ...Task) {
	if model.DB == nil || common.BusinessWork.Status().Phase != common.MaintenanceOpen {
		return
	}
	m.projectionMu.Lock()
	defer m.projectionMu.Unlock()
	refreshHistory := len(tasks) == 0
	if refreshHistory {
		state, err := m.store.read()
		if err != nil {
			common.SysError(common.LogText("Database backup task history could not be read for projection"))
			return
		}
		tasks = state.Tasks[max(0, len(state.Tasks)-100):]
	}
	for _, task := range tasks {
		// Earlier queued/progress notifications can arrive after completion.
		// Terminal notifications carry the committed receipt even when the
		// operator clears it before this projection acquires the lock.
		if !refreshHistory && !task.terminal() {
			current, err := m.Task(task.ID)
			if errors.Is(err, errBackupTaskNotFound) {
				continue
			}
			if err != nil {
				common.SysError(common.LogText("Database backup task %s could not be read for projection", task.ID))
				return
			}
			task = current
		}
		if err := projectTask(task); err != nil {
			common.SysError(common.LogText("Database backup task %s could not be projected to the main database", task.ID))
			return
		}
	}
}

func projectTask(task Task) error {
	progress, err := common.Marshal(map[string]any{"phase": task.Phase, "progress": task.Progress, "backup_id": task.BackupID, "error_message": task.ErrorMessage})
	if err != nil {
		return err
	}
	result, err := common.Marshal(map[string]any{"message": task.Result})
	if err != nil {
		return err
	}
	projection := model.SystemTask{TaskID: task.ID, Type: task.Type, Status: model.SystemTaskStatus(task.Status), State: string(progress), Result: string(result), Payload: "{}", Error: task.Error, CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt}
	return model.DB.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task_id"}}, DoUpdates: clause.AssignmentColumns([]string{"type", "status", "state", "result", "error", "updated_at"})}).Create(&projection).Error
}
