package databasebackup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shirou/gopsutil/disk"
)

const (
	postgresArchiveFormat = "postgres-custom-v1"
	mysqlArchiveFormat    = "mysql-sql-v1"
	sqliteArchiveFormat   = "sqlite-v1"
)

type mainDatabaseEngine struct{}

func NewEngine() Engine { return &mainDatabaseEngine{} }

func mainSQLDatabase() (*sql.DB, error) {
	if model.DB == nil {
		return nil, errors.New("The main database is not initialized")
	}
	db, err := model.DB.DB()
	if err != nil {
		return nil, errors.New("The main database connection is unavailable")
	}
	return db, nil
}

func (e *mainDatabaseEngine) Probe(ctx context.Context) (DatabaseInfo, error) {
	info := DatabaseInfo{Engine: string(common.MainDatabaseType()), SeparateLogDatabase: os.Getenv("LOG_SQL_DSN") != ""}
	db, err := mainSQLDatabase()
	if err != nil {
		return info, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var identity string
	switch common.MainDatabaseType() {
	case common.DatabaseTypePostgreSQL:
		if err = db.QueryRowContext(ctx, "SELECT current_database(), current_setting('server_version'), COALESCE(inet_server_addr()::text, 'local') || ':' || COALESCE(inet_server_port()::text, 'local')").Scan(&info.Name, &info.Version, &identity); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		if err = db.QueryRowContext(ctx, "SHOW server_version_num").Scan(&info.VersionNumber); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		if info.VersionNumber < 180000 {
			info.Reason = "Database backups and restores require PostgreSQL 18.0 or later"
			break
		}
		info.ToolPath, info.ToolVersion, err = postgresTool(ctx, "pg_dump", info.VersionNumber/10000)
		if err != nil {
			info.Reason = err.Error()
			break
		}
		info.Supported = true
	case common.DatabaseTypeMySQL:
		if err = db.QueryRowContext(ctx, "SELECT DATABASE(), VERSION(), @@server_uuid").Scan(&info.Name, &info.Version, &identity); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		info.VersionNumber = databaseVersionNumber(info.Version)
		if info.VersionNumber < 80003 || strings.Contains(strings.ToLower(info.Version), "mariadb") {
			info.Reason = "This MySQL server lacks the backup lock required for online consistency"
			break
		}
		info.ToolPath, err = exec.LookPath("mysqldump")
		if err != nil {
			info.Reason = "The MySQL backup client is unavailable"
			break
		}
		info.ToolVersion, err = databaseToolVersion(ctx, info.ToolPath)
		if err != nil || strings.Contains(strings.ToLower(info.ToolVersion), "mariadb") || databaseVersionNumber(info.ToolVersion)/10000 < info.VersionNumber/10000 {
			info.Reason = "A compatible MySQL backup client is required"
			break
		}
		info.Supported = true
	case common.DatabaseTypeSQLite:
		if err = db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&info.Version); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		rows, queryErr := db.QueryContext(ctx, "PRAGMA database_list")
		if queryErr != nil {
			return info, engineDatabaseError("Database detection failed", queryErr)
		}
		defer rows.Close()
		for rows.Next() {
			var sequence int
			var name, path string
			if err = rows.Scan(&sequence, &name, &path); err != nil {
				return info, engineDatabaseError("Database detection failed", err)
			}
			if name == "main" {
				info.Name = path
				identity = path
			}
		}
		if err = rows.Err(); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		info.VersionNumber = databaseVersionNumber(info.Version)
		info.ToolVersion = "SQLite " + info.Version + " (application driver)"
		info.ToolPath = "application driver"
		if info.Name == "" {
			info.Reason = "Online backups require a persistent SQLite database"
			break
		}
		var journal string
		if err = db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
			return info, engineDatabaseError("Database detection failed", err)
		}
		if !strings.EqualFold(journal, "wal") {
			info.Reason = "Online SQLite backups require WAL journal mode"
			break
		}
		info.Supported = true
	default:
		info.Reason = "This database engine is not supported for backups"
	}
	// LOG_SQL_DSN can establish another pool for the same physical database.
	// Such log tables are included in the main-database archive, so compare the
	// live connections rather than inferring scope from a configured DSN.
	if info.SeparateLogDatabase && common.LogDatabaseType() == common.MainDatabaseType() && model.LOG_DB != nil {
		logPool, logErr := model.LOG_DB.DB()
		if logErr == nil {
			var logName, logIdentity string
			switch common.MainDatabaseType() {
			case common.DatabaseTypePostgreSQL:
				logErr = logPool.QueryRowContext(ctx, "SELECT current_database(), COALESCE(inet_server_addr()::text, 'local') || ':' || COALESCE(inet_server_port()::text, 'local')").Scan(&logName, &logIdentity)
			case common.DatabaseTypeMySQL:
				logErr = logPool.QueryRowContext(ctx, "SELECT DATABASE(), @@server_uuid").Scan(&logName, &logIdentity)
			case common.DatabaseTypeSQLite:
				logErr = logPool.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&logName)
				logIdentity = logName
			}
			if logErr == nil && logName == info.Name && logIdentity == identity {
				info.SeparateLogDatabase = false
			}
		}
	}
	fingerprint := sha256.Sum256([]byte(info.Engine + "\x00" + identity + "\x00" + info.Name))
	info.Fingerprint = hex.EncodeToString(fingerprint[:])
	return info, nil
}

