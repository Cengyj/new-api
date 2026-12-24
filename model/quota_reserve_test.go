package model

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createReserveTestUser(t *testing.T, quota int) User {
	t.Helper()
	user := User{
		Username:    "reserve-user-" + common.GetRandomString(6),
		Password:    "unused-password-hash",
		Role:        common.RoleCommonUser,
		Status:      common.UserStatusEnabled,
		Group:       "default",
		AuthVersion: 1,
		Quota:       quota,
		AffCode:     "reserve-aff-" + common.GetRandomString(8),
	}
	require.NoError(t, DB.Create(&user).Error)
	return user
}

func createReserveTestToken(t *testing.T, remainQuota int) Token {
	t.Helper()
	token := Token{
		UserId:      1,
		Key:         "reserve-token-" + common.GetRandomString(8),
		Name:        "reserve-test",
		Status:      common.TokenStatusEnabled,
		ExpiredTime: -1,
		RemainQuota: remainQuota,
	}
	require.NoError(t, token.Insert())
	return token
}

func getUserQuotaFromDB(t *testing.T, id int) int {
	t.Helper()
	var user User
	require.NoError(t, DB.Select("quota").First(&user, id).Error)
	return user.Quota
}

func getTokenFromDB(t *testing.T, id int) Token {
	t.Helper()
	var token Token
	require.NoError(t, DB.First(&token, id).Error)
	return token
}

func resetBatchUpdateTestState(t *testing.T) {
	t.Helper()
	oldBatchEnabled := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = false
	batchFlushStores, batchFlushID = nil, ""
	for i := range BatchUpdateTypeCount {
		batchUpdateLocks[i].Lock()
		batchUpdateStores[i] = make(map[int]int)
		batchUpdateLocks[i].Unlock()
	}
	t.Cleanup(func() {
		common.BatchUpdateEnabled = oldBatchEnabled
		batchFlushStores, batchFlushID = nil, ""
		for i := range BatchUpdateTypeCount {
			batchUpdateLocks[i].Lock()
			batchUpdateStores[i] = make(map[int]int)
			batchUpdateLocks[i].Unlock()
		}
	})
}

func TestTryReserveQuotaWithoutRedis(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)

	user := createReserveTestUser(t, 100)
	reserved, err := TryReserveUserQuota(user.Id, 60)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 40, getUserQuotaFromDB(t, user.Id))

	reserved, err = TryReserveUserQuota(user.Id, 41)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 40, getUserQuotaFromDB(t, user.Id))

	token := createReserveTestToken(t, 80)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 25, false)
	require.NoError(t, err)
	assert.True(t, reserved)
	reloaded := getTokenFromDB(t, token.Id)
	assert.Equal(t, 55, reloaded.RemainQuota)
	assert.Equal(t, 25, reloaded.UsedQuota)

	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 56, false)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 55, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestRedisBatchReserveNeverFallsBackToStaleDatabaseBalance(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true

	user := createReserveTestUser(t, 10)
	reserved, err := TryReserveUserQuota(user.Id, 8)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 10, getUserQuotaFromDB(t, user.Id), "batch delta is not flushed yet")

	reserved, err = TryReserveUserQuota(user.Id, 3)
	require.NoError(t, err)
	assert.False(t, reserved, "stale DB balance must not authorize a second spend")
	cachedUser, err := GetUserCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 2, cachedUser.Quota)

	token := createReserveTestToken(t, 9)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 7, false)
	require.NoError(t, err)
	assert.True(t, reserved)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 3, false)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 9, getTokenFromDB(t, token.Id).RemainQuota)

	batchUpdate()
	assert.Equal(t, 2, getUserQuotaFromDB(t, user.Id))
	reloadedToken := getTokenFromDB(t, token.Id)
	assert.Equal(t, 2, reloadedToken.RemainQuota)
	assert.Equal(t, 7, reloadedToken.UsedQuota)
}

