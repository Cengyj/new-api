package common

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkGateDrainsChildrenAndRejectsNewWork(t *testing.T) {
	gate := NewWorkGate()
	ctx, finish, err := gate.Begin(context.Background())
	require.NoError(t, err)
	require.NoError(t, gate.Pause(1))
	_, _, err = gate.Begin(context.Background())
	require.ErrorIs(t, err, ErrMaintenanceInProgress)
	_, finishChild, err := gate.Begin(ctx)
	require.NoError(t, err)
	finish()
	assert.ErrorIs(t, gate.Freeze(1), ErrMaintenanceBusy)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, gate.Drain(canceled, 1), context.Canceled)
	finishChild()
	finishChild()
	require.NoError(t, gate.Drain(context.Background(), 1))
	require.NoError(t, gate.Freeze(1))
	_, err = gate.BeginDatabase(context.Background())
	assert.ErrorIs(t, err, ErrMaintenanceInProgress)
	maintenance, err := gate.MaintenanceContext(context.Background(), 1)
	require.NoError(t, err)
	finishSQL, err := gate.BeginDatabase(maintenance)
	require.NoError(t, err)
	finishSQL()
	require.NoError(t, gate.Resume(1))
	_, _, err = gate.Begin(ctx)
	assert.ErrorIs(t, err, ErrMaintenanceInProgress)
}

func TestRedisRestoreNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	address := os.Getenv("TEST_BACKUP_REDIS_ADDR")
	if address == "" {
		address = miniredis.RunT(t).Addr()
	}
	raw := redis.NewClient(&redis.Options{Addr: address, DB: 15})
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	previousClient, previousEnabled, previousNamespace := RDB, RedisEnabled, RedisNamespace()
	RDB, RedisEnabled = redis.NewClient(&redis.Options{Addr: address, DB: 15}), true
	RDB.AddHook(redisNamespaceHook{})
	t.Cleanup(func() {
		require.NoError(t, RDB.Close())
		RDB, RedisEnabled = previousClient, previousEnabled
		require.NoError(t, ConfigureRedisNamespace(strings.TrimPrefix(previousNamespace, "new-api:deployment:")))
	})
	key := "restore-isolation-" + GetUUID()
	require.NoError(t, raw.Set(ctx, key, "another-application", time.Minute).Err())
	t.Cleanup(func() { raw.Del(ctx, key) })
	require.NoError(t, ConfigureRedisNamespace(""))
	assert.Equal(t, "another-application", RDB.Get(ctx, key).Val(), "normal startup preserves the existing cache domain")
	require.NoError(t, ConfigureRedisNamespace("restoration-a-"+GetUUID()))
	firstPrefix := RedisNamespace()
	require.NoError(t, RDB.Set(ctx, key, "first-generation", time.Minute).Err())
	assert.Equal(t, "another-application", raw.Get(ctx, key).Val())
	assert.Equal(t, "first-generation", raw.Get(ctx, firstPrefix+key).Val())
	connection := RedisConnection(ctx)
	value, err := connection.Eval(ctx, "return redis.call('GET', KEYS[1])", []string{key}).Text()
	require.NoError(t, err)
	assert.Equal(t, "first-generation", value)
	require.NoError(t, connection.Close())
	pipe := RDB.TxPipeline()
	pipe.Set(ctx, key+"-pipeline", "transaction", time.Minute)
	pipe.Get(ctx, key)
	_, err = pipe.Exec(ctx)
	require.NoError(t, err)
	keys, _, err := RDB.Scan(ctx, 0, "*", 100).Result()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{key, key + "-pipeline"}, keys)
	require.Error(t, RDB.FlushDB(ctx).Err(), "an application client must not erase shared Redis")
	require.NoError(t, ConfigureRedisNamespace("restoration-b-"+GetUUID()))
	assert.ErrorIs(t, RDB.Get(ctx, key).Err(), redis.Nil)
	require.NoError(t, RDB.Set(ctx, key, "rollback-generation", time.Minute).Err())
	require.NoError(t, ClearRedisDeploymentCaches(ctx))
	assert.ErrorIs(t, RDB.Get(ctx, key).Err(), redis.Nil)
	assert.Equal(t, "first-generation", raw.Get(ctx, firstPrefix+key).Val())
	assert.Equal(t, "another-application", raw.Get(ctx, key).Val())
	require.NoError(t, raw.Del(ctx, firstPrefix+key, firstPrefix+key+"-pipeline").Err())
}

func TestWorkGateRejectsStaleResumeAndMaintenanceAccess(t *testing.T) {
	gate := NewWorkGate()
	require.NoError(t, gate.HoldOnStartup(8))
	old, err := gate.MaintenanceContext(context.Background(), 8)
	require.NoError(t, err)
	require.NoError(t, gate.Resume(8))
	require.NoError(t, gate.Pause(9))
	require.NoError(t, gate.Freeze(9))
	assert.ErrorIs(t, gate.Resume(8), ErrMaintenanceEpoch)
	_, err = gate.BeginDatabase(old)
	assert.ErrorIs(t, err, ErrMaintenanceInProgress)
	assert.Equal(t, MaintenanceFrozen, gate.Status().Phase)
}

func TestWorkGateWaitsForDatabaseOperationAndContinuation(t *testing.T) {
	gate := NewWorkGate()
	doneSQL, err := gate.BeginDatabase(context.Background())
	require.NoError(t, err)
	_, finish, err := gate.Begin(context.Background())
	require.NoError(t, err)
	require.NoError(t, gate.Pause(1))
	doneChild, err := gate.BeginContinuation()
	require.NoError(t, err)
	finish()
	doneChild()
	assert.ErrorIs(t, gate.Freeze(1), ErrMaintenanceBusy)
	doneSQL()
	require.NoError(t, gate.Drain(context.Background(), 1))
	_, err = gate.BeginContinuation()
	assert.ErrorIs(t, err, ErrMaintenanceInProgress)
	require.NoError(t, gate.Freeze(1))
}
