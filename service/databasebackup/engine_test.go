package databasebackup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/shirou/gopsutil/disk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type engineBalance struct {
	ID    int64 `gorm:"primaryKey;autoIncrement:false"`
	Value int64
}

type engineEntry struct {
	ID     int64 `gorm:"primaryKey;autoIncrement"`
	Amount int64
}

func engineFixture(t *testing.T, dialect string) (*gorm.DB, Engine) {
	t.Helper()
	var driver gorm.Dialector
	switch dialect {
	case "sqlite":
		path := filepath.Join(t.TempDir(), "main.db")
		dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(2000)&_pragma=wal_autocheckpoint(0)&_txlock=immediate"
		driver = sqlite.Open(dsn)
		t.Setenv("SQL_DSN", "")
		previous := common.SQLitePath
		common.SQLitePath = dsn
		t.Cleanup(func() { common.SQLitePath = previous })
	case "mysql":
		dsn := os.Getenv("TEST_BACKUP_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_BACKUP_MYSQL_DSN must point at a dedicated disposable backup test database")
		}
		driver = mysql.Open(dsn)
		t.Setenv("SQL_DSN", dsn)
	case "postgres":
		dsn := os.Getenv("TEST_BACKUP_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_BACKUP_POSTGRES_DSN must point at a dedicated disposable backup test database")
		}
		driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
		t.Setenv("SQL_DSN", dsn)
	}
	t.Setenv("LOG_SQL_DSN", "")
	db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldGate := common.BusinessWork
	common.BusinessWork = common.NewWorkGate()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
	require.NoError(t, model.InstallDatabaseMaintenanceGate(db))
	t.Cleanup(func() {
		pool, poolErr := model.DB.DB()
		if poolErr == nil {
			_ = pool.Close()
		}
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.BusinessWork = oldGate
	})
	engine := NewEngine()
	info, err := engine.Probe(context.Background())
	require.NoError(t, err)
	if dialect != "sqlite" {
		require.True(t, strings.HasPrefix(info.Name, "backup_validation") || strings.HasPrefix(info.Name, "newapi_backup_"), "refusing to overwrite a database outside the explicit disposable backup test namespace")
	}
	t.Logf("actual server=%s %s client=%s client_path=%s", info.Engine, info.Version, info.ToolVersion, info.ToolPath)
	return db, engine
}

func TestEnginePostgresRejectsOlderClientBeforeExport(t *testing.T) {
	oldClient := os.Getenv("TEST_BACKUP_OLD_PG_BIN_DIR")
	if oldClient == "" {
		t.Skip("TEST_BACKUP_OLD_PG_BIN_DIR must contain a real older PostgreSQL client")
	}
	_, engine := engineFixture(t, "postgres")
	t.Setenv("DATABASE_BACKUP_PG_BIN_DIR", oldClient)
	info, err := engine.Probe(context.Background())
	require.NoError(t, err)
	require.False(t, info.Supported)
	require.NotEmpty(t, info.ToolVersion, "the rejected client version must remain visible")
	assert.Less(t, databaseVersionNumber(info.ToolVersion)/10000, info.VersionNumber/10000)
	path := filepath.Join(t.TempDir(), "must-not-export.archive")
	_, err = engine.Export(context.Background(), path)
	require.ErrorContains(t, err, "client")
	require.ErrorContains(t, engine.ValidateArchive(context.Background(), path, Manifest{}), "client")
	_, statErr := os.Stat(path)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
	t.Logf("rejected source=%s client=%s", info.Version, info.ToolVersion)
}

func TestEnginePostgresYieldsToDDLBeforeArchiveCreation(t *testing.T) {
	db, engine := engineFixture(t, "postgres")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, db.AutoMigrate(&engineEntry{}))
	pool, err := db.DB()
	require.NoError(t, err)
	transaction, err := pool.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer transaction.Rollback()
	_, err = transaction.ExecContext(ctx, "LOCK TABLE engine_entries IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ddl-conflict.archive")
	_, err = engine.Export(ctx, path)
	require.Error(t, err)
	require.NoError(t, transaction.Rollback())
	_, statErr := os.Stat(path)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
	require.NoError(t, db.Create(&engineEntry{Amount: 3}).Error)
}

func TestEngineBackupRestoreDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, engine := engineFixture(t, dialect)
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			info, err := engine.Probe(ctx)
			require.NoError(t, err)
			require.True(t, info.Supported, info.Reason)
			t.Setenv("LOG_SQL_DSN", "separate-pool-for-the-existing-main-database")
			scope, err := engine.Probe(ctx)
			require.NoError(t, err)
			assert.False(t, scope.SeparateLogDatabase, "logs in the same physical main database remain within the backup scope")
			t.Setenv("LOG_SQL_DSN", "")
			require.NoError(t, db.Migrator().DropTable(&engineEntry{}, &engineBalance{}, "engine_after_snapshot"))
			require.NoError(t, db.AutoMigrate(&engineEntry{}, &engineBalance{}))
			require.NoError(t, db.Create(&engineBalance{ID: 1, Value: 1}).Error)
			require.NoError(t, db.Create(&engineEntry{Amount: 1}).Error)
			stop := make(chan struct{})
			ready := make(chan struct{})
			writerResult := make(chan error, 1)
			go func() {
				first := true
				for {
					select {
					case <-stop:
						writerResult <- nil
						return
					default:
					}
					err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						if err := tx.Create(&engineEntry{Amount: 1}).Error; err != nil {
							return err
						}
						return tx.Model(&engineBalance{}).Where("id = ?", 1).UpdateColumn("value", gorm.Expr("value + 1")).Error
					})
					if first {
						close(ready)
						first = false
					}
					if err != nil {
						writerResult <- err
						return
					}
				}
			}()
			<-ready
			archivePath := filepath.Join(t.TempDir(), "snapshot.archive")
			archive, exportErr := engine.Export(ctx, archivePath)
			close(stop)
			require.NoError(t, <-writerResult, "business writes must continue during export")
			require.NoError(t, exportErr)
			manifest := Manifest{Engine: info.Engine, DatabaseVersion: info.Version, ToolVersion: archive.ToolVersion,
				ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, SnapshotAt: archive.SnapshotAt, Size: archive.Size, SHA256: archive.SHA256}
			if dialect == "postgres" {
				t.Run("missing overwrite client", func(t *testing.T) {
					partial := t.TempDir()
					restore, _, err := postgresTool(ctx, "pg_restore", databaseVersionNumber(archive.ToolVersion)/10000)
					require.NoError(t, err)
					require.NoError(t, os.Symlink(info.ToolPath, filepath.Join(partial, "pg_dump")))
					require.NoError(t, os.Symlink(restore, filepath.Join(partial, "pg_restore")))
					t.Setenv("DATABASE_BACKUP_PG_BIN_DIR", partial)
					require.ErrorContains(t, engine.ValidateArchive(ctx, archivePath, manifest), "psql")
				})
			}
			require.NoError(t, engine.ValidateArchive(ctx, archivePath, manifest))
			pool, err := db.DB()
			require.NoError(t, err)
			assert.Zero(t, pool.Stats().InUse, "export must release all database connections before object upload")
			var latestCount int64
			require.NoError(t, db.Model(&engineEntry{}).Count(&latestCount).Error)
			if dialect == "sqlite" {
				wal, err := os.Stat(info.Name + "-wal")
				require.NoError(t, err)
				assert.Positive(t, wal.Size(), "committed source data remains in WAL")
			}
			require.NoError(t, db.Model(&engineBalance{}).Where("id = ?", 1).Update("value", 999999).Error)
			require.NoError(t, db.Table("engine_after_snapshot").AutoMigrate(&engineEntry{}))
			require.NoError(t, common.BusinessWork.Pause(1))
			require.NoError(t, common.BusinessWork.Drain(ctx, 1))
			require.NoError(t, common.BusinessWork.Freeze(1))
			restoreContext := common.MaintenanceContext(ctx)
			require.NoError(t, engine.Restore(restoreContext, archivePath, manifest, info.Fingerprint))
			require.NoError(t, engine.VerifyPostRestore(restoreContext))
			require.NoError(t, common.BusinessWork.Resume(1))
			var balance engineBalance
			require.NoError(t, model.DB.First(&balance, 1).Error)
			var count, total int64
			require.NoError(t, model.DB.Model(&engineEntry{}).Count(&count).Error)
			require.NoError(t, model.DB.Model(&engineEntry{}).Select("COALESCE(SUM(amount), 0)").Scan(&total).Error)
			assert.Equal(t, count, total)
			assert.Equal(t, total, balance.Value, "both tables must represent one consistent snapshot")
			assert.LessOrEqual(t, count, latestCount)
			assert.GreaterOrEqual(t, count, int64(2))
			assert.False(t, model.DB.Migrator().HasTable("engine_after_snapshot"), "objects created after the snapshot must be removed")
			var maxID int64
			require.NoError(t, model.DB.Model(&engineEntry{}).Select("MAX(id)").Scan(&maxID).Error)
			entry := engineEntry{Amount: 7}
			require.NoError(t, model.DB.Create(&entry).Error)
			assert.Greater(t, entry.ID, maxID, "restored sequences and auto-increment state must permit another insert")
			t.Logf("consistent snapshot rows=%d; source rows after export=%d; archive bytes=%d", count, latestCount, archive.Size)
		})
	}
}

