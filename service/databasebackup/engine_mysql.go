package databasebackup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-sql-driver/mysql"
)

const mysqlArchiveHeader = "-- new-api database backup mysql-sql-v1\n"
const mysqlArchiveFooter = "\n-- new-api database backup complete\n"

func mysqlClientFile(directory string, info DatabaseInfo) (string, func(), error) {
	config, err := mysql.ParseDSN(os.Getenv("SQL_DSN"))
	if err != nil || config.DBName != info.Name || (config.Net != "tcp" && config.Net != "unix") {
		return "", nil, errors.New("The existing MySQL connection settings could not be reused safely")
	}
	if strings.ContainsAny(config.User+config.Passwd+config.Addr, "\x00") {
		return "", nil, errors.New("The MySQL credential cannot be represented safely in a client file")
	}
	var text strings.Builder
	text.WriteString("[client]\n")
	escape := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t")
	fmt.Fprintf(&text, "user=\"%s\"\npassword=\"%s\"\n", escape.Replace(config.User), escape.Replace(config.Passwd))
	if config.Net == "unix" {
		fmt.Fprintf(&text, "protocol=socket\nsocket=\"%s\"\n", escape.Replace(config.Addr))
	} else {
		host, port, splitErr := net.SplitHostPort(config.Addr)
		if splitErr != nil {
			return "", nil, errors.New("The MySQL host and port could not be reused safely")
		}
		fmt.Fprintf(&text, "protocol=tcp\nhost=\"%s\"\nport=\"%s\"\n", escape.Replace(host), escape.Replace(port))
	}
	switch config.TLSConfig {
	case "", "false":
		text.WriteString("ssl-mode=DISABLED\n")
	case "true":
		text.WriteString("ssl-mode=VERIFY_IDENTITY\n")
	case "skip-verify":
		text.WriteString("ssl-mode=REQUIRED\n")
	case "preferred":
		text.WriteString("ssl-mode=PREFERRED\n")
	default:
		return "", nil, errors.New("The MySQL custom TLS profile is not supported by the backup client")
	}
	// mysqldump does not recognize connect-timeout in the shared [client]
	// group; place the mysql-only option in its own group.
	text.WriteString("[mysql]\nconnect-timeout=10\n")
	file, err := os.CreateTemp(directory, ".mysql-client-")
	if err != nil {
		return "", nil, errors.New("Temporary database credentials could not be created")
	}
	cleanup := func() { _ = os.Remove(file.Name()) }
	if _, err = io.WriteString(file, text.String()); err != nil {
		_ = file.Close()
		cleanup()
		return "", nil, errors.New("Temporary database credentials could not be written")
	}
	if err = file.Close(); err != nil {
		cleanup()
		return "", nil, errors.New("Temporary database credentials could not be persisted")
	}
	return file.Name(), cleanup, nil
}

