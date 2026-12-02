package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// quotaDeltaResultHook waits for the real asynchronous cache writes without
// sleeps, so cleanup cannot race an IncreaseUserQuota/DecreaseUserQuota worker.
type quotaDeltaResultHook struct {
	key     string
	results chan<- error
}

func (quotaDeltaResultHook) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (hook quotaDeltaResultHook) AfterProcess(_ context.Context, cmd redis.Cmder) error {
	args := cmd.Args()
	if cmd.Name() == "eval" && len(args) >= 4 && args[1] == userQuotaDeltaScript && args[3] == hook.key {
		hook.results <- cmd.Err()
	}
	return nil
}

func (quotaDeltaResultHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (quotaDeltaResultHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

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
	for i := range BatchUpdateTypeCount {
		batchUpdateLocks[i].Lock()
		batchUpdateStores[i] = make(map[int]int)
		batchUpdateLocks[i].Unlock()
	}
	t.Cleanup(func() {
		common.BatchUpdateEnabled = oldBatchEnabled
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

func TestWalletQuotaRunGuardAcrossDatabases(t *testing.T) {
	address := os.Getenv("NEW_API_REFERRAL_REDIS_ADDR")
	if address == "" {
		t.Skip("set NEW_API_REFERRAL_REDIS_ADDR to a disposable isolated Redis instance")
	}
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, _ := newReferralIntegrationDatabase(t, dialect)
			previousDB, previousDialect := DB, common.MainDatabaseType()
			previousClient, previousEnabled := common.RDB, common.RedisEnabled
			DB = db
			common.SetMainDatabaseType(common.DatabaseType(dialect))
			client := redis.NewClient(&redis.Options{Addr: address, DB: 13, MaxRetries: -1})
			require.NoError(t, client.Ping(t.Context()).Err())
			common.RDB, common.RedisEnabled = client, true
			t.Cleanup(func() {
				DB = previousDB
				common.SetMainDatabaseType(previousDialect)
				common.RDB, common.RedisEnabled = previousClient, previousEnabled
				assert.NoError(t, client.Close())
			})
			require.NoError(t, db.AutoMigrate(&User{}))
			var version string
			versionQuery := "SELECT version()"
			if dialect == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			server, err := client.Info(t.Context(), "server").Result()
			require.NoError(t, err)
			_, redisVersion, ok := strings.Cut(server, "redis_version:")
			require.True(t, ok)
			redisVersion, _, _ = strings.Cut(redisVersion, "\r\n")
			t.Logf("database=%s %s Redis=%s DB=13", dialect, version, redisVersion)

			for _, batched := range []bool{false, true} {
				t.Run(fmt.Sprintf("batch=%t", batched), func(t *testing.T) {
					resetBatchUpdateTestState(t)
					common.BatchUpdateEnabled = batched
					for _, state := range []string{"current_run", "cache_miss", "restored_run", "missing_run", "info_denied", "eval_denied", "restore_during_hydration"} {
						t.Run(state, func(t *testing.T) {
							user := createReserveTestUser(t, 100)
							keys := []string{getUserCacheKey(user.Id), getUserAuthFenceKey(user.Id), getUserAuthVersionKey(user.Id), getWalletCacheFillKey(user.Id)}
							for _, key := range keys {
								exists, err := client.Exists(t.Context(), key).Result()
								require.NoError(t, err)
								require.Zero(t, exists, "the fixture must not replace another test's key")
							}
							t.Cleanup(func() {
								common.RDB = client
								assert.NoError(t, client.Del(context.Background(), keys...).Err())
							})
							_, err := GetUserCache(user.Id)
							require.NoError(t, err)
							saved, err := client.HGetAll(t.Context(), keys[0]).Result()
							require.NoError(t, err)
							reserved, err := TryReserveUserQuota(user.Id, 50)
							require.NoError(t, err)
							require.True(t, reserved)
							if batched {
								batchUpdate()
							}
							require.Equal(t, 50, getUserQuotaFromDB(t, user.Id))

							amount := 30
							wantErr := ErrWalletCacheRecoveryRequired
							switch state {
							case "cache_miss":
								require.NoError(t, client.Del(t.Context(), keys[0]).Err())
							case "restored_run", "missing_run":
								// A restored complete hash can carry more than the current SQL
								// balance, even after this request already passed a guarded read.
								saved["WalletRedisRunID"] = strings.Repeat("0", 40)
								require.NoError(t, client.HSet(t.Context(), keys[0], saved).Err())
								if state == "missing_run" {
									require.NoError(t, client.HDel(t.Context(), keys[0], "WalletRedisRunID").Err())
								}
								amount = 80
							case "info_denied", "eval_denied":
								username, password := "wallet_reserve_"+common.GetUUID(), common.GetUUID()
								denied, _, _ := strings.Cut(state, "_")
								acl := []any{"ACL", "SETUSER", username, "on", ">" + password, "+@all", "-" + denied}
								for _, key := range keys {
									acl = append(acl, "~"+key)
								}
								require.NoError(t, client.Do(t.Context(), acl...).Err())
								restricted := redis.NewClient(&redis.Options{Addr: address, DB: 13, Username: username, Password: password, MaxRetries: -1})
								common.RDB = restricted
								t.Cleanup(func() {
									assert.NoError(t, restricted.Close())
									assert.NoError(t, client.Do(context.Background(), "ACL", "DELUSER", username).Err())
								})
								wantErr = ErrWalletCacheValidationUnavailable
							case "restore_during_hydration":
								require.NoError(t, client.Del(t.Context(), keys[0]).Err())
								saved["WalletRedisRunID"] = strings.Repeat("0", 40)
								const callback = "test:restore-wallet-cache-during-hydration"
								require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
									if tx.Statement.Table == "users" {
										tx.AddError(client.HSet(t.Context(), keys[0], saved).Err())
									}
								}))
								t.Cleanup(func() { assert.NoError(t, db.Callback().Query().Remove(callback)) })
							}
							before, err := client.HGetAll(t.Context(), keys[0]).Result()
							require.NoError(t, err)
							reserved, err = TryReserveUserQuota(user.Id, amount)
							if state == "current_run" || state == "cache_miss" {
								require.NoError(t, err)
								assert.True(t, reserved)
								if batched {
									batchUpdate()
								}
								assert.Equal(t, 20, getUserQuotaFromDB(t, user.Id))
								assert.Equal(t, "20", client.HGet(t.Context(), keys[0], "Quota").Val())
								reserved, err = TryReserveUserQuota(user.Id, 21)
								require.NoError(t, err)
								assert.False(t, reserved)
								return
							}
							assert.ErrorIs(t, err, wantErr)
							assert.False(t, reserved)
							if state == "restore_during_hydration" {
								before = saved
							}
							// Settlement/refund and failed-persistence compensation share
							// this delta path; neither sign may mutate an untrusted balance.
							for _, delta := range []int64{-10, 10} {
								result, err := cacheApplyUserQuotaDelta(user.Id, delta)
								assert.ErrorIs(t, err, wantErr)
								assert.Equal(t, cacheQuotaMiss, result)
							}
							after, err := client.HGetAll(t.Context(), keys[0]).Result()
							require.NoError(t, err)
							assert.Equal(t, before, after, "rejection must leave the complete wallet hash untouched")
							if batched {
								batchUpdate()
							}
							assert.Equal(t, 50, getUserQuotaFromDB(t, user.Id), "rejection must neither persist nor enqueue a debit")
							if state == "restored_run" {
								// An already committed adjustment must still report success;
								// treating its asynchronous cache rejection as retryable would
								// credit/debit SQL twice. The stale hash stays unusable.
								results := make(chan error, 2)
								client.AddHook(quotaDeltaResultHook{key: keys[0], results: results})
								require.NoError(t, IncreaseUserQuota(user.Id, 10, false))
								require.NoError(t, DecreaseUserQuota(user.Id, 5, false))
								for range 2 {
									select {
									case deltaErr := <-results:
										assert.ErrorContains(t, deltaErr, "WALLET_CACHE_RECOVERY_REQUIRED")
									case <-time.After(5 * time.Second):
										t.Fatal("asynchronous wallet cache delta did not complete")
									}
								}
								if batched {
									batchUpdate()
								}
								assert.Equal(t, 55, getUserQuotaFromDB(t, user.Id))
								after, err = client.HGetAll(t.Context(), keys[0]).Result()
								require.NoError(t, err)
								assert.Equal(t, before, after)
							}
						})
					}
				})
			}

			t.Run("compensation_after_restore", func(t *testing.T) {
				resetBatchUpdateTestState(t)
				user := createReserveTestUser(t, 100)
				keys := []string{getUserCacheKey(user.Id), getUserAuthFenceKey(user.Id), getUserAuthVersionKey(user.Id), getWalletCacheFillKey(user.Id)}
				for _, key := range keys {
					exists, err := client.Exists(t.Context(), key).Result()
					require.NoError(t, err)
					require.Zero(t, exists)
				}
				t.Cleanup(func() { assert.NoError(t, client.Del(context.Background(), keys...).Err()) })
				_, err := GetUserCache(user.Id)
				require.NoError(t, err)
				saved, err := client.HGetAll(t.Context(), keys[0]).Result()
				require.NoError(t, err)
				saved["WalletRedisRunID"] = strings.Repeat("0", 40)
				persistErr := errors.New("test wallet persistence rejected")
				const callback = "test:restore-wallet-cache-before-failed-persistence"
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "users" {
						tx.AddError(client.HSet(t.Context(), keys[0], saved).Err())
						tx.AddError(persistErr)
					}
				}))
				t.Cleanup(func() { assert.NoError(t, db.Callback().Update().Remove(callback)) })
				reserved, err := TryReserveUserQuota(user.Id, 30)
				assert.ErrorIs(t, err, persistErr)
				assert.False(t, reserved)
				after, err := client.HGetAll(t.Context(), keys[0]).Result()
				require.NoError(t, err)
				assert.Equal(t, saved, after, "compensation cannot credit a restored snapshot")
				assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
			})
		})
	}
}
