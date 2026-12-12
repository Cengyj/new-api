package databasebackup

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// Reconciliation runs in the serialized worker. With automation off, an
// explicit backup only finishes receipts for existing objects; it never retries
// an absent archive. An explicit inventory refresh does not call this method.
func (m *Manager) reconcileUploads(ctx context.Context, r remote, task Task, config Config) (resultErr error) {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	if len(state.Uploads) == 0 && len(state.PendingManifestDeletes) == 0 {
		return nil
	}
	// Enumeration and receipt settlement gate all new uploads. A failed check
	// backs off this namespace. Only sending a PUT spends an archive's attempts.
	defer func() {
		if !config.Enabled || ctx.Err() != nil || resultErr == nil && state.UploadCheckFailures == 0 {
			return
		}
		storeErr := m.store.update(func(current *controlState) error {
			if current.Config.Revision != config.Revision {
				return nil
			}
			if resultErr == nil {
				current.UploadCheckFailures, current.UploadCheckAfter = 0, 0
			} else {
				current.UploadCheckFailures = min(current.UploadCheckFailures+1, 3)
				current.UploadCheckAfter = time.Now().Unix() + int64(current.UploadCheckFailures)*60
			}
			return nil
		})
		resultErr = errors.Join(resultErr, storeErr)
	}()
	if err = m.invalidateBucketUsage(ctx, config); err != nil {
		return err
	}
	inv, err := m.inventory(ctx, r, task.ID, config)
	if err != nil {
		return err
	}
	if config.Enabled {
		if _, err = m.deletePendingManifests(ctx, r, inv, config, false); err != nil {
			return err
		}
	}
	// Settle verified or uncertain existing objects before admitting a new PUT
	// against the same day's quota, regardless of Go map iteration order.
	present := make(map[string]bool, len(inv.Backups))
	for _, b := range inv.Backups {
		present[b.ID] = true
	}
	ids := slices.Sorted(maps.Keys(state.Uploads))
	for _, settleExisting := range []bool{true, false} {
		for _, id := range ids {
			if present[id] != settleExisting {
				continue
			}
			if err := m.reconcileUpload(ctx, r, task, config, id, inv, present[id]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) reconcileUpload(ctx context.Context, r remote, task Task, config Config, id string, inv inventory, present bool) error {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	if err := checkOperation(ctx, state, config, false); err != nil {
		return err
	}
	intent, exists := state.Uploads[id]
	if !exists || !intent.matches(config) {
		return nil
	}
	// An intent may predate the marker on this physical prefix. An empty
	// prefix also occurs when the first PUT failed before namespace creation.
	if inv.Namespace != intent.Manifest.DeploymentID &&
		(inv.Namespace != "" || intent.Manifest.DeploymentID != state.DeploymentID || present || inv.UsedBytes != 0 || inv.MetadataBytes != 0 || len(inv.Multipart) != 0) {
		return errRemoteChanged
	}
	if file, listed := inv.manifests[id]; listed && !file.manifest.sameArchive(intent.Manifest) {
		return errRemoteChanged
	}
	// An explicit resend owns this same ID even during retry backoff or
	// with scheduling disabled. Release its unfinished parts before backup
	// re-lists and plans rotation. Keep the intent until the next PUT.
	if !present && task.Type == TaskLocalReupload && state.Local != nil && state.Local.ID == id {
		local := state.Local.Manifest
		local.DeploymentID = intent.Manifest.DeploymentID
		if !local.sameArchive(intent.Manifest) {
			return errRemoteChanged
		}
		if err = verifyLocal(ctx, state.Local.Path, local); err != nil {
			return err
		}
		return abortArchiveParts(ctx, r, inv, config, id)
	}
	if !present {
		if !config.Enabled {
			if intent.ReceiptOnly && !slices.ContainsFunc(inv.Multipart, func(part multipartObject) bool {
				return part.Key == config.Prefix+"/archives/"+id+".archive"
			}) {
				return m.retireUpload(ctx, config, id)
			}
			return nil
		}
		if !intent.ReceiptOnly && intent.Attempts < 3 && intent.RetryAt > time.Now().Unix() {
			return nil
		}
		discard := intent.ReceiptOnly || intent.Attempts >= 3
		if !discard {
			switch err := verifyLocal(ctx, intent.Path, intent.Manifest); err {
			case nil:
			case errArchiveMissing, errLocalSize, errLocalChecksum:
				discard = true
			default:
				// An I/O failure does not prove the staged archive was lost.
				return err
			}
		}
		if discard {
			if err = abortArchiveParts(ctx, r, inv, config, id); err != nil {
				return err
			}
			latest, err := m.inventory(ctx, r, task.ID, config)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(latest.Backups, func(b Backup) bool { return b.ID == id }) {
				return errRemoteChanged
			}
			return m.retireUpload(ctx, config, id)
		}
	}
	if _, counted := state.SuccessfulUploads[id]; !counted {
		// Present objects have priority when a reduced limit or timezone
		// change makes it impossible to settle all receipts today.
		now := time.Now()
		used := dailyUsed(state, now)
		reserved := 0
		if !present {
			reserved = state.reservedUploads(id, now)
		}
		if used >= config.DailyLimit || reserved >= config.DailyLimit-used {
			loc, err := time.LoadLocation(config.Timezone)
			if err != nil {
				return err
			}
			next := nextQuotaDay(now.In(loc)).Unix()
			if err = m.store.update(func(state *controlState) error {
				if err := checkOperation(ctx, *state, config, false); err != nil {
					return err
				}
				current := state.Uploads[id]
				current.RetryAt = next
				state.Uploads[id] = current
				return nil
			}); err != nil {
				return err
			}
			return nil
		}
	}
	if !present {
		if err = abortArchiveParts(ctx, r, inv, config, id); err != nil {
			return err
		}
		inv, err = m.inventory(ctx, r, task.ID, config)
		if err != nil {
			return err
		}
		if file, listed := inv.manifests[id]; listed && !file.manifest.sameArchive(intent.Manifest) {
			return errRemoteChanged
		}
		if inv.Namespace != "" && inv.Namespace != intent.Manifest.DeploymentID {
			return errRemoteChanged
		}
		present = slices.ContainsFunc(inv.Backups, func(b Backup) bool { return b.ID == id })
		if !present {
			if err = inv.checkUploadTarget(config, intent.Manifest); err != nil {
				return err
			}
		}
	}
	if !present {
		if inv.UsedBytes > config.CapacityBytes-intent.Manifest.Size {
			return errors.New("R2 capacity is occupied by objects that cannot be safely removed")
		}
		if err = m.store.update(func(state *controlState) error {
			current, exists := state.Uploads[id]
			if !state.Config.Enabled || state.Config.Revision != config.Revision || !exists {
				return errors.New("Backup settings changed or R2 backups were disabled")
			}
			current.Attempts++
			current.ReservedAt = time.Now().Unix()
			current.RetryAt = current.ReservedAt + int64(current.Attempts)*60
			state.Uploads[id] = current
			state.CapacityKnown = false
			return nil
		}); err != nil {
			return err
		}
	}
	manifest := intent.Manifest
	if present {
		err = r.Verify(ctx, manifest)
	} else {
		err = m.uploadAndVerify(ctx, r, task.ID, &manifest, intent.Path)
	}
	if err != nil {
		if !errors.Is(err, ErrBackupSize) && !errors.Is(err, ErrBackupChecksum) {
			return err
		}
		manifest.VerifiedAt = 0
		if err = r.PutManifest(ctx, manifest); err != nil {
			return err
		}
		return m.retireUpload(ctx, config, id)
	}
	if manifest.VerifiedAt == 0 {
		manifest.VerifiedAt = time.Now().Unix()
	}
	if manifest.UploadedAt == 0 {
		manifest.UploadedAt = manifest.VerifiedAt
	}
	if err = m.recordReceipt(config, manifest); err != nil {
		return err
	}
	if err = r.PutManifest(ctx, manifest); err != nil {
		return err
	}
	current, readErr := m.store.read()
	if readErr != nil {
		return readErr
	}
	if current.Local == nil || manifest.SnapshotAt >= current.Local.SnapshotAt {
		latest := filepath.Join(m.store.Dir, "latest", manifest.ID+".archive")
		if verifyLocal(ctx, latest, manifest) == nil {
			err = m.promoteLocal(ctx, latest, manifest, config)
		} else if verifyLocal(ctx, intent.Path, manifest) == nil {
			err = m.promoteLocal(ctx, intent.Path, manifest, config)
		} else {
			err = m.retainLocal(ctx, r, manifest, current.Local, config)
		}
		if err != nil {
			return m.localUpdateFailure(ctx, config)
		}
	}
	// A completed object and lingering parts are distinct physical bytes.
	// Abort only upload IDs belonging to an independently persisted intent.
	if err = abortArchiveParts(ctx, r, inv, config, id); err != nil {
		return err
	}
	return m.retireUpload(ctx, config, id)
}

// A civil midnight can be skipped or repeated. Find the actual instant at
// which the saved timezone advances to the next calendar date.
func nextQuotaDay(local time.Time) time.Time {
	year, month, day := local.Date()
	low := local.Unix()
	high := local.Add(48 * time.Hour).Unix()
	for high-low > 1 {
		mid := low + (high-low)/2
		y, m, d := time.Unix(mid, 0).In(local.Location()).Date()
		if y == year && m == month && d == day {
			low = mid
		} else {
			high = mid
		}
	}
	return time.Unix(high, 0).In(local.Location())
}

func abortArchiveParts(ctx context.Context, r remote, inv inventory, config Config, id string) error {
	key := config.Prefix + "/archives/" + id + ".archive"
	for _, part := range inv.Multipart {
		if part.Key == key {
			if err := r.Abort(ctx, part); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) retireUpload(ctx context.Context, config Config, id string) error {
	return m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		intent, exists := state.Uploads[id]
		if days := state.Config.RetentionDays; exists && state.Config.Enabled && days != nil && intent.Manifest.SnapshotAt > 0 {
			at := intent.Manifest.SnapshotAt + int64(*days)*86400
			if state.Cleanup.NextRunAt == 0 || at < state.Cleanup.NextRunAt {
				state.Cleanup.NextRunAt = at
			}
		}
		delete(state.Uploads, id)
		return nil
	})
}

func (m *Manager) deletePendingManifests(ctx context.Context, r remote, inv inventory, config Config, retention bool) (bool, error) {
	if len(inv.OrphanManifests) == 0 {
		return false, nil
	}
	state, err := m.store.read()
	if err != nil {
		return false, err
	}
	deleted := false
	for _, manifest := range inv.OrphanManifests {
		original, pending := state.PendingManifestDeletes[manifest.ID]
		pending = pending && manifest.sameArchive(original)
		if !pending && !(retention && config.RetentionDays != nil && manifest.SnapshotAt+int64(*config.RetentionDays)*86400 <= time.Now().Unix()) {
			continue
		}
		if _, uploading := state.Uploads[manifest.ID]; uploading {
			continue
		}
		if err = m.checkConfig(ctx, config, retention); err != nil {
			return deleted, err
		}
		if err = r.DeleteManifest(ctx, manifest); err != nil {
			return deleted, err
		}
		deleted = true
		if err = m.store.update(func(state *controlState) error {
			if state.Config.Revision == config.Revision && state.PendingManifestDeletes[manifest.ID].sameArchive(manifest) {
				delete(state.PendingManifestDeletes, manifest.ID)
			}
			return nil
		}); err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}