func TestSQLiteRestoreChecksTheDatabaseVolumeBeforeDownload(t *testing.T) {
	_, engine := engineFixture(t, "sqlite")
	manager, err := NewManager(t.TempDir(), engine, &backupTestLifecycle{})
	require.NoError(t, err)
	defer manager.Close()
	info, err := engine.Probe(t.Context())
	require.NoError(t, err)
	manifest := Manifest{Engine: info.Engine, Size: 4096}
	require.NoError(t, manager.checkRestoreSpace(t.Context(), manifest, info.Name))

	missingTarget := filepath.Join(t.TempDir(), "unmounted", "main.db")
	require.ErrorContains(t, manager.checkRestoreSpace(t.Context(), manifest, missingTarget), "Available disk space could not be determined")
	usage, err := disk.Usage(filepath.Dir(info.Name))
	require.NoError(t, err)
	manifest.Size = int64(usage.Free)
	require.ErrorContains(t, manager.checkRestoreSpace(t.Context(), manifest, info.Name), "database safety reserve")
}

func TestInterruptedRestoreKeepsChangedTargetFenced(t *testing.T) {
	ctx := t.Context()
	controlVolume := t.TempDir()
	original, engine := engineFixture(t, "sqlite")
	info, err := engine.Probe(ctx)
	require.NoError(t, err)
	require.NoError(t, original.AutoMigrate(&engineBalance{}))
	require.NoError(t, original.Create(&engineBalance{ID: 1, Value: 11}).Error)
	manager, err := NewManager(controlVolume, engine, &backupTestLifecycle{})
	require.NoError(t, err)
	path := filepath.Join(controlVolume, "work", "interrupted.rollback")
	archive, err := engine.Export(ctx, path)
	require.NoError(t, err)
	rollbackID := uuid.NewString()
	stage := filepath.Join(filepath.Dir(info.Name), ".newapi-restore-"+rollbackID)
	otherStage := filepath.Join(filepath.Dir(info.Name), ".newapi-restore-"+uuid.NewString())
	require.NoError(t, os.WriteFile(otherStage, []byte("other operation"), 0600))
	require.NoError(t, os.Symlink(otherStage, stage))
	require.NoError(t, manager.store.update(func(state *controlState) error {
		task := appendTask(state, TaskRestore, uuid.NewString())
		state.Recovery = &recoveryRecord{
			TaskID: task.ID, Phase: "restoring", RollbackPath: path,
			Preflight: savedPreflight{Preflight: Preflight{TargetFingerprint: info.Fingerprint}},
			Rollback:  Manifest{ID: rollbackID, Engine: info.Engine, ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, Size: archive.Size, SHA256: archive.SHA256},
		}
		return nil
	}))
	require.NoError(t, manager.Close())
	require.NoError(t, original.Model(&engineBalance{}).Where("id = 1").Update("value", 22).Error)

	t.Run("restart points at a different SQLite database", func(t *testing.T) {
		other, engine := engineFixture(t, "sqlite")
		require.NoError(t, other.AutoMigrate(&engineBalance{}))
		require.NoError(t, other.Create(&engineBalance{ID: 1, Value: 99}).Error)
		require.NoError(t, common.BusinessWork.HoldOnStartup(1))
		lifecycle := &backupTestLifecycle{}
		manager, err := NewManager(controlVolume, engine, lifecycle)
		require.NoError(t, err)
		defer manager.Close()

		require.ErrorContains(t, manager.Recover(ctx), "target database changed")
		var balance engineBalance
		require.NoError(t, other.WithContext(common.MaintenanceContext(ctx)).First(&balance, 1).Error)
		assert.EqualValues(t, 99, balance.Value)
		assert.Zero(t, lifecycle.resumed)
		assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
		assert.FileExists(t, path)
	})

	require.NoError(t, common.BusinessWork.HoldOnStartup(1))
	manager, err = NewManager(controlVolume, engine, &backupTestLifecycle{})
	require.NoError(t, err)
	defer manager.Close()
	require.Error(t, manager.Recover(ctx), "a symlink must not authorize replacement")
	require.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	link, err := os.Readlink(stage)
	require.NoError(t, err)
	assert.Equal(t, otherStage, link)
	require.FileExists(t, path)
	require.NoError(t, os.Remove(stage))
	require.NoError(t, os.WriteFile(stage, []byte("interrupted copy"), 0600))
	require.NoError(t, manager.Recover(ctx))
	assert.NoFileExists(t, stage)
	untouched, err := os.ReadFile(otherStage)
	require.NoError(t, err)
	assert.Equal(t, "other operation", string(untouched))
	var balance engineBalance
	require.NoError(t, original.WithContext(common.MaintenanceContext(ctx)).First(&balance, 1).Error)
	assert.EqualValues(t, 11, balance.Value, "rollback resumes on the original target")
}

