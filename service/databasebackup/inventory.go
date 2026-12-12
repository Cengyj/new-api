package databasebackup

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
)

func (m *Manager) invalidateBucketUsage(ctx context.Context, config Config) error {
	return m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		state.BucketUsageKnown = false
		return nil
	})
}

// Usage is a cached observation, not part of upload admission or task success.
// Inherit cancellation and the per-request configuration guard, and bound the
// extra read-only work independently from the backup task's larger timeout.
func (m *Manager) refreshBucketUsage(ctx context.Context, r remote, config Config) {
	usageCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	used := int64(0)
	err := usageCtx.Err()
	if err == nil {
		used, err = r.BucketUsage(usageCtx)
	} else {
		err = r2Error(err)
	}
	storeErr := m.store.update(func(state *controlState) error {
		if state.Config.Revision != config.Revision {
			return nil
		}
		state.BucketUsageKnown = err == nil
		state.BucketUsageCheckedAt = time.Now().Unix()
		state.BucketUsageError = ""
		state.BucketUsageErrorMessage = nil
		if err != nil {
			state.BucketUsageError = err.Error()
			_ = errors.As(err, &state.BucketUsageErrorMessage)
		} else {
			state.BucketUsedBytes = used
		}
		return nil
	})
	if storeErr != nil {
		common.SysError(common.LogText("Database backup bucket usage could not be saved"))
	}
}

func (m *Manager) inventory(ctx context.Context, r remote, taskID string, config Config) (inventory, error) {
	if err := m.checkConfig(ctx, config, false); err != nil {
		return inventory{}, err
	}
	if err := m.taskPhase(taskID, "listing", 10); err != nil {
		return inventory{}, err
	}
	inv, err := r.List(ctx)
	if err != nil {
		storeErr := m.store.update(func(state *controlState) error {
			if state.Config.Revision == config.Revision {
				state.CapacityKnown = false
			}
			return nil
		})
		return inv, errors.Join(err, storeErr)
	}
	err = m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		for i := range inv.Backups {
			if reason := state.InvalidBackups[inv.Backups[i].ID]; reason != "" {
				inv.Backups[i].Restorable = false
				inv.Backups[i].Reason = reason
			}
		}
		// A DELETE may have completed even if its response was lost. Keep the
		// intent for a listed but unreadable manifest until its identity is known.
		if inv.Namespace != "" {
			maps.DeleteFunc(state.PendingManifestDeletes, func(id string, original Manifest) bool {
				file, listed := inv.manifests[id]
				return !listed || original.DeploymentID != inv.Namespace || file.manifest.ID != "" && !file.manifest.sameArchive(original)
			})
		}
		inv.uploads = state.Uploads
		state.Backups = inv.Backups
		state.UsedBytes = inv.UsedBytes
		state.MetadataBytes = inv.MetadataBytes
		state.CapacityKnown = true
		state.Cleanup.NextRunAt = inv.nextExpiry(state.Config)
		return nil
	})
	return inv, err
}

// The archive ID is also the quota key. Reusing it is safe only for the
// same snapshot, including its original retention timestamp. An unverified
// object belongs to reconciliation, never to a new multipart upload.
func (inv inventory) checkUploadTarget(config Config, manifest Manifest) error {
	if inv.Namespace != "" {
		manifest.DeploymentID = inv.Namespace
	}
	if pending, ok := inv.uploads[manifest.ID]; ok {
		if inv.Namespace == "" {
			manifest.DeploymentID = pending.Manifest.DeploymentID
		}
		if !pending.matches(config) || !pending.Manifest.sameArchive(manifest) {
			return errRemoteChanged
		}
	}
	// Reconciliation has already handled parts for the previous attempt.
	// A remaining or newly listed upload is not authority to rotate or abort.
	key := config.Prefix + "/archives/" + manifest.ID + ".archive"
	if slices.ContainsFunc(inv.Multipart, func(part multipartObject) bool { return part.Key == key }) {
		return errRemoteChanged
	}
	if listed, ok := inv.manifests[manifest.ID]; ok && !listed.manifest.sameArchive(manifest) {
		return errRemoteChanged
	}
	for _, b := range inv.Backups {
		if b.ID == manifest.ID && (!b.Restorable || !b.Manifest.sameArchive(manifest)) {
			return errRemoteChanged
		}
	}
	return nil
}

// An archive awaiting verification is also evidence for the quota ledger.
func (inv inventory) canDelete(manifest Manifest) bool {
	_, pending := inv.uploads[manifest.ID]
	return !pending && manifest.DeploymentID != "" && manifest.DeploymentID == inv.Namespace
}