func TestBatchUpdateAccumulatesTwoMaximumRequestCharges(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true

	user := createReserveTestUser(t, common.MaxQuota*2+100)
	require.NoError(t, DecreaseUserQuota(user.Id, common.MaxQuota, false))
	require.NoError(t, DecreaseUserQuota(user.Id, common.MaxQuota, false))

	batchUpdate()
	assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
}

func TestBatchUpdateAccumulatorSaturatesOverflow(t *testing.T) {
	resetBatchUpdateTestState(t)

	addNewRecord(BatchUpdateTypeUserQuota, 1, math.MaxInt)
	addNewRecord(BatchUpdateTypeUserQuota, 1, 1)
	batchUpdateLocks[BatchUpdateTypeUserQuota].Lock()
	assert.Equal(t, math.MaxInt, batchUpdateStores[BatchUpdateTypeUserQuota][1])
	batchUpdateLocks[BatchUpdateTypeUserQuota].Unlock()

	batchUpdateLocks[BatchUpdateTypeUserQuota].Lock()
	batchUpdateStores[BatchUpdateTypeUserQuota] = make(map[int]int)
	batchUpdateLocks[BatchUpdateTypeUserQuota].Unlock()
	addNewRecord(BatchUpdateTypeUserQuota, 1, math.MinInt)
	addNewRecord(BatchUpdateTypeUserQuota, 1, -1)
	batchUpdateLocks[BatchUpdateTypeUserQuota].Lock()
	assert.Equal(t, math.MinInt, batchUpdateStores[BatchUpdateTypeUserQuota][1])
	batchUpdateLocks[BatchUpdateTypeUserQuota].Unlock()
}

func TestReserveFallsBackToDatabaseWhenRedisIsUnavailable(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)

	user := createReserveTestUser(t, 20)
	require.NoError(t, populateUserCache(user))
	server.Close()

	// Redis 故障时降级为数据库条件更新：服务保持可用且不会超扣。
	reserved, err := TryReserveUserQuota(user.Id, 5)
	require.NoError(t, err)
	assert.True(t, reserved)
	assert.Equal(t, 15, getUserQuotaFromDB(t, user.Id))

	reserved, err = TryReserveUserQuota(user.Id, 16)
	require.NoError(t, err)
	assert.False(t, reserved)
	assert.Equal(t, 15, getUserQuotaFromDB(t, user.Id))
}

func TestSynchronousReserveCompensatesCacheWhenPersistenceFails(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)

	user := createReserveTestUser(t, 10)
	require.NoError(t, populateUserCache(user))
	require.NoError(t, DB.Delete(&user).Error)

	reserved, err := TryReserveUserQuota(user.Id, 6)
	assert.False(t, reserved)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	cached, cacheErr := cacheGetUserBase(user.Id)
	require.NoError(t, cacheErr)
	assert.Equal(t, 10, cached.Quota)

	token := createReserveTestToken(t, 12)
	_, err = GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	require.NoError(t, DB.Delete(&token).Error)
	reserved, err = TryReserveTokenQuota(token.Id, token.Key, 7, false)
	assert.False(t, reserved)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	cachedToken, cacheErr := cacheGetTokenByKey(token.Key)
	require.NoError(t, cacheErr)
	assert.Equal(t, 12, cachedToken.RemainQuota)
	assert.Zero(t, cachedToken.UsedQuota)
}

func TestTokenCacheInitPreservesLiveQuotaAndFenceBlocksStaleSnapshot(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)

	token := createReserveTestToken(t, 100)
	loaded, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	stale := *loaded

	result, err := cacheApplyTokenQuotaDelta(token.Id, token.Key, -70)
	require.NoError(t, err)
	require.Equal(t, cacheQuotaOK, result)

	// 已存在的哈希只刷新 TTL：数据库快照不得覆盖已被原子预扣的余额。
	code, err := cacheInitToken(stale)
	require.NoError(t, err)
	assert.Equal(t, 2, code)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 30, cached.RemainQuota)

	// 变更期间：fence 删除缓存并拦截并发读者手中的过期快照。
	require.NoError(t, invalidateTokenCacheForMutation(token.Key))
	code, err = cacheInitToken(stale)
	require.NoError(t, err)
	assert.Zero(t, code, "the pre-mutation snapshot must not be published while fenced")
	_, err = cacheGetTokenByKey(token.Key)
	assert.Error(t, err)

	// fence 过期后可重新从数据库水合。
	server.FastForward(time.Duration(tokenCacheFenceSeconds+1) * time.Second)
	fresh, err := GetTokenByKey(token.Key, false)
	require.NoError(t, err)
	assert.Equal(t, 100, fresh.RemainQuota)
	cached, err = cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota)
}