func TestEngineExportPreservesAnExistingArchive(t *testing.T) {
	_, engine := engineFixture(t, "sqlite")
	path := filepath.Join(t.TempDir(), "rollback.archive")
	require.NoError(t, os.WriteFile(path, []byte("existing rollback point"), 0600))

	_, err := engine.Export(context.Background(), path)
	require.Error(t, err)
	existing, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "existing rollback point", string(existing))
}

func TestEngineRejectsCorruptArchiveBeforeChangingDatabase(t *testing.T) {
	db, engine := engineFixture(t, "sqlite")
	ctx := context.Background()
	require.NoError(t, db.AutoMigrate(&engineEntry{}))
	require.NoError(t, db.Create(&engineEntry{Amount: 19}).Error)
	path := filepath.Join(t.TempDir(), "snapshot.archive")
	archive, err := engine.Export(ctx, path)
	require.NoError(t, err)
	manifest := Manifest{Engine: "sqlite", ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, Size: archive.Size, SHA256: archive.SHA256}
	info, err := engine.Probe(ctx)
	require.NoError(t, err)
	// Valid SQLite bytes can still be the wrong snapshot. Check the copy
	// independently of the digest validated before opening the source again.
	changed := manifest
	changed.SHA256 = strings.Repeat("0", 64)
	require.ErrorContains(t, restoreSQLite(ctx, path, info, changed), "SHA-256")
	require.NoError(t, os.Truncate(path, archive.Size/2))
	err = engine.ValidateArchive(ctx, path, manifest)
	require.ErrorContains(t, err, "SHA-256")
	manifest.Size, manifest.SHA256, err = archiveDigest(ctx, path)
	require.NoError(t, err)
	require.Error(t, engine.ValidateArchive(ctx, path, manifest), "a matching manifest cannot turn a corrupt SQLite file into a valid archive")
	var entry engineEntry
	require.NoError(t, db.First(&entry).Error)
	assert.Equal(t, int64(19), entry.Amount)
}

