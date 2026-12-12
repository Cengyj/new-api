package databasebackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

func (m *Manager) backup(ctx context.Context, r remote, task Task, config Config, reupload bool) error {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	id := ""
	if reupload && state.Local != nil {
		id = state.Local.ID
	}
	if _, counted := state.SuccessfulUploads[id]; !counted {
		now := time.Now()
		used := dailyUsed(state, now)
		if used >= config.DailyLimit {
			return common.NewMessage("Daily backup upload limit reached ({{used}}/{{limit}})", map[string]any{"used": used, "limit": config.DailyLimit})
		}
		if pending := state.reservedUploads(id, now); pending >= config.DailyLimit-used {
			return common.NewMessage("Upload quota is reserved for unverified backups ({{pending}} pending)", map[string]any{"pending": pending})
		}
	}
	info, err := m.engine.Probe(ctx)
	if err != nil {
		return err
	}
	if !info.Supported {
		return errors.New(info.Reason)
	}
	if err = checkSpace(m.store.Dir, 0); err != nil {
		return err
	}
	manifest := Manifest{ID: uuid.NewString(), DeploymentID: state.DeploymentID, Engine: info.Engine, DatabaseName: info.Name, DatabaseVersion: info.Version, ApplicationVersion: common.Version, ArchiveVersion: ArchiveVersion}
	path := filepath.Join(m.store.Dir, "work", manifest.ID+".archive")
	if reupload {
		if state.Local == nil || verifyLocal(ctx, state.Local.Path, state.Local.Manifest) != nil {
			return errors.New("The retained local backup is missing or invalid")
		}
		manifest = state.Local.Manifest
		manifest.UploadedAt, manifest.VerifiedAt = 0, 0
		path = filepath.Join(m.store.Dir, "work", uuid.NewString()+".reupload")
		if err = checkSpace(m.store.Dir, manifest.Size); err != nil {
			return err
		}
		if err = copyArchive(state.Local.Path, path); err != nil {
			return err
		}
	} else {
		if err = m.taskPhase(task.ID, "exporting", 15); err != nil {
			return err
		}
		exportCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-exportCtx.Done():
					return
				case <-ticker.C:
					if err := checkSpace(m.store.Dir, 0); err != nil {
						cancel(err)
						return
					}
				}
			}
		}()
		archive, exportErr := m.engine.Export(exportCtx, path)
		cancel(nil)
		<-done
		if exportErr != nil {
			if cause := context.Cause(exportCtx); !errors.Is(cause, context.Canceled) {
				return cause
			}
			return exportErr
		}
		manifest.SnapshotAt = archive.SnapshotAt
		manifest.Size = archive.Size
		manifest.SHA256 = archive.SHA256
		manifest.ToolVersion = archive.ToolVersion
		manifest.ArchiveFormat = archive.Format
		manifest.DatabaseBytes = archive.DatabaseBytes
	}
	persistedIntent := false
	defer func() {
		if !persistedIntent {
			_ = os.Remove(path)
		}
	}()
	if manifest.Size > config.CapacityBytes {
		return errors.New("This backup alone exceeds the R2 capacity limit")
	}
	if err = m.checkConfig(ctx, config, false); err != nil {
		return err
	}
	if err = m.invalidateBucketUsage(ctx, config); err != nil {
		return err
	}
	defer m.refreshBucketUsage(ctx, r, config)
	if err = m.taskPhase(task.ID, "capacity", 35); err != nil {
		return err
	}
	var inv inventory
	if config.Enabled && config.RetentionDays != nil {
		inv, err = m.cleanup(ctx, r, task.ID, config, &manifest)
	} else {
		inv, err = m.inventory(ctx, r, task.ID, config)
	}
	if err != nil {
		return err
	}
	manifest.DeploymentID = inv.Namespace
	if manifest.DeploymentID == "" {
		manifest.DeploymentID = state.DeploymentID
	}
	if err = inv.checkUploadTarget(config, manifest); err != nil {
		return err
	}
	// Prove write permission before deleting anything to make upload space.
	if err = r.Test(ctx); err != nil {
		return err
	}
	for {
		for _, backup := range inv.Backups {
			if backup.ID == manifest.ID {
				if err = r.Verify(ctx, manifest); err != nil {
					return err
				}
				if err = m.recordReceipt(config, backup.Manifest); err != nil {
					return err
				}
				return m.completeLocalCopy(ctx, backup.Manifest, path, config)
			}
		}
		if inv.UsedBytes <= config.CapacityBytes-manifest.Size {
			break
		}
		var candidate *Backup
		var reclaimable int64
		for i := len(inv.Backups) - 1; i >= 0; i-- {
			b := &inv.Backups[i]
			if inv.canDelete(b.Manifest) && b.ActualSize > 0 && b.ID != manifest.ID {
				if candidate == nil {
					candidate = b
				}
				reclaimable += b.ActualSize
			}
		}
		if candidate == nil || inv.UsedBytes-reclaimable > config.CapacityBytes-manifest.Size {
			return errors.New("R2 capacity is occupied by objects that cannot be safely removed")
		}
		if _, err = m.deleteBackup(ctx, r, *candidate, inv, config, false); err != nil {
			return err
		}
		inv, err = m.inventory(ctx, r, task.ID, config)
		if err != nil {
			return err
		}
		if err = inv.checkUploadTarget(config, manifest); err != nil {
			return err
		}
	}
	if err = m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		now := time.Now().Unix()
		state.Uploads[manifest.ID] = uploadIntent{Manifest: manifest, Bucket: config.Bucket, Prefix: config.Prefix, AccountID: config.AccountID, Jurisdiction: config.Jurisdiction, Path: path, Attempts: 1, ReservedAt: now, RetryAt: now + 60}
		// A failed multipart request may still have stored bytes remotely.
		state.CapacityKnown = false
		return nil
	}); err != nil {
		return err
	}
	persistedIntent = true
	if err = m.taskPhase(task.ID, "uploading", 50); err != nil {
		return err
	}
	if err = m.uploadAndVerify(ctx, r, task.ID, &manifest, path); err != nil {
		return err
	}
	if err = m.recordReceipt(config, manifest); err != nil {
		return err
	}
	if err = r.PutManifest(ctx, manifest); err != nil {
		return err
	}
	if err = m.taskPhase(task.ID, "local_copy", 95); err != nil {
		return err
	}
	if err = m.completeLocalCopy(ctx, manifest, path, config); err != nil {
		return err
	}
	_, err = m.inventory(ctx, r, task.ID, config)
	return err
}

