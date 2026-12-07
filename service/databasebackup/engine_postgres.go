package databasebackup

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/jackc/pgx/v5"
)

func postgresTool(ctx context.Context, name string, major int) (string, string, error) {
	var candidates []string
	if root := os.Getenv("DATABASE_BACKUP_PG_BIN_DIR"); root != "" {
		candidates = append(candidates, filepath.Join(root, name))
	} else {
		candidates = append(candidates, filepath.Join("/usr/lib/postgresql", strconv.Itoa(major), "bin", name))
		installed, _ := filepath.Glob("/usr/lib/postgresql/*/bin/" + name)
		slices.Sort(installed)
		candidates = append(candidates, installed...)
		if path, err := exec.LookPath(name); err == nil {
			candidates = append(candidates, path)
		}
	}
	var selectedPath, selectedVersion string
	var oldPath, oldVersion string
	oldMajor := 0
	selectedMajor := int(^uint(0) >> 1)
	for _, candidate := range candidates {
		version, err := databaseToolVersion(ctx, candidate)
		if err != nil {
			continue
		}
		clientMajor := databaseVersionNumber(version) / 10000
		if clientMajor < major && clientMajor > oldMajor {
			oldPath, oldVersion, oldMajor = candidate, version, clientMajor
		}
		if clientMajor < major || clientMajor >= selectedMajor {
			continue
		}
		selectedPath, selectedVersion, selectedMajor = candidate, version, clientMajor
		if clientMajor == major {
			return selectedPath, selectedVersion, nil
		}
	}
	if selectedPath == "" {
		return oldPath, oldVersion, errors.New("The PostgreSQL client is missing or older than the database server")
	}
	return selectedPath, selectedVersion, nil
}

// Overwrite streams pg_restore output into psql. Check both executables during
// online preflight, using the same installation that performs the overwrite.
func postgresRestoreTools(ctx context.Context, minMajor int) (string, string, error) {
	restore, version, err := postgresTool(ctx, "pg_restore", minMajor)
	if err != nil {
		return "", "", err
	}
	psql := filepath.Join(filepath.Dir(restore), "psql")
	psqlVersion, err := databaseToolVersion(ctx, psql)
	if err != nil || databaseVersionNumber(psqlVersion)/10000 < databaseVersionNumber(version)/10000 {
		return "", "", errors.New("PostgreSQL restore requires a compatible psql executable beside pg_restore")
	}
	return restore, psql, nil
}

