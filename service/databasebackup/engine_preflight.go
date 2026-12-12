package databasebackup

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const preflightDatabasePrefix = "newapi_backup_preflight_"

type enginePreflightMarker struct {
	Engine      string `json:"engine"`
	Fingerprint string `json:"fingerprint"`
	Database    string `json:"database"`
}

// CleanupEnginePreflights runs before generic work-directory cleanup. A durable
// marker makes a server-side scratch database discoverable after an executor
// crash without guessing which similarly named databases belong to this app.
func CleanupEnginePreflights(ctx context.Context, workDirectory string) error {
	entries, err := os.ReadDir(workDirectory)
	if err != nil {
		return err
	}
	var paths []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".engine-preflight-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		stat, err := entry.Info()
		if err != nil || !stat.Mode().IsRegular() || stat.Size() > 4096 {
			return errors.New("An interrupted restore preflight marker could not be read")
		}
		paths = append(paths, filepath.Join(workDirectory, entry.Name()))
	}
	if len(paths) == 0 {
		return nil
	}
	info, err := NewEngine().Probe(ctx)
	if err != nil {
		return err
	}
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	for _, path := range paths {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return errors.New("An interrupted restore preflight marker could not be read")
		}
		var marker enginePreflightMarker
		if common.Unmarshal(data, &marker) != nil || marker.Engine != info.Engine || marker.Fingerprint != info.Fingerprint || marker.Database == info.Name {
			return errors.New("An interrupted restore preflight belongs to a different database")
		}
		id, ok := strings.CutPrefix(marker.Database, preflightDatabasePrefix)
		parsed, parseErr := uuid.Parse(id)
		if !ok || parseErr != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 ||
			id != strings.ReplaceAll(parsed.String(), "-", "") || filepath.Base(path) != ".engine-preflight-"+marker.Database+".json" {
			return errors.New("An interrupted restore preflight has an invalid database identity")
		}
		if err = dropPreflightDatabase(ctx, db, marker.Engine, marker.Database); err != nil {
			return err
		}
		if err = os.Remove(path); err != nil {
			return errors.New("An interrupted restore preflight marker could not be removed")
		}
	}
	return syncDirectory(workDirectory)
}

func writeEnginePreflightMarker(directory string, info DatabaseInfo, database string) (string, error) {
	data, err := common.Marshal(enginePreflightMarker{Engine: info.Engine, Fingerprint: info.Fingerprint, Database: database})
	if err != nil {
		return "", err
	}
	path := filepath.Join(directory, ".engine-preflight-"+database+".json")
	if err = writePrivateFile(path, data); err != nil {
		return "", errors.New("The restore preflight recovery marker could not be persisted")
	}
	return path, nil
}

func dropPreflightDatabase(ctx context.Context, db *sql.DB, engine, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	quote := byte('"')
	if engine == string(common.DatabaseTypeMySQL) {
		quote = '`'
	}
	query := "DROP DATABASE IF EXISTS " + quoteDatabaseIdentifier(name, quote)
	if engine == string(common.DatabaseTypePostgreSQL) {
		query += " WITH (FORCE)"
	}
	if _, err := db.ExecContext(ctx, query); err != nil {
		return engineDatabaseError("The isolated restore verification database could not be removed", err)
	}
	return nil
}

