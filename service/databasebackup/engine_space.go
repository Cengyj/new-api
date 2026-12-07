package databasebackup

import (
	"context"
	"errors"
	"math"

	"github.com/QuantumNous/new-api/common"
)

// RestoreSpaceInfo supplies conservative, uncompressed budgets in addition to
// the already downloaded source archive. A remote server's volume free space
// is deliberately unknown: SQL database-size queries cannot prove it.
type RestoreSpaceInfo struct {
	CurrentDatabaseBytes int64
	LocalRequiredBytes   int64
}

func (e *mainDatabaseEngine) RestoreSpace(ctx context.Context) (RestoreSpaceInfo, error) {
	var result RestoreSpaceInfo
	db, err := mainSQLDatabase()
	if err != nil {
		return result, err
	}
	switch common.MainDatabaseType() {
	case common.DatabaseTypePostgreSQL:
		err = db.QueryRowContext(ctx, "SELECT pg_database_size(current_database())").Scan(&result.CurrentDatabaseBytes)
	case common.DatabaseTypeMySQL:
		err = db.QueryRowContext(ctx, "SELECT COALESCE(SUM(DATA_LENGTH + INDEX_LENGTH), 0) FROM information_schema.TABLES WHERE TABLE_SCHEMA=DATABASE()").Scan(&result.CurrentDatabaseBytes)
	case common.DatabaseTypeSQLite:
		var pages, pageSize int64
		if err = db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err == nil {
			err = db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize)
		}
		if pages <= 0 || pageSize <= 0 || pages > math.MaxInt64/pageSize {
			return result, errors.New("The SQLite database size could not be budgeted safely")
		}
		result.CurrentDatabaseBytes = pages * pageSize
	default:
		return result, errors.New("This database engine is not supported for restore space checks")
	}
	if err != nil {
		return result, engineDatabaseError("The database restore space budget could not be determined", err)
	}
	if result.CurrentDatabaseBytes < 0 || result.CurrentDatabaseBytes > (math.MaxInt64-(256<<20))/4 {
		return result, errors.New("The database restore space budget is too large")
	}
	// SQL dumps may encode binary values as hex and need additional DDL space.
	// For SQLite this also covers the rollback snapshot plus same-volume copy.
	result.LocalRequiredBytes = result.CurrentDatabaseBytes*3 + 256<<20
	return result, nil
}
