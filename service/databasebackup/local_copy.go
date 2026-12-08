package databasebackup

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/disk"
)

func checkSpace(dir string, needed int64) error {
	usage, err := disk.Usage(dir)
	if err != nil {
		return errors.New("Cannot determine free space on the backup volume")
	}
	reserve := max(uint64(1<<30), usage.Total/10)
	if needed < 0 || usage.Free < reserve || uint64(needed) > usage.Free-reserve {
		return errors.New("Insufficient backup volume space; business disk reserve is protected")
	}
	return nil
}

func verifyLocal(ctx context.Context, path string, m Manifest) error {
	size, digest, err := archiveDigest(ctx, path)
	if err != nil {
		return err
	}
	if size != m.Size {
		return errors.New("Local backup size verification failed")
	}
	if digest != m.SHA256 {
		return errors.New("Local backup SHA-256 verification failed")
	}
	return nil
}

func copyArchive(source, destination string) (err error) {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, output.Close())
		if err != nil {
			_ = os.Remove(destination)
		}
	}()
	if _, err = io.Copy(output, input); err != nil {
		return err
	}
	return output.Sync()
}

func (m *Manager) promoteLocal(ctx context.Context, path string, manifest Manifest, config Config) error {
	if err := verifyLocal(ctx, path, manifest); err != nil {
		return err
	}
	latest := filepath.Join(m.store.Dir, "latest", manifest.ID+".archive")
	return m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		// A reused remote ID must never replace the only locally retained bytes.
		// A namespace change may keep the same archive, but not change its content.
		if state.Local != nil && state.Local.ID == manifest.ID &&
			(state.Local.Size != manifest.Size || state.Local.SHA256 != manifest.SHA256) {
			return errRemoteChanged
		}
		if path != latest {
			if info, err := os.Lstat(latest); err == nil {
				if !info.Mode().IsRegular() {
					return errors.New("The retained local backup is missing or invalid")
				}
				// A failed control commit can leave an archive at its final path.
				// Keep unknown bytes; replacing a known damaged copy is safe only
				// when the committed record already identifies this same archive.
				if (state.Local == nil || state.Local.ID != manifest.ID || state.Local.Path != latest) && verifyLocal(ctx, latest, manifest) != nil {
					return errRemoteChanged
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.Rename(path, latest); err != nil {
				return err
			}
			if err := syncDirectory(filepath.Dir(latest)); err != nil {
				return err
			}
		}
		state.Local = &LocalCopy{Manifest: manifest, Path: latest, Valid: true}
		state.LocalError = ""
		return nil
	})
}

func (m *Manager) retainLocal(ctx context.Context, r remote, manifest Manifest, local *LocalCopy, config Config) error {
	if local != nil && local.ID == manifest.ID && local.Size == manifest.Size && local.SHA256 == manifest.SHA256 && verifyLocal(ctx, local.Path, manifest) == nil {
		return m.store.update(func(state *controlState) error {
			if err := checkOperation(ctx, *state, config, false); err != nil {
				return err
			}
			state.Local.Valid, state.Local.Error, state.LocalError = true, "", ""
			return nil
		})
	}
	if err := checkSpace(m.store.Dir, manifest.Size); err != nil {
		return err
	}
	path := filepath.Join(m.store.Dir, "work", uuid.NewString()+".download")
	if err := r.Download(ctx, manifest, path); err != nil {
		return err
	}
	defer os.Remove(path)
	return m.promoteLocal(ctx, path, manifest, config)
}

func (m *Manager) localUpdateFailure(ctx context.Context, config Config) error {
	const message = "Cloud backup verified, but updating the retained local copy failed"
	err := m.store.update(func(state *controlState) error {
		if err := checkOperation(ctx, *state, config, false); err != nil {
			return err
		}
		state.LocalError = message
		return nil
	})
	if err != nil {
		return err
	}
	return errors.New(message)
}

func (m *Manager) cleanupLocalWork(ctx context.Context, verifyRetained bool) error {
	state, err := m.store.read()
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, intent := range state.DetachedUploads {
		keep[filepath.Clean(intent.Path)] = true
	}
	for _, intent := range state.Uploads {
		keep[filepath.Clean(intent.Path)] = true
		keep[filepath.Join(m.store.Dir, "latest", intent.Manifest.ID+".archive")] = true
	}
	expired := false
	cutoff := time.Now().Unix()
	for _, preflight := range state.Preflights {
		if preflight.ExpiresAt > cutoff {
			keep[filepath.Clean(preflight.FilePath)] = true
		} else {
			expired = true
		}
	}
	if state.Recovery != nil && state.Recovery.Phase != "completed" && state.Recovery.Phase != "failed" {
		keep[filepath.Clean(state.Recovery.RollbackPath)] = true
		keep[filepath.Clean(state.Recovery.Preflight.FilePath)] = true
	}
	work := filepath.Join(m.store.Dir, "work")
	// Scratch database markers must outlive failures to clean up the corresponding
	// database. They are reconciled explicitly before a new restore preflight.
	entries, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".engine-preflight-") {
			continue
		}
		path := filepath.Join(work, entry.Name())
		if keep[path] {
			continue
		}
		if err = os.RemoveAll(path); err != nil {
			return err
		}
	}
	if expired {
		if err = m.store.update(func(s *controlState) error {
			for id, p := range s.Preflights {
				if p.ExpiresAt <= cutoff {
					delete(s.Preflights, id)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if state.Local == nil {
		return nil
	}
	latest := filepath.Join(m.store.Dir, "latest")
	entries, err = os.ReadDir(latest)
	if err != nil {
		return err
	}
	var retired []string
	for _, entry := range entries {
		path := filepath.Join(latest, entry.Name())
		if path != state.Local.Path && !keep[path] && strings.HasSuffix(entry.Name(), ".archive") {
			retired = append(retired, path)
		}
	}
	// Re-hash before removing any redundant copy. Ordinary history and
	// preflight tasks need not stream the entire retained backup again.
	if len(retired) == 0 && !verifyRetained {
		return nil
	}
	valid := verifyLocal(ctx, state.Local.Path, state.Local.Manifest) == nil
	if err := ctx.Err(); err != nil {
		return err
	}
	if valid != state.Local.Valid {
		if err = m.store.update(func(s *controlState) error {
			s.Local.Valid, s.Local.Error = valid, ""
			if !valid {
				s.Local.Error = "The retained local backup is missing or invalid"
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !valid || len(retired) == 0 {
		return nil
	}
	for _, path := range retired {
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	return syncDirectory(latest)
}