// acquireMySQLBackupLock refuses environments where a logical snapshot cannot
// be protected against external DDL without locking ordinary business writes.
// In particular, stock MySQL 5.7 has no suitable lock and is never downgraded to
// FLUSH TABLES WITH READ LOCK or a whole-database read lock.
func acquireMySQLBackupLock(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	connection, err := db.Conn(ctx)
	if err != nil {
		return nil, engineDatabaseError("The MySQL backup connection could not be opened", err)
	}
	if err = mysqlBackupVisibility(ctx, connection); err != nil {
		_ = connection.Close()
		return nil, err
	}
	if _, err = connection.ExecContext(ctx, "SET @newapi_backup_previous_lock_wait_timeout = @@SESSION.lock_wait_timeout"); err == nil {
		_, err = connection.ExecContext(ctx, "SET SESSION lock_wait_timeout = 2")
	}
	if err == nil {
		_, err = connection.ExecContext(ctx, "LOCK INSTANCE FOR BACKUP")
	}
	if err != nil {
		releaseMySQLBackupLock(connection)
		return nil, engineDatabaseError("MySQL online backup requires BACKUP_ADMIN and an available backup lock", err)
	}
	var supported bool
	err = connection.QueryRowContext(ctx, `SELECT @@performance_schema = 1 AND EXISTS (
		SELECT 1 FROM performance_schema.setup_instruments WHERE NAME = 'wait/lock/metadata/sql/mdl' AND ENABLED = 'YES')`).Scan(&supported)
	if err == nil && supported {
		var unsupported int
		err = connection.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND (TABLE_TYPE <> 'BASE TABLE' OR ENGINE <> 'InnoDB')) +
			(SELECT COUNT(*) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND REFERENCED_TABLE_SCHEMA IS NOT NULL AND REFERENCED_TABLE_SCHEMA <> DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND (CREATE_OPTIONS LIKE '%DIRECTORY%' OR CREATE_OPTIONS LIKE '%TABLESPACE%'))`).Scan(&unsupported)
		if err == nil && unsupported != 0 {
			releaseMySQLBackupLock(connection)
			return nil, errors.New("Online MySQL backups require InnoDB tables without views, triggers, routines, events, cross-database references or external tablespaces")
		}
		if err == nil {
			// Exercise the actual monitoring view before opening the snapshot.
			var pending int
			err = connection.QueryRowContext(ctx, "SELECT COUNT(*) FROM performance_schema.metadata_locks WHERE LOCK_STATUS = 'PENDING' AND (OBJECT_TYPE = 'BACKUP LOCK' OR OBJECT_SCHEMA = DATABASE())").Scan(&pending)
			if err == nil && pending != 0 {
				releaseMySQLBackupLock(connection)
				return nil, errors.New("The database backup yielded to a conflicting DDL operation")
			}
		}
	} else if err == nil {
		err = errors.New("MySQL metadata lock monitoring must be enabled for online backups")
	}
	if err != nil {
		releaseMySQLBackupLock(connection)
		if !supported {
			return nil, errors.New("MySQL metadata lock monitoring is unavailable")
		}
		return nil, engineDatabaseError("The MySQL database does not meet online backup requirements", err)
	}
	return connection, nil
}

func mysqlBackupVisibility(ctx context.Context, connection *sql.Conn) error {
	var database string
	if err := connection.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		return engineDatabaseError("MySQL backup permissions could not be checked", err)
	}
	rows, err := connection.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return engineDatabaseError("MySQL backup permissions could not be checked", err)
	}
	defer rows.Close()
	global, schema := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var grant string
		if err = rows.Scan(&grant); err != nil {
			return engineDatabaseError("MySQL backup permissions could not be checked", err)
		}
		privileges, scope, found := strings.Cut(grant, " ON ")
		if !found {
			continue
		}
		var destination map[string]bool
		if strings.HasPrefix(scope, "*.* TO ") {
			destination = global
		} else if strings.HasPrefix(scope, quoteDatabaseIdentifier(database, '`')+".* TO ") {
			destination = schema
		} else {
			continue
		}
		for permission := range strings.SplitSeq(strings.TrimPrefix(privileges, "GRANT "), ",") {
			destination[strings.TrimSpace(permission)] = true
		}
	}
	if err = rows.Err(); err != nil {
		return engineDatabaseError("MySQL backup permissions could not be checked", err)
	}
	globalAll := global["ALL PRIVILEGES"]
	if !globalAll && (!global["PROCESS"] || (!global["SHOW_ROUTINE"] && !global["SELECT"])) {
		return errors.New("MySQL online backups require PROCESS and SHOW_ROUTINE visibility to detect external DDL and unsupported objects")
	}
	for _, permission := range []string{"SELECT", "TRIGGER", "EVENT"} {
		if !globalAll && !global[permission] && !schema["ALL PRIVILEGES"] && !schema[permission] {
			return errors.New("MySQL online backups require schema-level SELECT, TRIGGER and EVENT visibility")
		}
	}
	return nil
}