// postgresClientEnvironment reproduces the host connection in a private
// service/pass file. Neither the DSN nor a password appears in process argv,
// inherited SQL_DSN variables, tool errors, or task output.
func postgresClientEnvironment(directory, sourceDatabase, targetDatabase string) ([]string, func(), error) {
	dsn := os.Getenv("SQL_DSN")
	config, err := pgx.ParseConfig(dsn)
	if err != nil || config.Database != sourceDatabase {
		return nil, nil, errors.New("The existing PostgreSQL connection settings could not be reused safely")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || strings.Contains(parsed.Host, ",") || strings.Contains(parsed.Query().Get("host"), ",") {
		return nil, nil, errors.New("The existing PostgreSQL connection settings could not be reused safely")
	}
	secretDir, err := os.MkdirTemp(directory, ".pg-client-")
	if err != nil {
		return nil, nil, errors.New("Temporary database credentials could not be created")
	}
	cleanup := func() { _ = os.RemoveAll(secretDir) }
	values := map[string]string{
		"host": config.Host, "port": strconv.Itoa(int(config.Port)), "user": config.User,
		"dbname": targetDatabase, "connect_timeout": "10", "application_name": "newapi_database_backup",
	}
	// libpq and pgx share the default TLS policy (prefer). Explicit connection
	// TLS options must survive the handoff, including client certificates.
	for _, key := range []string{"sslmode", "sslcert", "sslkey", "sslrootcert", "sslcrl", "sslcrldir", "sslpassword", "ssl_min_protocol_version", "ssl_max_protocol_version", "channel_binding", "target_session_attrs", "options"} {
		if value := parsed.Query().Get(key); value != "" {
			values[key] = value
		}
	}
	if _, ok := values["sslmode"]; !ok && config.TLSConfig == nil {
		values["sslmode"] = "disable"
	}
	var service strings.Builder
	service.WriteString("[newapi_backup]\n")
	for key, value := range values {
		if strings.ContainsAny(value, "\r\n\x00") || value != strings.TrimSpace(value) {
			cleanup()
			return nil, nil, errors.New("The PostgreSQL connection contains a value unsupported by the backup client")
		}
		fmt.Fprintf(&service, "%s=%s\n", key, value)
	}
	if strings.ContainsAny(config.Password, "\r\n\x00") {
		cleanup()
		return nil, nil, errors.New("The PostgreSQL credential cannot be represented safely in a password file")
	}
	password := strings.NewReplacer("\\", "\\\\", ":", "\\:").Replace(config.Password)
	servicePath := filepath.Join(secretDir, "pg_service.conf")
	passPath := filepath.Join(secretDir, "pgpass")
	if err = os.WriteFile(servicePath, []byte(service.String()), 0600); err == nil {
		err = os.WriteFile(passPath, []byte("*:*:*:*:"+password+"\n"), 0600)
	}
	if err != nil {
		cleanup()
		return nil, nil, errors.New("Temporary database credentials could not be written")
	}
	environment := databaseClientEnvironment()
	environment = append(environment, "PGSERVICEFILE="+servicePath, "PGPASSFILE="+passPath, "PGSERVICE=newapi_backup")
	return environment, cleanup, nil
}

func databaseClientEnvironment() []string {
	var environment []string
	for _, key := range []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "SYSTEMROOT"} {
		if value, ok := os.LookupEnv(key); ok {
			environment = append(environment, key+"="+value)
		}
	}
	return environment
}

func exportPostgres(ctx context.Context, file *os.File, info DatabaseInfo) (ArchiveInfo, error) {
	archive := ArchiveInfo{Format: postgresArchiveFormat}
	environment, cleanup, err := postgresClientEnvironment(filepath.Dir(file.Name()), info.Name, info.Name)
	if err != nil {
		return archive, err
	}
	defer cleanup()
	db, err := mainSQLDatabase()
	if err != nil {
		return archive, err
	}
	transaction, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return archive, engineDatabaseError("The PostgreSQL snapshot could not be started", err)
	}
	defer transaction.Rollback()
	if err = postgresBackupObjectPolicy(ctx, transaction); err != nil {
		return archive, err
	}
	var snapshot string
	if err = transaction.QueryRowContext(ctx, "SELECT pg_export_snapshot(), floor(extract(epoch FROM transaction_timestamp()))::bigint").Scan(&snapshot, &archive.SnapshotAt); err != nil {
		return archive, engineDatabaseError("The PostgreSQL snapshot could not be created", err)
	}
	commandContext, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	monitorDone := make(chan struct{})
	go monitorPostgresDump(commandContext, cancel, db, info.Name, monitorDone)
	command := exec.CommandContext(commandContext, info.ToolPath, "--format=custom", "--no-owner", "--no-privileges", "--no-tablespaces", "--lock-wait-timeout=2s", "--snapshot="+snapshot)
	command.Env = environment
	command.Stdout = &exportFileWriter{file: file}
	command.Stderr = io.Discard
	runErr := command.Run()
	cause := context.Cause(commandContext)
	cancel(nil)
	<-monitorDone
	if cause != nil {
		return archive, cause
	}
	if runErr != nil {
		return archive, errors.New("PostgreSQL export failed; check database permissions, connectivity and DDL lock conflicts")
	}
	return archive, nil
}

func monitorPostgresDump(ctx context.Context, cancel context.CancelCauseFunc, db *sql.DB, database string, done chan<- struct{}) {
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
			err := db.QueryRowContext(checkContext, `SELECT EXISTS (
				SELECT 1 FROM pg_locks waiter
				WHERE NOT waiter.granted AND EXISTS (
					SELECT 1 FROM unnest(pg_blocking_pids(waiter.pid)) AS blocker(pid)
					JOIN pg_stat_activity exporter ON exporter.pid = blocker.pid
					WHERE exporter.datname = $1 AND exporter.application_name = 'newapi_database_backup'
				))`, database).Scan(&blocked)
			stop()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				cancel(errors.New("PostgreSQL lock contention could not be monitored safely"))
				return
			}
			if blocked {
				cancel(errors.New("The database backup yielded to a conflicting DDL operation"))
				return
			}
		}
	}
}

