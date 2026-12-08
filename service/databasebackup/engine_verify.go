package databasebackup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
)

func (e *mainDatabaseEngine) VerifyPostRestore(ctx context.Context) error {
	db, err := mainSQLDatabase()
	if err != nil {
		return err
	}
	switch common.MainDatabaseType() {
	case common.DatabaseTypeSQLite:
		err = verifySQLiteDatabase(ctx, db)
	case common.DatabaseTypePostgreSQL:
		err = verifyPostgresDatabase(ctx, db)
	case common.DatabaseTypeMySQL:
		err = verifyMySQLDatabase(ctx, db)
	default:
		return errors.New("This database engine is not supported for restore validation")
	}
	if err != nil {
		return err
	}
	return verifyRestoredDatabaseWrite(ctx, db, common.MainDatabaseType())
}

func verifyRestoredDatabaseWrite(ctx context.Context, db *sql.DB, engine common.DatabaseType) error {
	connection, err := db.Conn(ctx)
	if err != nil {
		return engineDatabaseError("The restored database could not open a connection", err)
	}
	defer connection.Close()
	quote := byte('"')
	if engine == common.DatabaseTypeMySQL {
		quote = '`'
	}
	name := quoteDatabaseIdentifier("newapi_restore_probe_"+strings.ReplaceAll(uuid.NewString(), "-", ""), quote)
	// Register cleanup before CREATE: a failed acknowledgement can still leave
	// the temporary table in this physical session.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if _, err := connection.ExecContext(cleanupCtx, "DROP TABLE "+name); err != nil {
			// This table belongs only to the probe connection. Closing its
			// physical session removes it even if DROP was not acknowledged;
			// never put a session with an unknown cleanup result back in the pool.
			_ = connection.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if _, err = connection.ExecContext(ctx, "CREATE TEMPORARY TABLE "+name+" (value integer NOT NULL)"); err != nil {
		return engineDatabaseError("The restored database failed its write check", err)
	}
	if _, err = connection.ExecContext(ctx, "INSERT INTO "+name+" (value) VALUES (1)"); err != nil {
		return engineDatabaseError("The restored database failed its write check", err)
	}
	var value int
	if err = connection.QueryRowContext(ctx, "SELECT value FROM "+name).Scan(&value); err != nil || value != 1 {
		return errors.New("The restored database failed its read-after-write check")
	}
	return nil
}

func verifyPostgresDatabase(ctx context.Context, db *sql.DB) error {
	var invalid bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class t ON t.oid=i.indrelid
		JOIN pg_namespace n ON n.oid=t.relnamespace WHERE n.nspname !~ '^pg_'
		AND n.nspname <> 'information_schema' AND (NOT i.indisvalid OR NOT i.indisready))
		OR EXISTS (SELECT 1 FROM pg_constraint c JOIN pg_namespace n ON n.oid=c.connamespace
		WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema' AND NOT c.convalidated)`).Scan(&invalid); err != nil {
		return engineDatabaseError("PostgreSQL constraints could not be validated after restore", err)
	}
	if invalid {
		return errors.New("The restored PostgreSQL database contains invalid indexes or constraints")
	}
	rows, err := db.QueryContext(ctx, `SELECT sn.nspname, s.relname, tn.nspname, t.relname, a.attname, q.seqincrement
		FROM pg_class s JOIN pg_namespace sn ON sn.oid=s.relnamespace
		JOIN pg_sequence q ON q.seqrelid=s.oid
		JOIN pg_depend d ON d.objid=s.oid AND d.deptype IN ('a','i')
		JOIN pg_class t ON t.oid=d.refobjid JOIN pg_namespace tn ON tn.oid=t.relnamespace
		JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=d.refobjsubid
		WHERE s.relkind='S' AND sn.nspname !~ '^pg_'`)
	if err != nil {
		return engineDatabaseError("PostgreSQL sequences could not be inspected after restore", err)
	}
	type sequence struct {
		schema, name, tableSchema, table, column string
		increment                                int64
	}
	var sequences []sequence
	for rows.Next() {
		var entry sequence
		if err = rows.Scan(&entry.schema, &entry.name, &entry.tableSchema, &entry.table, &entry.column, &entry.increment); err != nil {
			_ = rows.Close()
			return engineDatabaseError("PostgreSQL sequences could not be inspected after restore", err)
		}
		sequences = append(sequences, entry)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return engineDatabaseError("PostgreSQL sequences could not be inspected after restore", err)
	}
	for _, entry := range sequences {
		sequenceName := quoteDatabaseIdentifier(entry.schema, '"') + "." + quoteDatabaseIdentifier(entry.name, '"')
		tableName := quoteDatabaseIdentifier(entry.tableSchema, '"') + "." + quoteDatabaseIdentifier(entry.table, '"')
		var last int64
		var called bool
		if err = db.QueryRowContext(ctx, "SELECT last_value, is_called FROM "+sequenceName).Scan(&last, &called); err != nil {
			return engineDatabaseError("A restored PostgreSQL sequence could not be read", err)
		}
		aggregate := "MAX"
		if entry.increment < 0 {
			aggregate = "MIN"
		}
		var boundary sql.NullInt64
		if err = db.QueryRowContext(ctx, "SELECT "+aggregate+"("+quoteDatabaseIdentifier(entry.column, '"')+") FROM "+tableName).Scan(&boundary); err != nil {
			return engineDatabaseError("A restored PostgreSQL sequence could not be verified", err)
		}
		if !boundary.Valid {
			continue
		}
		next := last
		if called {
			if entry.increment > 0 && last > math.MaxInt64-entry.increment || entry.increment < 0 && last < math.MinInt64-entry.increment {
				return errors.New("A restored PostgreSQL sequence is exhausted")
			}
			next += entry.increment
		}
		if entry.increment > 0 && next <= boundary.Int64 || entry.increment < 0 && next >= boundary.Int64 {
			return errors.New("A restored PostgreSQL sequence would reuse an existing identifier")
		}
	}
	return nil
}

