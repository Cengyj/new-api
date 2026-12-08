package model

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// maintenancePool remains stable across reconnects, including in GORM handles
// retained by authorization adapters. No global *gorm.DB pointer is replaced.
type maintenancePool struct {
	mu    sync.RWMutex
	pool  gorm.ConnPool
	sqlDB *sql.DB
}

func InstallDatabaseMaintenanceGate(db *gorm.DB) error {
	if _, ok := db.ConnPool.(*maintenancePool); ok {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	pool := &maintenancePool{pool: db.ConnPool, sqlDB: sqlDB}
	db.ConnPool, db.Statement.ConnPool = pool, pool
	return nil
}

func (pool *maintenancePool) GetDBConn() (*sql.DB, error) {
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.sqlDB, nil
}

func (pool *maintenancePool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.pool.PrepareContext(ctx, query)
}

func (pool *maintenancePool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.pool.ExecContext(ctx, query, args...)
}

func (pool *maintenancePool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.pool.QueryContext(ctx, query, args...)
}

func (pool *maintenancePool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		// sql.Row has no public error constructor. database/sql checks this
		// canceled context before obtaining a connection or executing SQL.
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		pool.mu.RLock()
		defer pool.mu.RUnlock()
		return pool.sqlDB.QueryRowContext(canceled, query, args...)
	}
	defer done()
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	return pool.pool.QueryRowContext(ctx, query, args...)
}

func (pool *maintenancePool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	var tx gorm.ConnPool
	switch beginner := pool.pool.(type) {
	case gorm.ConnPoolBeginner:
		tx, err = beginner.BeginTx(ctx, options)
	case gorm.TxBeginner:
		tx, err = beginner.BeginTx(ctx, options)
	default:
		err = gorm.ErrInvalidTransaction
	}
	if err != nil {
		done()
		return nil, err
	}
	committer, ok := tx.(gorm.TxCommitter)
	if !ok {
		done()
		return nil, gorm.ErrInvalidTransaction
	}
	return &maintenanceTransaction{ConnPool: tx, committer: committer, done: done}, nil
}

type maintenanceTransaction struct {
	gorm.ConnPool
	committer gorm.TxCommitter
	done      func()
}

func (tx *maintenanceTransaction) Commit() error {
	defer tx.done()
	return tx.committer.Commit()
}

func (tx *maintenanceTransaction) Rollback() error {
	defer tx.done()
	return tx.committer.Rollback()
}

// An independently configured log connection can alias the primary through a
// different hostname or role. Fence all such same-engine pools conservatively.
func additionalRestoreLogPool() (*sql.DB, error) {
	if LOG_DB == nil || LOG_DB == DB || !common.UsingLogDatabase(common.MainDatabaseType()) {
		return nil, nil
	}
	return LOG_DB.DB()
}

// CheckMainDatabaseDrained additionally catches rows/transactions obtained
// through database/sql which outlive a GORM callback.
func CheckMainDatabaseDrained() error {
	if DB == nil {
		return errors.New("main database is unavailable")
	}
	sqlDB, err := DB.DB()
	if err != nil {
		return err
	}
	if active := sqlDB.Stats().InUse; active != 0 {
		return fmt.Errorf("main database still has %d active connections", active)
	}
	logPool, err := additionalRestoreLogPool()
	if err != nil {
		return err
	}
	if logPool != nil && logPool.Stats().InUse != 0 {
		return errors.New("log database still has active connections")
	}
	return nil
}

func CloseMainDatabaseForRestore(ctx context.Context) error {
	if common.BusinessWork.Status().Phase != common.MaintenanceFrozen {
		return common.ErrMaintenanceBusy
	}
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return err
	}
	defer done()
	if err := CheckMainDatabaseDrained(); err != nil {
		return err
	}
	return closeDB(DB)
}

// ReopenMainDatabase deliberately does not migrate. The restored archive is
// verified before the coordinator allows normal initialization or traffic.
func ReopenMainDatabase(ctx context.Context) error {
	if common.BusinessWork.Status().Phase != common.MaintenanceFrozen {
		return common.ErrMaintenanceBusy
	}
	done, err := common.BusinessWork.BeginDatabase(ctx)
	if err != nil {
		return err
	}
	defer done()
	pool, ok := DB.ConnPool.(*maintenancePool)
	if !ok {
		return errors.New("main database maintenance gate is not installed")
	}
	if err := CheckMainDatabaseDrained(); err != nil {
		return err
	}
	logPool, err := additionalRestoreLogPool()
	if err != nil {
		return err
	}
	if logPool != nil {
		// All log sessions have drained. Discard their driver connections
		// without needing a live independent log server to reopen the gateway.
		logPool.SetMaxIdleConns(0)
		logPool.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
	}
	fresh, dbType, err := chooseDB("SQL_DSN", false)
	if err != nil {
		return err
	}
	if dbType != common.MainDatabaseType() {
		_ = closeDB(fresh)
		return errors.New("main database type changed during restoration")
	}
	sqlDB, err := fresh.DB()
	if err != nil {
		_ = closeDB(fresh)
		return err
	}
	sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
	sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
	sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))
	pool.mu.Lock()
	old := pool.sqlDB
	pool.pool, pool.sqlDB = fresh.ConnPool, sqlDB
	pool.mu.Unlock()
	return old.Close()
}