func validatePostgresArchive(ctx context.Context, path string, manifest Manifest, info DatabaseInfo) error {
	if manifest.ArchiveFormat != postgresArchiveFormat {
		return errors.New("The backup archive format is incompatible")
	}
	sourceMajor := databaseVersionNumber(manifest.DatabaseVersion) / 10000
	dumpMajor := databaseVersionNumber(manifest.ToolVersion) / 10000
	targetMajor := info.VersionNumber / 10000
	if sourceMajor < 18 || sourceMajor > targetMajor || dumpMajor < sourceMajor {
		return errors.New("The PostgreSQL archive or export client is incompatible with the target server version")
	}
	restore, _, err := postgresRestoreTools(ctx, max(targetMajor, dumpMajor))
	if err != nil {
		return err
	}
	// Rendering every archive entry exercises decompression and data blocks;
	// --list alone only reads the table of contents of a potentially damaged file.
	command := exec.CommandContext(ctx, restore, "--file=-", "--no-owner", "--no-privileges", path)
	command.Env = databaseClientEnvironment()
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err = command.Run(); err != nil {
		return errors.New("The PostgreSQL restore client cannot read the complete archive")
	}
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	if err = postgresBackupObjectPolicy(ctx, db); err != nil {
		return err
	}
	// The overwrite drops every user schema with CASCADE. PostgreSQL requires
	// ownership of each schema, including inherited owner-role privileges;
	// being able to create and own a separate trial database is insufficient.
	var allowed bool
	if err = db.QueryRowContext(ctx, `SELECT has_database_privilege(current_database(), 'CREATE') AND has_database_privilege(current_database(), 'TEMP')
		AND NOT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname !~ '^pg_'
		AND nspname <> 'information_schema' AND NOT pg_has_role(nspowner, 'USAGE'))`).Scan(&allowed); err != nil {
		return engineDatabaseError("PostgreSQL restore permissions could not be checked", err)
	}
	if !allowed {
		return errors.New("PostgreSQL restore requires ownership of the target schemas and database CREATE permission")
	}
	if common.BusinessWork.Status().Phase == common.MaintenanceFrozen {
		// The selected archive already passed isolated preflight online. During
		// the fenced phase this is either its integrity recheck or validation of
		// the freshly exported rollback point; do not create another scratch DB.
		return nil
	}
	return preflightPostgresRestore(ctx, path, restore, info)
}