func TestMaintenanceBufferedWritesDatabaseMatrix(t *testing.T) {
	for _, dialect := range []struct{ name, env string }{
		{"sqlite", ""}, {"mysql", "TEST_BACKUP_MYSQL_DSN"}, {"postgres", "TEST_BACKUP_POSTGRES_DSN"},
	} {
		t.Run(dialect.name, func(t *testing.T) {
			dsn := os.Getenv(dialect.env)
			if dialect.env != "" && dsn == "" {
				t.Skip("isolated backup test DSN is not configured")
			}
			t.Setenv("SQL_DSN", dsn)
			t.Setenv("LOG_SQL_DSN", "")
			oldDB, oldLogDB := DB, LOG_DB
			oldPath, oldGate, oldMaster := common.SQLitePath, common.BusinessWork, common.IsMasterNode
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			common.SQLitePath, common.BusinessWork, common.IsMasterNode = filepath.Join(t.TempDir(), "maintenance.db"), common.NewWorkGate(), false
			t.Cleanup(func() {
				DB, LOG_DB = oldDB, oldLogDB
				common.SQLitePath, common.BusinessWork, common.IsMasterNode = oldPath, oldGate, oldMaster
				common.SetDatabaseTypes(oldMain, oldLog)
				initCol()
			})
			resetBatchUpdateTestState(t)
			CacheQuotaData, quotaDataFlushPending, quotaDataFlushID = make(map[string]*QuotaData), nil, ""
			t.Cleanup(func() { CacheQuotaData, quotaDataFlushPending, quotaDataFlushID = make(map[string]*QuotaData), nil, "" })
			require.NoError(t, InitDB())
			// Reopening drains separate log connections. Keep the suite's
			// in-memory SQLite database outside this test's restore scope.
			LOG_DB = DB
			db := DB
			t.Cleanup(func() {
				_ = common.BusinessWork.Resume(common.BusinessWork.Status().Epoch)
				require.NoError(t, closeDB(db))
			})
			tables := []any{&User{}, &QuotaData{}, &BufferedWriteReceipt{}}
			require.NoError(t, db.Migrator().DropTable(tables...))
			// Representative released tables and data predate the receipt migration.
			require.NoError(t, db.AutoMigrate(&User{}, &QuotaData{}))
			user := User{Username: "restore-buffer", Password: "unused", Quota: 100, AffCode: "restore-buffer"}
			require.NoError(t, db.Create(&user).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(tables...))
			}
			var version string
			query := "SELECT version()"
			if dialect.name == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("maintenance matrix server %s", version)

			apply := func(tx *gorm.DB) error {
				return tx.Model(&User{}).Where("id = ?", user.Id).Update("request_count", gorm.Expr("request_count + 1")).Error
			}
			require.NoError(t, CommitBufferedWrites(context.Background(), "same-logical-flush", apply))
			require.NoError(t, CommitBufferedWrites(context.Background(), "same-logical-flush", apply))
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 1, user.RequestCount)
			require.NoError(t, db.Model(&User{}).Where("id = ?", user.Id).Update("request_count", 0).Error)

			oldRedis := common.RedisEnabled
			common.RedisEnabled, common.BatchUpdateEnabled = false, true
			t.Cleanup(func() { common.RedisEnabled = oldRedis })
			addNewRecord(BatchUpdateTypeUserQuota, user.Id, -10)
			addNewRecord(BatchUpdateTypeUsedQuota, user.Id, 10)
			addNewRecord(BatchUpdateTypeRequestCount, user.Id, 1)
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			require.Error(t, FlushBatchUpdates(canceled))
			require.NotEmpty(t, batchFlushID)
			balance, err := GetSettledUserQuota(user.Id)
			require.NoError(t, err)
			assert.Equal(t, 90, balance, "a retained uncommitted batch counts toward the reminder balance")
			// Simulate an acknowledged-on-server commit whose response was lost.
			require.NoError(t, CommitBufferedWrites(context.Background(), batchFlushID, func(tx *gorm.DB) error {
				return tx.Model(&User{}).Where("id = ?", user.Id).Updates(map[string]any{"quota": 90, "used_quota": 10, "request_count": 1}).Error
			}))
			addNewRecord(BatchUpdateTypeUserQuota, user.Id, -7)
			addNewRecord(BatchUpdateTypeUsedQuota, user.Id, 7)
			addNewRecord(BatchUpdateTypeRequestCount, user.Id, 1)
			balance, err = GetSettledUserQuota(user.Id)
			require.NoError(t, err)
			assert.Equal(t, 83, balance, "only the new pending batch counts after the previous one committed")
			// Force the flush between reading the SQL balance and reading the
			// pending delta, without relying on goroutine timing.
			flushed := false
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("flush_after_balance_read", func(tx *gorm.DB) {
				if !flushed && tx.Statement.Table == "users" {
					flushed = true
					tx.AddError(FlushBatchUpdates(context.Background()))
				}
			}))
			balance, err = GetSettledUserQuota(user.Id)
			require.NoError(t, db.Callback().Query().Remove("flush_after_balance_read"))
			require.NoError(t, err)
			assert.Equal(t, 83, balance, "a flush during the read must not lose the pending deduction")
			require.NoError(t, db.First(&user, user.Id).Error)
			assert.Equal(t, 83, user.Quota)
			assert.Equal(t, 17, user.UsedQuota)
			assert.Equal(t, 2, user.RequestCount)

			params := QuotaDataLogParams{UserID: user.Id, Username: user.Username, ModelName: "restore-model", CreatedAt: 3600, Quota: 11, TokenUsed: 3}
			LogQuotaData(params)
			require.Error(t, FlushQuotaDataCache(canceled))
			LogQuotaData(params)
			require.NoError(t, FlushQuotaDataCache(context.Background()))
			var data QuotaData
			require.NoError(t, db.First(&data).Error)
			assert.Equal(t, 2, data.Count)
			assert.Equal(t, 22, data.Quota)
			assert.Equal(t, 6, data.TokenUsed)

			retainedHandle := db.Session(&gorm.Session{})
			transaction := db.Begin()
			require.NoError(t, transaction.Error)
			require.NoError(t, common.BusinessWork.Pause(1))
			require.ErrorIs(t, common.BusinessWork.Freeze(1), common.ErrMaintenanceBusy)
			require.NoError(t, transaction.Rollback().Error)
			require.NoError(t, common.BusinessWork.Drain(context.Background(), 1))
			require.NoError(t, common.BusinessWork.Freeze(1))
			assert.ErrorIs(t, db.Model(&User{}).Where("id = ?", user.Id).Update("quota", 0).Error, common.ErrMaintenanceInProgress)
			maintenance := common.MaintenanceContext(context.Background())
			require.NoError(t, db.WithContext(maintenance).Model(&User{}).Where("id = ?", user.Id).Update("quota", 81).Error)
			require.NoError(t, ReopenMainDatabase(maintenance))
			require.Same(t, db, DB)
			require.NoError(t, common.BusinessWork.Resume(1))
			require.NoError(t, retainedHandle.First(&user, user.Id).Error)
			assert.Equal(t, 81, user.Quota)
			require.NoError(t, db.Model(&User{}).Where("id = ?", user.Id).Update("quota", 82).Error)
		})
	}
}