func (e *mainDatabaseEngine) Export(ctx context.Context, path string) (archive ArchiveInfo, resultErr error) {
	info, err := e.Probe(ctx)
	if err != nil {
		return ArchiveInfo{}, err
	}
	if !info.Supported {
		return ArchiveInfo{}, errors.New(info.Reason)
	}
	if err = checkDatabaseDiskSpace(path, 0); err != nil {
		return ArchiveInfo{}, err
	}
	space, err := e.RestoreSpace(ctx)
	if err != nil {
		return ArchiveInfo{}, err
	}
	// Exclusive creation establishes which file this export owns. A retry can
	// encounter an earlier archive at the same path, including a rollback point.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return ArchiveInfo{}, errors.New("The backup archive could not be created")
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && resultErr == nil {
			resultErr = errors.New("The database backup could not be persisted to disk")
		}
		if resultErr != nil {
			_ = os.Remove(path)
		}
	}()
	switch info.Engine {
	case string(common.DatabaseTypePostgreSQL):
		archive, err = exportPostgres(ctx, file, info)
	case string(common.DatabaseTypeMySQL):
		archive, err = exportMySQL(ctx, file, info)
	case string(common.DatabaseTypeSQLite):
		archive, err = exportSQLite(ctx, file.Name(), info)
	}
	if err != nil {
		return ArchiveInfo{}, err
	}
	// A durable recovery record can only point to a durable directory entry.
	if err = file.Sync(); err == nil {
		err = syncDirectory(filepath.Dir(path))
	}
	if err != nil {
		return ArchiveInfo{}, errors.New("The database backup could not be persisted to disk")
	}
	// Engine-specific exporters have released snapshots and connections before
	// hashing or returning the file to the object-storage stage.
	archive.Size, archive.SHA256, err = archiveDigest(ctx, path)
	if err != nil {
		return ArchiveInfo{}, err
	}
	archive.ToolVersion = info.ToolVersion
	if info.Engine == string(common.DatabaseTypePostgreSQL) && databaseVersionNumber(info.ToolVersion)/10000 > info.VersionNumber/10000 {
		// A newer dump client can emit SQL the source server cannot execute.
		// Prove this particular archive on the same server before rotating R2.
		restore, _, err := postgresRestoreTools(ctx, databaseVersionNumber(archive.ToolVersion)/10000)
		if err != nil {
			return ArchiveInfo{}, err
		}
		if err = preflightPostgresRestore(ctx, path, restore, info); err != nil {
			return ArchiveInfo{}, err
		}
	}
	archive.DatabaseBytes = space.CurrentDatabaseBytes
	return archive, nil
}

func (e *mainDatabaseEngine) ValidateArchive(ctx context.Context, path string, manifest Manifest) error {
	info, err := e.Probe(ctx)
	if err != nil {
		return err
	}
	return validateArchiveForTarget(ctx, path, manifest, info)
}

func validateArchiveForTarget(ctx context.Context, path string, manifest Manifest, info DatabaseInfo) error {
	if !info.Supported {
		return errors.New(info.Reason)
	}
	if manifest.Engine != info.Engine || manifest.ArchiveVersion != ArchiveVersion {
		return errors.New("The backup archive is incompatible with the current database")
	}
	size, digest, err := archiveDigest(ctx, path)
	if err != nil {
		return err
	}
	if size != manifest.Size || digest != manifest.SHA256 {
		return errors.New("The backup archive size or SHA-256 does not match")
	}
	switch info.Engine {
	case string(common.DatabaseTypePostgreSQL):
		return validatePostgresArchive(ctx, path, manifest, info)
	case string(common.DatabaseTypeMySQL):
		return validateMySQLArchive(ctx, path, manifest, info)
	case string(common.DatabaseTypeSQLite):
		if manifest.ArchiveFormat != sqliteArchiveFormat {
			return errors.New("The backup archive format is incompatible")
		}
		return verifySQLiteFile(ctx, path)
	}
	return errors.New("This database engine is not supported for restores")
}