func postgresBackupObjectPolicy(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var unsafe bool
	err := db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema') OR
		EXISTS (SELECT 1 FROM pg_trigger WHERE NOT tgisinternal) OR
		EXISTS (SELECT 1 FROM pg_event_trigger) OR
		EXISTS (SELECT 1 FROM pg_extension WHERE extname<>'plpgsql') OR
		EXISTS (SELECT 1 FROM pg_class t JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema' AND t.relkind IN ('v','m','f'))`).Scan(&unsafe)
	if err != nil {
		return engineDatabaseError("PostgreSQL backup object safety could not be checked", err)
	}
	if unsafe {
		return errors.New("Online PostgreSQL backups require ordinary tables and sequences without custom functions, triggers, views, foreign tables or extensions")
	}
	return nil
}

func restorePostgres(ctx context.Context, path string, manifest Manifest, info DatabaseInfo) error {
	restore, psql, err := postgresRestoreTools(ctx, max(info.VersionNumber, databaseVersionNumber(manifest.ToolVersion))/10000)
	if err != nil {
		return err
	}
	// pg_dump omits the initdb-created public schema in a normal full dump.
	// Determine whether this archive creates it or merely references it before
	// removing the current schemas, otherwise a clean restore would fail.
	listing := exec.CommandContext(ctx, restore, "--list", path)
	listing.Env = databaseClientEnvironment()
	listing.Stderr = io.Discard
	listOutput, err := listing.StdoutPipe()
	if err != nil {
		return errors.New("The PostgreSQL archive schema list could not be read")
	}
	if err = listing.Start(); err != nil {
		return errors.New("The PostgreSQL archive schema list could not be read")
	}
	toc, err := os.CreateTemp(filepath.Dir(path), ".pg-restore-list-")
	if err != nil {
		_ = listOutput.Close()
		_ = listing.Wait()
		return errors.New("The PostgreSQL restore schema list could not be created")
	}
	defer os.Remove(toc.Name())
	createsPublic, referencesPublic := false, false
	scanner := bufio.NewScanner(listOutput)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 6 && fields[3] == "SCHEMA" && fields[5] == "public" {
			createsPublic = true
			// The public SCHEMA entry can emit only comments instead of CREATE
			// when it is an initdb object. Always create it explicitly below.
			continue
		}
		if len(fields) >= 5 && fields[4] == "public" {
			referencesPublic = true
		}
		if _, err = io.WriteString(toc, scanner.Text()+"\n"); err != nil {
			break
		}
	}
	readErr := scanner.Err()
	writeErr := err
	closeErr := toc.Close()
	_ = listOutput.Close()
	if err = listing.Wait(); err != nil || readErr != nil || writeErr != nil || closeErr != nil {
		return errors.New("The PostgreSQL archive schema list could not be read")
	}
	environment, cleanup, err := postgresClientEnvironment(filepath.Dir(path), info.Name, info.Name)
	if err != nil {
		return err
	}
	defer cleanup()
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT nspname FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema' ORDER BY nspname")
	if err != nil {
		return engineDatabaseError("The PostgreSQL restore target could not be inspected", err)
	}
	var prefix strings.Builder
	prefix.WriteString("BEGIN;\nSET LOCAL lock_timeout = '5s';\n")
	for rows.Next() {
		var schema string
		if err = rows.Scan(&schema); err != nil {
			_ = rows.Close()
			return engineDatabaseError("The PostgreSQL restore target could not be inspected", err)
		}
		prefix.WriteString("DROP SCHEMA " + quoteDatabaseIdentifier(schema, '"') + " CASCADE;\n")
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return engineDatabaseError("The PostgreSQL restore target could not be inspected", err)
	}
	if referencesPublic || createsPublic {
		prefix.WriteString("CREATE SCHEMA public;\n")
	}
	// A COMMIT is supplied only after pg_restore has successfully emitted the
	// complete archive. A truncated stream or either process dying leaves the
	// PostgreSQL transaction uncommitted and the pre-restore database intact.
	pipeReader, pipeWriter := io.Pipe()
	defer pipeReader.Close()
	producerResult := make(chan error, 1)
	go func() {
		_, writeErr := io.WriteString(pipeWriter, prefix.String())
		if writeErr == nil {
			producer := exec.CommandContext(ctx, restore, "--file=-", "--no-owner", "--no-privileges", "--no-tablespaces", "--use-list="+toc.Name(), path)
			producer.Env = databaseClientEnvironment()
			producer.Stdout, producer.Stderr = pipeWriter, io.Discard
			writeErr = producer.Run()
		}
		if writeErr == nil {
			_, writeErr = io.WriteString(pipeWriter, "\nCOMMIT;\n")
		}
		_ = pipeWriter.CloseWithError(writeErr)
		producerResult <- writeErr
	}()
	consumer := exec.CommandContext(ctx, psql, "--no-psqlrc", "--set=ON_ERROR_STOP=1", "--file=-")
	consumer.Env = environment
	consumer.Stdin, consumer.Stdout, consumer.Stderr = pipeReader, io.Discard, io.Discard
	runErr := consumer.Run()
	_ = pipeReader.Close()
	producerErr := <-producerResult
	if runErr != nil || producerErr != nil {
		return errors.New("PostgreSQL restore failed; the deployment must remain in recovery mode")
	}
	return nil
}

func quoteDatabaseIdentifier(value string, quote byte) string {
	mark := string(quote)
	return mark + strings.ReplaceAll(value, mark, mark+mark) + mark
}