func TestEngineMySQLRejectsNonTransactionalTables(t *testing.T) {
	db, engine := engineFixture(t, "mysql")
	info, err := engine.Probe(context.Background())
	require.NoError(t, err)
	if !info.Supported {
		t.Skip(info.Reason)
	}
	require.NoError(t, db.Exec("CREATE TABLE engine_nontransactional (value integer) ENGINE=MyISAM").Error)
	t.Cleanup(func() { _ = db.Exec("DROP TABLE IF EXISTS engine_nontransactional").Error })
	path := filepath.Join(t.TempDir(), "rejected.archive")
	_, err = engine.Export(context.Background(), path)
	require.Error(t, err)
	_, statErr := os.Stat(path)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
}

func TestEngineRejectsUnsupportedServerVersions(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			name := "TEST_BACKUP_REJECT_" + strings.ToUpper(dialect) + "_DSN"
			dsn := os.Getenv(name)
			if dsn == "" {
				t.Skip(name + " is not configured")
			}
			t.Setenv("TEST_BACKUP_"+strings.ToUpper(dialect)+"_DSN", dsn)
			_, engine := engineFixture(t, dialect)
			info, err := engine.Probe(context.Background())
			require.NoError(t, err)
			assert.False(t, info.Supported)
			assert.NotEmpty(t, info.Version)
			path := filepath.Join(t.TempDir(), "rejected.archive")
			_, err = engine.Export(context.Background(), path)
			require.Error(t, err)
			_, statErr := os.Stat(path)
			assert.True(t, errors.Is(statErr, os.ErrNotExist))
		})
	}
}

func TestEngineIsolatedMySQLPreflightRejectsInvalidSQLWithoutChangingMain(t *testing.T) {
	db, engine := engineFixture(t, "mysql")
	ctx := context.Background()
	require.NoError(t, db.Migrator().DropTable(&engineEntry{}))
	require.NoError(t, db.AutoMigrate(&engineEntry{}))
	require.NoError(t, db.Create(&engineEntry{Amount: 73}).Error)
	info, err := engine.Probe(ctx)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "invalid.archive")
	content := mysqlArchiveHeader + "CREATE TABLE preflight_probe (value integer);\nINSERT INTO preflight_probe VALUES (1);\nINVALID SQL;\n" + mysqlArchiveFooter
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	size, digest, err := archiveDigest(ctx, path)
	require.NoError(t, err)
	manifest := Manifest{Engine: info.Engine, DatabaseVersion: info.Version, ToolVersion: info.ToolVersion, ArchiveFormat: mysqlArchiveFormat, ArchiveVersion: ArchiveVersion, Size: size, SHA256: digest}
	require.ErrorContains(t, engine.ValidateArchive(ctx, path, manifest), "isolated restore verification")
	var entry engineEntry
	require.NoError(t, db.First(&entry).Error)
	assert.Equal(t, int64(73), entry.Amount)
	assert.False(t, db.Migrator().HasTable("preflight_probe"))
	markers, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".engine-preflight-*.json"))
	require.NoError(t, err)
	assert.Empty(t, markers)
}

func TestEngineCleansInterruptedIsolatedPreflightFromDurableMarker(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, engine := engineFixture(t, dialect)
			ctx := context.Background()
			info, err := engine.Probe(ctx)
			require.NoError(t, err)
			name := preflightDatabasePrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
			directory := filepath.Join(t.TempDir(), "work[1]")
			require.NoError(t, os.Mkdir(directory, 0700))
			marker, err := writeEnginePreflightMarker(directory, info, name)
			require.NoError(t, err)
			quote := byte('"')
			if dialect == "mysql" {
				quote = '`'
			}
			require.NoError(t, db.Exec("CREATE DATABASE "+quoteDatabaseIdentifier(name, quote)).Error)
			other := filepath.Join(directory, ".engine-preflight-"+preflightDatabasePrefix+strings.ReplaceAll(uuid.NewString(), "-", "")+".json")
			require.NoError(t, os.Rename(marker, other))
			require.Error(t, CleanupEnginePreflights(ctx, directory), "a mismatched file must not authorize DROP")
			require.FileExists(t, other)
			require.NoError(t, os.Symlink(other, marker))
			require.Error(t, CleanupEnginePreflights(ctx, directory))
			require.NoError(t, os.Remove(marker))
			query := "SELECT COUNT(*) FROM pg_database WHERE datname=?"
			if dialect == "mysql" {
				query = "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME=?"
			}
			var count int64
			require.NoError(t, db.Raw(query, name).Scan(&count).Error)
			require.EqualValues(t, 1, count)
			require.NoError(t, os.Rename(other, marker))
			require.NoError(t, CleanupEnginePreflights(ctx, directory))
			_, err = os.Stat(marker)
			assert.True(t, errors.Is(err, os.ErrNotExist))
			require.NoError(t, db.Raw(query, name).Scan(&count).Error)
			assert.Zero(t, count)
		})
	}
}