func releaseMySQLBackupLock(connection *sql.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, unlockErr := connection.ExecContext(ctx, "UNLOCK INSTANCE")
	_, resetErr := connection.ExecContext(ctx, "SET SESSION lock_wait_timeout = @newapi_backup_previous_lock_wait_timeout")
	if unlockErr != nil || resetErr != nil {
		// A failed unlock must not return a connection still holding the
		// instance lock to the pool. ErrBadConn tells database/sql to discard it.
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = connection.Close()
}

func exportMySQL(ctx context.Context, file *os.File, info DatabaseInfo) (ArchiveInfo, error) {
	archive := ArchiveInfo{Format: mysqlArchiveFormat}
	credentials, cleanup, err := mysqlClientFile(filepath.Dir(file.Name()), info)
	if err != nil {
		return archive, err
	}
	defer cleanup()
	db, err := mainSQLDatabase()
	if err != nil {
		return archive, err
	}
	guard, err := acquireMySQLBackupLock(ctx, db)
	if err != nil {
		return archive, err
	}
	defer releaseMySQLBackupLock(guard)
	if err = guard.QueryRowContext(ctx, "SELECT UNIX_TIMESTAMP()").Scan(&archive.SnapshotAt); err != nil {
		return archive, engineDatabaseError("The MySQL snapshot time could not be read", err)
	}
	if _, err = io.WriteString(file, mysqlArchiveHeader); err != nil {
		return archive, errors.New("The database backup could not be written")
	}
	commandContext, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	monitorDone := make(chan struct{})
	go monitorMySQLDump(commandContext, cancel, db, info.Name, monitorDone)
	command := exec.CommandContext(commandContext, info.ToolPath, "--defaults-file="+credentials, "--no-login-paths",
		"--single-transaction", "--quick", "--skip-lock-tables", "--set-gtid-purged=OFF",
		"--no-tablespaces", "--column-statistics=0", "--hex-blob", "--skip-comments", "--skip-add-locks", info.Name)
	command.Env = databaseClientEnvironment()
	command.Stdout, command.Stderr = &exportFileWriter{file: file}, io.Discard
	runErr := command.Run()
	cause := context.Cause(commandContext)
	cancel(nil)
	<-monitorDone
	if cause != nil {
		return archive, cause
	}
	if runErr != nil {
		return archive, errors.New("MySQL export failed; check database permissions, connectivity and DDL lock conflicts")
	}
	if _, err = io.WriteString(file, mysqlArchiveFooter); err != nil {
		return archive, errors.New("The database backup could not be persisted to disk")
	}
	return archive, nil
}

func monitorMySQLDump(ctx context.Context, cancel context.CancelCauseFunc, db *sql.DB, database string, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkContext, stop := context.WithTimeout(ctx, time.Second)
			var blocked bool
			err := db.QueryRowContext(checkContext, `SELECT EXISTS (SELECT 1 FROM performance_schema.metadata_locks
				WHERE LOCK_STATUS = 'PENDING' AND (OBJECT_TYPE = 'BACKUP LOCK' OR OBJECT_SCHEMA = ?))`, database).Scan(&blocked)
			stop()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				cancel(errors.New("MySQL lock contention could not be monitored safely"))
				return
			}
			if blocked {
				cancel(errors.New("The database backup yielded to a conflicting DDL operation"))
				return
			}
		}
	}
}

