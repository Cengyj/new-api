package databasebackup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/QuantumNous/new-api/model"
)

func exportSQLite(ctx context.Context, path string, info DatabaseInfo) (ArchiveInfo, error) {
	archive := ArchiveInfo{SnapshotAt: time.Now().Unix(), Format: sqliteArchiveFormat}
	db, err := mainSQLDatabase()
	if err != nil {
		return archive, err
	}
	connection, err := db.Conn(ctx)
	if err != nil {
		return archive, engineDatabaseError("The SQLite backup connection could not be opened", err)
	}
	// Do not begin a driver transaction here: this deployment uses
	// _txlock=immediate, which would unnecessarily block ordinary writes.
	// VACUUM INTO takes its own read snapshot, including committed WAL pages.
	commandContext, cancel := context.WithCancelCause(ctx)
	monitorDone := make(chan struct{})
	go monitorSQLiteExportSpace(commandContext, cancel, path, info.Name, monitorDone)
	_, runErr := connection.ExecContext(commandContext, "VACUUM main INTO ?", path)
	cause := context.Cause(commandContext)
	cancel(nil)
	<-monitorDone
	_ = connection.Close()
	if cause != nil {
		return archive, cause
	}
	if runErr != nil {
		return archive, engineDatabaseError("The online SQLite snapshot could not be created", runErr)
	}
	return archive, verifySQLiteFile(ctx, path)
}

func monitorSQLiteExportSpace(ctx context.Context, cancel context.CancelCauseFunc, path, databasePath string, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := checkDatabaseDiskSpace(path, 0); err != nil {
				cancel(err)
				return
			}
			if err := checkDatabaseDiskSpace(databasePath, 0); err != nil {
				cancel(err)
				return
			}
		}
	}
}

func verifySQLiteFile(ctx context.Context, path string) error {
	uri := &url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", uri.String()+"?mode=ro&immutable=1")
	if err != nil {
		return errors.New("The SQLite archive could not be opened")
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return verifySQLiteDatabase(ctx, db)
}

func verifySQLiteDatabase(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return errors.New("The SQLite archive failed its integrity check")
	}
	valid := false
	for rows.Next() {
		var result string
		if err = rows.Scan(&result); err != nil || result != "ok" {
			_ = rows.Close()
			return errors.New("The SQLite archive failed its integrity check")
		}
		valid = true
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || !valid {
		return errors.New("The SQLite archive failed its integrity check")
	}
	rows, err = db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return errors.New("The SQLite archive failed its foreign key check")
	}
	defer rows.Close()
	if rows.Next() || rows.Err() != nil {
		return errors.New("The SQLite archive failed its foreign key check")
	}
	return nil
}

func restoreSQLite(ctx context.Context, path string, info DatabaseInfo, size int64) (resultErr error) {
	if filepath.Clean(path) == filepath.Clean(info.Name) {
		return errors.New("The SQLite restore source must differ from the live database")
	}
	if err := checkDatabaseDiskSpace(info.Name, size); err != nil {
		return err
	}
	source, err := os.Open(path)
	if err != nil {
		return errors.New("The SQLite archive could not be opened")
	}
	defer source.Close()
	temporary, err := os.CreateTemp(filepath.Dir(info.Name), ".newapi-restore-")
	if err != nil {
		return errors.New("A SQLite restore file could not be created on the database volume")
	}
	defer os.Remove(temporary.Name())
	if _, err = io.Copy(&exportFileWriter{file: temporary}, source); err == nil {
		err = temporary.Sync()
	}
	closeErr := temporary.Close()
	if err != nil || closeErr != nil {
		return errors.New("The SQLite restore file could not be persisted")
	}
	if err = verifySQLiteFile(ctx, temporary.Name()); err != nil {
		return err
	}
	if err = model.CloseMainDatabaseForRestore(ctx); err != nil {
		return engineDatabaseError("The SQLite database connections could not be closed for restore", err)
	}
	defer func() {
		if reopenErr := model.ReopenMainDatabase(ctx); reopenErr != nil {
			resultErr = errors.New("The restored SQLite database could not be reopened; recovery mode must remain active")
		}
	}()
	// All nodes must already be fenced and drained. Stale WAL/SHM files belong
	// to the old database and must never be replayed onto the replacement.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err = os.Remove(info.Name + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("The previous SQLite journal could not be removed safely")
		}
	}
	if err = os.Rename(temporary.Name(), info.Name); err != nil {
		return errors.New("The SQLite restore file could not be installed atomically")
	}
	directory, err := os.Open(filepath.Dir(info.Name))
	if err != nil {
		return errors.New("The SQLite database directory could not be opened for persistence")
	}
	defer directory.Close()
	if err = directory.Sync(); err != nil {
		return errors.New("The SQLite database replacement could not be persisted")
	}
	return nil
}