// Keep real database sessions while injecting failures at the command boundary.
type engineFaultConnector struct {
	driver.Connector
	beforeExec func(context.Context, string) error
	afterExec  func(string) error
}

func (c engineFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return engineFaultConnection{Conn: connection, beforeExec: c.beforeExec, afterExec: c.afterExec}, nil
}

type engineFaultConnection struct {
	driver.Conn
	beforeExec func(context.Context, string) error
	afterExec  func(string) error
}

func (c engineFaultConnection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.beforeExec != nil {
		if err := c.beforeExec(ctx, query); err != nil {
			return nil, err
		}
	}
	connection, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	result, err := connection.ExecContext(ctx, query, args)
	if err == nil && c.afterExec != nil {
		err = c.afterExec(query)
	}
	return result, err
}

func (c engineFaultConnection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	connection, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return connection.QueryContext(ctx, query, args)
}

func engineNetworkConnector(t *testing.T, dialect string) driver.Connector {
	t.Helper()
	if dialect == "mysql" {
		config, err := mysqlDriver.ParseDSN(os.Getenv("SQL_DSN"))
		require.NoError(t, err)
		connector, err := mysqlDriver.NewConnector(config)
		require.NoError(t, err)
		return connector
	}
	config, err := pgx.ParseConfig(os.Getenv("SQL_DSN"))
	require.NoError(t, err)
	config.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	return stdlib.GetConnector(*config)
}

func TestEnginePreflightRetainsMarkerWhenCreateAcknowledgementIsLost(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, engine := engineFixture(t, dialect)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			info, err := engine.Probe(ctx)
			require.NoError(t, err)
			directory := t.TempDir()
			var markerPath string
			var marker enginePreflightMarker
			pool := sql.OpenDB(engineFaultConnector{Connector: engineNetworkConnector(t, dialect), afterExec: func(query string) error {
				if !strings.HasPrefix(query, "CREATE DATABASE ") {
					return nil
				}
				markers, err := filepath.Glob(filepath.Join(directory, ".engine-preflight-*.json"))
				require.NoError(t, err)
				require.Len(t, markers, 1)
				markerPath = markers[0]
				data, err := os.ReadFile(markerPath)
				require.NoError(t, err)
				require.NoError(t, common.Unmarshal(data, &marker))
				return errors.New("injected lost CREATE DATABASE acknowledgement")
			}})
			defer pool.Close()
			var dialectWithLostResponse gorm.Dialector
			if dialect == "mysql" {
				dialectWithLostResponse = mysql.New(mysql.Config{Conn: pool})
			} else {
				dialectWithLostResponse = postgres.New(postgres.Config{Conn: pool, PreferSimpleProtocol: true})
			}
			interrupted, err := gorm.Open(dialectWithLostResponse, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			model.DB = interrupted
			defer func() { model.DB = db }()
			originalPool, err := db.DB()
			require.NoError(t, err)
			defer func() {
				if marker.Database != "" {
					assert.NoError(t, dropPreflightDatabase(context.Background(), originalPool, info.Engine, marker.Database))
				}
			}()
			path := filepath.Join(directory, "unused.archive")
			if dialect == "mysql" {
				err = preflightMySQLRestore(ctx, path, info)
			} else {
				err = preflightPostgresRestore(ctx, path, "unused-client", info)
			}
			require.Error(t, err)
			require.NotEmpty(t, marker.Database, "the real server committed CREATE before its acknowledgement was lost")
			model.DB = db
			var count int64
			query := "SELECT COUNT(*) FROM pg_database WHERE datname=?"
			if dialect == "mysql" {
				query = "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME=?"
			}
			require.NoError(t, db.Raw(query, marker.Database).Scan(&count).Error)
			assert.Equal(t, int64(1), count)
			require.FileExists(t, markerPath, "an unknown CREATE outcome must retain durable cleanup evidence")
			require.NoError(t, CleanupEnginePreflights(ctx, directory))
			require.NoError(t, db.Raw(query, marker.Database).Scan(&count).Error)
			assert.Zero(t, count)
			assert.NoFileExists(t, markerPath)
			require.NoError(t, CleanupEnginePreflights(ctx, directory), "cleanup is safe to repeat")
			assert.Zero(t, pool.Stats().InUse)
		})
	}
}