// Restore requires the deployment-wide maintenance fence and a verified
// rollback archive. The caller retains that fence on every failure, including
// process restarts, until rollback and cache/connection reload have completed.
func (e *mainDatabaseEngine) Restore(ctx context.Context, path string, manifest Manifest, targetFingerprint string) error {
	if common.BusinessWork.Status().Phase != common.MaintenanceFrozen {
		return errors.New("Database restore requires the deployment to be frozen")
	}
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return err
	}
	done()
	info, err := e.Probe(ctx)
	if err != nil {
		return err
	}
	if err = info.checkRestoreTarget(targetFingerprint); err != nil {
		return err
	}
	if err = validateArchiveForTarget(ctx, path, manifest, info); err != nil {
		return err
	}
	switch info.Engine {
	case string(common.DatabaseTypePostgreSQL):
		return restorePostgres(ctx, path, manifest, info)
	case string(common.DatabaseTypeMySQL):
		return restoreMySQL(ctx, path, info)
	case string(common.DatabaseTypeSQLite):
		return restoreSQLite(ctx, path, info, manifest)
	}
	return errors.New("This database engine is not supported for restores")
}

var databaseVersionPattern = regexp.MustCompile(`(?:^|[^0-9])(\d+)\.(\d+)(?:\.(\d+))?`)

func databaseVersionNumber(value string) int {
	parts := databaseVersionPattern.FindStringSubmatch(value)
	if len(parts) == 0 {
		return 0
	}
	major, _ := strconv.Atoi(parts[1])
	minor, _ := strconv.Atoi(parts[2])
	patch, _ := strconv.Atoi(parts[3])
	return major*10000 + minor*100 + patch
}

func databaseToolVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, path, "--version")
	command.Env = databaseClientEnvironment()
	var output strings.Builder
	command.Stdout = &boundedToolOutput{writer: &output, remaining: 4096}
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return "", errors.New("The database client could not be executed")
	}
	version := strings.TrimSpace(output.String())
	if databaseVersionNumber(version) == 0 {
		return "", errors.New("The database client version could not be detected")
	}
	return version, nil
}

type boundedToolOutput struct {
	writer    io.Writer
	remaining int
}

func (w *boundedToolOutput) Write(data []byte) (int, error) {
	n := len(data)
	if w.remaining > 0 {
		written, err := w.writer.Write(data[:min(n, w.remaining)])
		w.remaining -= written
		if err != nil {
			return written, err
		}
	}
	return n, nil
}

func engineDatabaseError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code := "cancelled"
		if errors.Is(err, context.DeadlineExceeded) {
			code = "timeout"
		}
		return common.NewMessage("{{operation}} (database code: {{code}})", map[string]any{"operation": operation, "code": code})
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return common.NewMessage("{{operation}} (database code: {{code}})", map[string]any{"operation": operation, "code": pgErr.Code})
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return common.NewMessage("{{operation}} (database code: {{code}})", map[string]any{"operation": operation, "code": mysqlErr.Number})
	}
	// Driver/network errors and tool stderr can contain DSNs, credentials,
	// SQL values or secret-bearing options. Never propagate their raw text.
	return errors.New(operation)
}

var errArchiveMissing = errors.New("The backup archive could not be opened")

func archiveDigest(ctx context.Context, path string) (int64, string, error) {
	entry, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, "", errArchiveMissing
	}
	if err != nil || !entry.Mode().IsRegular() {
		return 0, "", errors.New("The backup archive is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, "", errors.New("The backup archive could not be opened")
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || !os.SameFile(entry, stat) {
		return 0, "", errors.New("The backup archive is not a regular file")
	}
	hash := sha256.New()
	buffer := make([]byte, 256*1024)
	var size int64
	for {
		if err = ctx.Err(); err != nil {
			return 0, "", err
		}
		n, readErr := file.Read(buffer)
		if n > 0 {
			_, _ = hash.Write(buffer[:n])
			size += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, "", errors.New("The backup archive could not be read")
		}
	}
	return size, hex.EncodeToString(hash.Sum(nil)), nil
}

func checkDatabaseDiskSpace(path string, needed int64) error {
	usage, err := disk.Usage(filepath.Dir(path))
	if err != nil {
		return errors.New("Available disk space could not be determined")
	}
	reserve := max(uint64(256<<20), usage.Total/20)
	if needed < 0 || usage.Free <= reserve || uint64(needed) > usage.Free-reserve {
		return errors.New("Insufficient disk space to preserve the database safety reserve")
	}
	return nil
}

type exportFileWriter struct {
	file    *os.File
	written int64
}

func (w *exportFileWriter) Write(data []byte) (int, error) {
	if w.written == 0 || w.written >= 1024*1024 {
		if err := checkDatabaseDiskSpace(w.file.Name(), 0); err != nil {
			return 0, err
		}
		w.written = 0
	}
	n, err := w.file.Write(data)
	w.written += int64(n)
	return n, err
}