func verifyMySQLDatabase(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT c.TABLE_NAME, c.COLUMN_NAME, t.AUTO_INCREMENT
		FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
		ON c.TABLE_SCHEMA=t.TABLE_SCHEMA AND c.TABLE_NAME=t.TABLE_NAME
		WHERE c.TABLE_SCHEMA=DATABASE() AND c.EXTRA LIKE '%auto_increment%'`)
	if err != nil {
		return engineDatabaseError("MySQL auto-increment values could not be inspected after restore", err)
	}
	type autoIncrement struct {
		table, column string
		next          sql.NullInt64
	}
	var increments []autoIncrement
	for rows.Next() {
		var entry autoIncrement
		if err = rows.Scan(&entry.table, &entry.column, &entry.next); err != nil {
			_ = rows.Close()
			return engineDatabaseError("MySQL auto-increment values could not be inspected after restore", err)
		}
		increments = append(increments, entry)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return engineDatabaseError("MySQL auto-increment values could not be inspected after restore", err)
	}
	for _, entry := range increments {
		var maximum sql.NullInt64
		if err = db.QueryRowContext(ctx, "SELECT MAX("+quoteDatabaseIdentifier(entry.column, '`')+") FROM "+quoteDatabaseIdentifier(entry.table, '`')).Scan(&maximum); err != nil {
			return engineDatabaseError("A restored MySQL auto-increment value could not be checked", err)
		}
		if maximum.Valid && (!entry.next.Valid || entry.next.Int64 <= maximum.Int64) {
			return errors.New("A restored MySQL auto-increment value would reuse an existing identifier")
		}
	}
	// MySQL does not retroactively validate rows after FOREIGN_KEY_CHECKS is
	// turned back on, so explicitly verify every restored foreign key.
	rows, err = db.QueryContext(ctx, `SELECT CONSTRAINT_NAME, TABLE_NAME, COLUMN_NAME, REFERENCED_TABLE_SCHEMA,
		REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA=DATABASE() AND REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION`)
	if err != nil {
		return engineDatabaseError("MySQL foreign keys could not be inspected after restore", err)
	}
	type foreignKey struct {
		name, table, targetSchema, targetTable string
		columns, targetColumns                 []string
	}
	var constraints []foreignKey
	for rows.Next() {
		var name, table, column, schema, targetTable, targetColumn string
		if err = rows.Scan(&name, &table, &column, &schema, &targetTable, &targetColumn); err != nil {
			_ = rows.Close()
			return engineDatabaseError("MySQL foreign keys could not be inspected after restore", err)
		}
		if len(constraints) == 0 || constraints[len(constraints)-1].name != name || constraints[len(constraints)-1].table != table {
			constraints = append(constraints, foreignKey{name: name, table: table, targetSchema: schema, targetTable: targetTable})
		}
		entry := &constraints[len(constraints)-1]
		entry.columns = append(entry.columns, column)
		entry.targetColumns = append(entry.targetColumns, targetColumn)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return engineDatabaseError("MySQL foreign keys could not be inspected after restore", err)
	}
	for _, entry := range constraints {
		var joins, conditions []string
		for i, column := range entry.columns {
			source := "c." + quoteDatabaseIdentifier(column, '`')
			target := "p." + quoteDatabaseIdentifier(entry.targetColumns[i], '`')
			joins = append(joins, source+"="+target)
			conditions = append(conditions, source+" IS NOT NULL")
		}
		conditions = append(conditions, "p."+quoteDatabaseIdentifier(entry.targetColumns[0], '`')+" IS NULL")
		query := fmt.Sprintf("SELECT EXISTS (SELECT 1 FROM %s c LEFT JOIN %s.%s p ON %s WHERE %s LIMIT 1)",
			quoteDatabaseIdentifier(entry.table, '`'), quoteDatabaseIdentifier(entry.targetSchema, '`'),
			quoteDatabaseIdentifier(entry.targetTable, '`'), strings.Join(joins, " AND "), strings.Join(conditions, " AND "))
		var invalid bool
		if err = db.QueryRowContext(ctx, query).Scan(&invalid); err != nil {
			return engineDatabaseError("A restored MySQL foreign key could not be checked", err)
		}
		if invalid {
			return errors.New("The restored MySQL database contains a foreign key violation")
		}
	}
	return nil
}