func TestEngineWriteProbeDiscardsSessionWhenTemporaryTableCleanupFails(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		for _, failure := range []string{"drop failed", "create response lost"} {
			t.Run(dialect+"/"+failure, func(t *testing.T) {
				_, _ = engineFixture(t, dialect)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var table string
				cleanupBounded := false
				pool := sql.OpenDB(engineFaultConnector{
					Connector: engineNetworkConnector(t, dialect),
					beforeExec: func(ctx context.Context, query string) error {
						if strings.HasPrefix(query, "DROP TABLE ") {
							_, cleanupBounded = ctx.Deadline()
							return errors.New("injected unavailable cleanup connection")
						}
						return nil
					},
					afterExec: func(query string) error {
						if name, ok := strings.CutPrefix(query, "CREATE TEMPORARY TABLE "); ok {
							table, _, _ = strings.Cut(name, " (")
							if failure == "create response lost" {
								return errors.New("injected lost CREATE TEMPORARY TABLE acknowledgement")
							}
						}
						return nil
					},
				})
				defer pool.Close()
				pool.SetMaxOpenConns(1)
				pool.SetMaxIdleConns(1)
				err := verifyRestoredDatabaseWrite(ctx, pool, common.DatabaseType(dialect))
				if failure == "create response lost" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.NotEmpty(t, table)
				assert.True(t, cleanupBounded, "a failed probe cleanup cannot block restore indefinitely")
				var value int
				require.NoError(t, pool.QueryRowContext(ctx, "SELECT 1").Scan(&value))
				assert.Equal(t, 1, value, "the pool remains usable after discarding the probe session")
				err = pool.QueryRowContext(ctx, "SELECT value FROM "+table).Scan(&value)
				require.Error(t, err, "temporary probe state must not survive in the pooled session")
				assert.Zero(t, pool.Stats().InUse)
			})
		}
	}
}