func (m *Manager) uploadAndVerify(ctx context.Context, r remote, taskID string, manifest *Manifest, path string) error {
	var uncertain *uncertainCompletion
	if err := r.Upload(ctx, *manifest, path); err != nil && !errors.As(err, &uncertain) {
		return err
	}
	manifest.UploadedAt = time.Now().Unix()
	if err := m.taskPhase(taskID, "verifying", 80); err != nil {
		return err
	}
	if err := r.Verify(ctx, *manifest); err != nil {
		if uncertain != nil {
			return uncertain.error
		}
		return err
	}
	manifest.VerifiedAt = time.Now().Unix()
	return nil
}

// A verified receipt is deployment-wide. Destination-specific state may only
// be updated for the namespace that received the upload.
func (m *Manager) recordReceipt(config Config, manifest Manifest) error {
	return m.store.update(func(state *controlState) error {
		if _, exists := state.SuccessfulUploads[manifest.ID]; !exists {
			state.SuccessfulUploads[manifest.ID] = manifest.VerifiedAt
		}
		if state.Config.Revision == config.Revision {
			delete(state.InvalidBackups, manifest.ID)
			if intent, exists := state.Uploads[manifest.ID]; exists {
				intent.Manifest = manifest
				state.Uploads[manifest.ID] = intent
			}
		}
		return nil
	})
}

func (m *Manager) completeLocalCopy(ctx context.Context, manifest Manifest, path string, config Config) error {
	if err := m.promoteLocal(ctx, path, manifest, config); err != nil {
		return m.localUpdateFailure(ctx, config)
	}
	return m.retireUpload(ctx, config, manifest.ID)
}