func validateMySQLArchive(ctx context.Context, path string, manifest Manifest, info DatabaseInfo) error {
	if manifest.ArchiveFormat != mysqlArchiveFormat || databaseVersionNumber(manifest.DatabaseVersion)/10000 > info.VersionNumber/10000 {
		return errors.New("The MySQL archive is incompatible with the target server version")
	}
	if _, err := exec.LookPath("mysql"); err != nil {
		return errors.New("The MySQL restore client is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("The MySQL archive could not be opened")
	}
	defer file.Close()
	header := make([]byte, len(mysqlArchiveHeader))
	if _, err = io.ReadFull(file, header); err != nil || string(header) != mysqlArchiveHeader {
		return errors.New("The MySQL archive header is invalid")
	}
	if _, err = file.Seek(-int64(len(mysqlArchiveFooter)), io.SeekEnd); err != nil {
		return errors.New("The MySQL archive is incomplete")
	}
	footer := make([]byte, len(mysqlArchiveFooter))
	if _, err = io.ReadFull(file, footer); err != nil || string(footer) != mysqlArchiveFooter {
		return errors.New("The MySQL archive is incomplete")
	}
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	guard, err := acquireMySQLBackupLock(ctx, db)
	if err != nil {
		return err
	}
	releaseMySQLBackupLock(guard)
	rows, err := db.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return engineDatabaseError("MySQL restore permissions could not be checked", err)
	}
	defer rows.Close()
	permissions := make(map[string]bool)
	allPrivileges := false
	for rows.Next() {
		var grant string
		if err = rows.Scan(&grant); err != nil {
			return engineDatabaseError("MySQL restore permissions could not be checked", err)
		}
		privileges, scope, found := strings.Cut(grant, " ON ")
		if !found || (!strings.HasPrefix(scope, "*.* TO ") && !strings.HasPrefix(scope, quoteDatabaseIdentifier(info.Name, '`')+".* TO ")) {
			continue
		}
		privileges = strings.TrimPrefix(privileges, "GRANT ")
		if privileges == "ALL PRIVILEGES" {
			allPrivileges = true
			break
		}
		for permission := range strings.SplitSeq(privileges, ",") {
			permissions[strings.TrimSpace(permission)] = true
		}
	}
	if err = rows.Err(); err != nil {
		return engineDatabaseError("MySQL restore permissions could not be checked", err)
	}
	for _, required := range []string{"SELECT", "INSERT", "CREATE", "DROP", "ALTER", "INDEX", "REFERENCES", "CREATE TEMPORARY TABLES"} {
		if !allPrivileges && !permissions[required] {
			return errors.New("MySQL restore requires direct schema-level SELECT, INSERT, CREATE, DROP, ALTER, INDEX, REFERENCES and CREATE TEMPORARY TABLES permissions")
		}
	}
	_ = rows.Close()
	if common.BusinessWork.Status().Phase == common.MaintenanceFrozen {
		return nil
	}
	return preflightMySQLRestore(ctx, path, info)
}

func restoreMySQL(ctx context.Context, path string, info DatabaseInfo) error {
	client, err := exec.LookPath("mysql")
	if err != nil {
		return errors.New("The MySQL restore client is unavailable")
	}
	credentials, cleanup, err := mysqlClientFile(filepath.Dir(path), info)
	if err != nil {
		return err
	}
	defer cleanup()
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME")
	if err != nil {
		return engineDatabaseError("The MySQL restore target could not be inspected", err)
	}
	var prefix strings.Builder
	prefix.WriteString("SET SESSION lock_wait_timeout = 5;\nSET FOREIGN_KEY_CHECKS=0;\n")
	for rows.Next() {
		var table string
		if err = rows.Scan(&table); err != nil {
			_ = rows.Close()
			return engineDatabaseError("The MySQL restore target could not be inspected", err)
		}
		prefix.WriteString("DROP TABLE " + quoteDatabaseIdentifier(table, '`') + ";\n")
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return engineDatabaseError("The MySQL restore target could not be inspected", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("The MySQL archive could not be opened")
	}
	defer file.Close()
	command := exec.CommandContext(ctx, client, "--defaults-file="+credentials, "--no-login-paths", "--binary-mode", "--skip-named-commands", "--local-infile=0", "--database="+info.Name)
	command.Env = databaseClientEnvironment()
	command.Stdin = io.MultiReader(strings.NewReader(prefix.String()), file, strings.NewReader("\nSET FOREIGN_KEY_CHECKS=1;\n"))
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err = command.Run(); err != nil {
		return errors.New("MySQL restore failed; the deployment must remain in recovery mode")
	}
	return nil
}