func TestEnginePostgresRejectsCustomCodeBeforeExport(t *testing.T) {
	for _, schema := range []string{"public", "pgbackup_probe"} {
		t.Run(schema, func(t *testing.T) {
			db, engine := engineFixture(t, "postgres")
			if schema != "public" {
				require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
				t.Cleanup(func() { assert.NoError(t, db.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
			}
			require.NoError(t, db.Exec("CREATE FUNCTION "+schema+".engine_unsafe_function() RETURNS integer LANGUAGE sql AS 'SELECT 1'").Error)
			t.Cleanup(func() {
				assert.NoError(t, db.Exec("DROP FUNCTION IF EXISTS "+schema+".engine_unsafe_function()").Error)
			})
			_, err := engine.Export(context.Background(), filepath.Join(t.TempDir(), "must-not-export.archive"))
			require.ErrorContains(t, err, "custom functions")
		})
	}
}

func TestEngineRestoreRequiresPermissionsOnTheActualTarget(t *testing.T) {
	for _, dialect := range []string{"mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, engine := engineFixture(t, dialect)
			ctx := context.Background()
			require.NoError(t, db.Migrator().DropTable(&engineEntry{}))
			require.NoError(t, db.AutoMigrate(&engineEntry{}))
			require.NoError(t, db.Create(&engineEntry{Amount: 81}).Error)
			info, err := engine.Probe(ctx)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "target-permissions.archive")
			archive, err := engine.Export(ctx, path)
			require.NoError(t, err)
			manifest := Manifest{Engine: info.Engine, DatabaseVersion: info.Version, ToolVersion: archive.ToolVersion,
				ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, Size: archive.Size, SHA256: archive.SHA256}
			role := "backup_perm_" + uuid.NewString()[:8]
			const password = "disposable-backup-permission-test"
			var limitedDriver gorm.Dialector
			var expectedReason string
			if dialect == "postgres" {
				require.NoError(t, db.Exec("CREATE ROLE "+quoteDatabaseIdentifier(role, '"')+" LOGIN CREATEDB PASSWORD "+quoteDatabaseLiteral(password)).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Exec("REVOKE ALL ON DATABASE "+quoteDatabaseIdentifier(info.Name, '"')+" FROM "+quoteDatabaseIdentifier(role, '"')).Error)
					assert.NoError(t, db.Exec("DROP ROLE "+quoteDatabaseIdentifier(role, '"')).Error)
				})
				require.NoError(t, db.Exec("GRANT CONNECT, CREATE, TEMP ON DATABASE "+quoteDatabaseIdentifier(info.Name, '"')+" TO "+quoteDatabaseIdentifier(role, '"')).Error)
				connection, err := url.Parse(os.Getenv("SQL_DSN"))
				require.NoError(t, err)
				// Reuse the fixture's allowed login while assuming the restricted
				// effective role; isolated test servers can restrict pg_hba to that
				// login even though their owner can create other roles.
				query := connection.Query()
				query.Set("options", strings.TrimSpace(query.Get("options")+" -c role="+role))
				connection.RawQuery = query.Encode()
				t.Setenv("SQL_DSN", connection.String())
				limitedDriver = postgres.New(postgres.Config{DSN: connection.String(), PreferSimpleProtocol: true})
				expectedReason = "ownership of the target schemas"
			} else {
				account := quoteDatabaseLiteral(role) + "@'%'"
				require.NoError(t, db.Exec("CREATE USER "+account+" IDENTIFIED BY "+quoteDatabaseLiteral(password)).Error)
				t.Cleanup(func() { assert.NoError(t, db.Exec("DROP USER "+account).Error) })
				require.NoError(t, db.Exec("GRANT PROCESS, BACKUP_ADMIN, SHOW_ROUTINE ON *.* TO "+account).Error)
				require.NoError(t, db.Exec("GRANT SELECT ON performance_schema.* TO "+account).Error)
				require.NoError(t, db.Exec("GRANT SELECT, INSERT, CREATE, ALTER, INDEX, REFERENCES, CREATE TEMPORARY TABLES, TRIGGER, EVENT ON "+quoteDatabaseIdentifier(info.Name, '`')+".* TO "+account).Error)
				connection, err := mysqlDriver.ParseDSN(os.Getenv("SQL_DSN"))
				require.NoError(t, err)
				connection.User, connection.Passwd = role, password
				t.Setenv("SQL_DSN", connection.FormatDSN())
				limitedDriver = mysql.Open(connection.FormatDSN())
				expectedReason = "direct schema-level"
			}
			limited, err := gorm.Open(limitedDriver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			pool, err := limited.DB()
			require.NoError(t, err)
			defer pool.Close()
			model.DB = limited
			defer func() { model.DB = db }()
			err = engine.ValidateArchive(ctx, path, manifest)
			require.ErrorContains(t, err, expectedReason)
			var entry engineEntry
			require.NoError(t, db.First(&entry).Error)
			assert.Equal(t, int64(81), entry.Amount)
			markers, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".engine-preflight-*.json"))
			require.NoError(t, err)
			assert.Empty(t, markers, "target permissions must be checked before a scratch import")
		})
	}
}