func (inv inventory) nextExpiry(config Config) int64 {
	if !config.Enabled || config.RetentionDays == nil {
		return 0
	}
	next := int64(0)
	observe := func(manifest Manifest) {
		if !inv.canDelete(manifest) {
			return
		}
		at := manifest.SnapshotAt + int64(*config.RetentionDays)*86400
		if next == 0 || at < next {
			next = at
		}
	}
	for _, backup := range inv.Backups {
		observe(backup.Manifest)
	}
	for _, manifest := range inv.OrphanManifests {
		observe(manifest)
	}
	return next
}

func (m *Manager) checkConfig(ctx context.Context, config Config, retention bool) error {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	return m.store.policy.check(ctx, config.Revision, retention)
}

func (m *Manager) deleteBackup(ctx context.Context, r remote, backup Backup, inv inventory, config Config, retention bool) (deleteResult, error) {
	if !inv.canDelete(backup.Manifest) {
		return deleteResult{}, errors.New("Cannot confirm ownership of this backup")
	}
	if err := m.checkConfig(ctx, config, retention); err != nil {
		return deleteResult{}, err
	}
	remaining := 0
	for _, b := range inv.Backups {
		if b.Restorable && b.ID != backup.ID {
			remaining++
		}
	}
	if backup.Restorable && remaining == 0 {
		state, err := m.store.read()
		if err != nil {
			return deleteResult{}, err
		}
		if err = m.retainLocal(ctx, r, backup.Manifest, state.Local, config); err != nil {
			return deleteResult{}, err
		}
	}
	if err := m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, retention); err != nil {
			return err
		}
		state.PendingManifestDeletes[backup.ID] = backup.Manifest
		// Even if the DELETE succeeds but its receipt cannot be saved, the
		// previously listed capacity must not survive as a known measurement.
		state.CapacityKnown, state.BucketUsageKnown = false, false
		return nil
	}); err != nil {
		return deleteResult{}, err
	}
	deleted, err := r.Delete(ctx, backup.Manifest)
	storeErr := m.store.update(func(state *controlState) error {
		if state.Config.Revision != config.Revision {
			return nil
		}
		if deleted.ArchiveDeleted {
			state.UsedBytes = max(int64(0), state.UsedBytes-backup.ActualSize)
			state.Backups = slices.DeleteFunc(state.Backups, func(item Backup) bool { return item.ID == backup.ID })
		}
		if deleted.ManifestDeleted {
			delete(state.PendingManifestDeletes, backup.ID)
		}
		return nil
	})
	return deleted, errors.Join(err, storeErr)
}

func (m *Manager) cleanup(ctx context.Context, r remote, taskID string, config Config, incoming *Manifest) (inventory, error) {
	if !config.Enabled || config.RetentionDays == nil {
		return inventory{}, nil
	}
	result := CleanupResult{LastRunAt: time.Now().Unix()}
	inv, err := m.inventory(ctx, r, taskID, config)
	if err == nil && incoming != nil {
		err = inv.checkUploadTarget(config, *incoming)
	}
	if err == nil {
		var deletedManifests bool
		deletedManifests, err = m.deletePendingManifests(ctx, r, inv, config, true)
		if err == nil && deletedManifests {
			inv, err = m.inventory(ctx, r, taskID, config)
		}
		cutoff := time.Now().Unix() - int64(*config.RetentionDays)*86400
		// Limit the run to its original candidates, but use the fresh inventory
		// after each DELETE for ownership, expiration and last-copy protection.
		for _, scheduled := range slices.Backward(inv.Backups) {
			if err != nil {
				break
			}
			if scheduled.SnapshotAt <= 0 || scheduled.SnapshotAt > cutoff {
				continue
			}
			i := slices.IndexFunc(inv.Backups, func(b Backup) bool { return b.ID == scheduled.ID })
			if i < 0 {
				continue
			}
			backup := inv.Backups[i]
			if !inv.canDelete(backup.Manifest) || !backup.Manifest.sameArchive(scheduled.Manifest) || backup.SnapshotAt > cutoff {
				continue
			}
			if err = m.taskPhase(taskID, "cleaning", 30); err != nil {
				break
			}
			deleted, deleteErr := m.deleteBackup(ctx, r, backup, inv, config, true)
			if deleted.ArchiveDeleted {
				result.DeletedCount++
				result.FreedBytes += backup.ActualSize
			}
			if deleteErr != nil {
				err = deleteErr
				break
			}
			inv, err = m.inventory(ctx, r, taskID, config)
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		result.Error = err.Error()
	}
	storeErr := m.store.update(func(state *controlState) error {
		for i := range state.Tasks {
			if state.Tasks[i].ID == taskID {
				state.Tasks[i].Cleanup = &result
				break
			}
		}
		if state.Config.Revision != config.Revision {
			return nil
		}
		result.NextRunAt = inv.nextExpiry(state.Config)
		if err != nil && state.Config.Enabled && state.Config.RetentionDays != nil {
			result.NextRunAt = time.Now().Unix() + 60
		}
		state.Cleanup = result
		return nil
	})
	return inv, errors.Join(err, storeErr)
}