func preflightPostgresRestore(ctx context.Context, path, restore string, info DatabaseInfo) (resultErr error) {
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	var allowed bool
	if err = db.QueryRowContext(ctx, "SELECT rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&allowed); err != nil {
		return engineDatabaseError("PostgreSQL isolated restore permissions could not be checked", err)
	}
	if !allowed {
		return errors.New("PostgreSQL restore preflight requires CREATEDB permission for an isolated verification database")
	}
	var encoding, collate, ctype, provider string
	var locale, rules sql.NullString
	if err = db.QueryRowContext(ctx, `SELECT pg_encoding_to_char(encoding), datcollate, datctype, datlocprovider, datlocale, daticurules
		FROM pg_database WHERE datname=current_database()`).Scan(&encoding, &collate, &ctype, &provider, &locale, &rules); err != nil {
		return engineDatabaseError("PostgreSQL restore encoding and collation could not be checked", err)
	}
	name := preflightDatabasePrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	query := "CREATE DATABASE " + quoteDatabaseIdentifier(name, '"') + " WITH TEMPLATE template0 ENCODING " + quoteDatabaseLiteral(encoding)
	query += " LC_COLLATE " + quoteDatabaseLiteral(collate) + " LC_CTYPE " + quoteDatabaseLiteral(ctype)
	switch provider {
	case "c":
		query += " LOCALE_PROVIDER libc"
	case "i":
		query += " LOCALE_PROVIDER icu ICU_LOCALE " + quoteDatabaseLiteral(locale.String)
		if rules.Valid {
			query += " ICU_RULES " + quoteDatabaseLiteral(rules.String)
		}
	case "b":
		query += " LOCALE_PROVIDER builtin BUILTIN_LOCALE " + quoteDatabaseLiteral(locale.String)
	default:
		return errors.New("The PostgreSQL locale provider cannot be reproduced for isolated restore verification")
	}
	marker, err := writeEnginePreflightMarker(filepath.Dir(path), info, name)
	if err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, query); err != nil {
		// CREATE may have committed before its acknowledgement was lost. Keep
		// the marker until cleanup confirms the scratch database is absent.
		return engineDatabaseError("The isolated PostgreSQL verification database could not be created", err)
	}
	defer func() {
		if err := dropPreflightDatabase(ctx, db, info.Engine, name); err != nil {
			resultErr = err
			return
		}
		if err := os.Remove(marker); err != nil {
			resultErr = errors.New("The restore preflight recovery marker could not be removed")
		}
	}()
	environment, cleanup, err := postgresClientEnvironment(filepath.Dir(path), info.Name, name)
	if err != nil {
		return err
	}
	defer cleanup()
	command := exec.CommandContext(ctx, restore, "--dbname=service=newapi_backup", "--single-transaction", "--exit-on-error", "--no-owner", "--no-privileges", "--no-tablespaces", path)
	command.Env = environment
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err = command.Run(); err != nil {
		return errors.New("The PostgreSQL archive failed isolated restore verification; check archive compatibility and restore permissions")
	}
	config, err := pgx.ParseConfig(os.Getenv("SQL_DSN"))
	if err != nil {
		return errors.New("The PostgreSQL verification connection could not be configured")
	}
	config.Database = name
	config.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	verification := stdlib.OpenDB(*config)
	defer verification.Close()
	verification.SetMaxOpenConns(1)
	if err = verifyPostgresDatabase(ctx, verification); err != nil {
		return err
	}
	return verifyRestoredDatabaseWrite(ctx, verification, common.DatabaseTypePostgreSQL)
}

func preflightMySQLRestore(ctx context.Context, path string, info DatabaseInfo) (resultErr error) {
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	var charset, collation string
	if err = db.QueryRowContext(ctx, "SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME=DATABASE()").Scan(&charset, &collation); err != nil {
		return engineDatabaseError("MySQL restore encoding and collation could not be checked", err)
	}
	name := preflightDatabasePrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	marker, err := writeEnginePreflightMarker(filepath.Dir(path), info, name)
	if err != nil {
		return err
	}
	query := "CREATE DATABASE " + quoteDatabaseIdentifier(name, '`') + " CHARACTER SET " + quoteDatabaseIdentifier(charset, '`') + " COLLATE " + quoteDatabaseIdentifier(collation, '`')
	if _, err = db.ExecContext(ctx, query); err != nil {
		// A failed response cannot prove that CREATE did not commit. The next
		// cleanup uses this durable identity to remove only our scratch DB.
		return errors.New("MySQL restore preflight requires permission to create an isolated verification database")
	}
	defer func() {
		if err := dropPreflightDatabase(ctx, db, info.Engine, name); err != nil {
			resultErr = err
			return
		}
		if err := os.Remove(marker); err != nil {
			resultErr = errors.New("The restore preflight recovery marker could not be removed")
		}
	}()
	credentials, cleanup, err := mysqlClientFile(filepath.Dir(path), info)
	if err != nil {
		return err
	}
	defer cleanup()
	client, err := exec.LookPath("mysql")
	if err != nil {
		return errors.New("The MySQL restore client is unavailable")
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("The MySQL archive could not be opened")
	}
	defer file.Close()
	command := exec.CommandContext(ctx, client, "--defaults-file="+credentials, "--no-login-paths", "--binary-mode", "--skip-named-commands", "--local-infile=0", "--database="+name)
	command.Env = databaseClientEnvironment()
	command.Stdin, command.Stdout, command.Stderr = file, io.Discard, io.Discard
	if err = command.Run(); err != nil {
		return errors.New("The MySQL archive failed isolated restore verification; check archive compatibility and restore permissions")
	}
	config, err := mysql.ParseDSN(os.Getenv("SQL_DSN"))
	if err != nil {
		return errors.New("The MySQL verification connection could not be configured")
	}
	config.DBName = name
	connector, err := mysql.NewConnector(config)
	if err != nil {
		return errors.New("The MySQL verification connection could not be configured")
	}
	verification := sql.OpenDB(connector)
	defer verification.Close()
	verification.SetMaxOpenConns(1)
	if err = verifyMySQLDatabase(ctx, verification); err != nil {
		return err
	}
	return verifyRestoredDatabaseWrite(ctx, verification, common.DatabaseTypeMySQL)
}

func quoteDatabaseLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
