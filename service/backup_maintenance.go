package service

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/oauth"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	"github.com/QuantumNous/new-api/service/authz"
	"gorm.io/gorm"
)

func (lifecycle *DatabaseRestoreLifecycle) freezeLocal(ctx context.Context, command backupNodeCommand) error {
	lifecycle.mu.Lock()
	next := lifecycle.local
	next.Epoch, next.OperationID = command.Epoch, command.OperationID
	next.Revision = command.Revision
	next.Phase, next.Error = "draining", ""
	started := lifecycle.started
	err := lifecycle.commitLocalLocked(next)
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := common.BusinessWork.Pause(command.Epoch); err != nil {
		return err
	}
	if err := common.BusinessWork.Drain(ctx, command.Epoch); err != nil {
		return err
	}
	maintenance := common.MaintenanceContext(ctx)
	if started {
		if err := model.FlushBatchUpdates(maintenance); err != nil {
			return err
		}
		if err := model.FlushQuotaDataCache(maintenance); err != nil {
			return err
		}
		if err := perfmetrics.FlushForMaintenance(maintenance); err != nil {
			return err
		}
	}
	if err := common.BusinessWork.Freeze(command.Epoch); err != nil {
		return err
	}
	if model.DB != nil {
		if err := model.CheckMainDatabaseDrained(); err != nil {
			return err
		}
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	next = lifecycle.local
	next.Phase = "frozen"
	return lifecycle.commitLocalLocked(next)
}

func (lifecycle *DatabaseRestoreLifecycle) reloadLocal(ctx context.Context, command backupNodeCommand) error {
	lifecycle.mu.Lock()
	next := lifecycle.local
	next.Phase, next.Error, next.RedisNamespace = "frozen", "", command.RedisNamespace
	next.Revision = command.Revision
	err := lifecycle.commitLocalLocked(next)
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := common.ConfigureRedisNamespace(command.RedisNamespace); err != nil {
		return err
	}
	maintenance := common.MaintenanceContext(ctx)
	if model.DB != nil {
		if err := model.ReopenMainDatabase(maintenance); err != nil {
			return err
		}
		// A restored session/challenge must not revive a logout, revocation or
		// consumed sensitive-operation proof from after the snapshot.
		if err := model.DB.WithContext(maintenance).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("1 = 1").Delete(&model.UserSession{}).Error; err != nil {
				return err
			}
			if err := tx.Where("1 = 1").Delete(&model.AuthFlow{}).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.SystemTask{}).Where("status IN ?", []model.SystemTaskStatus{model.SystemTaskStatusPending, model.SystemTaskStatusRunning}).Updates(map[string]any{
				"status": model.SystemTaskStatusFailed, "active_key": nil, "error": "cancelled after database restoration", "updated_at": common.GetTimestamp(),
			}).Error; err != nil {
				return err
			}
			return tx.Where("1 = 1").Delete(&model.SystemTaskLock{}).Error
		}); err != nil {
			return err
		}
	}
	lifecycle.mu.Lock()
	started := lifecycle.started
	lifecycle.mu.Unlock()
	if started {
		if err := clearDatabaseRestoreCaches(maintenance); err != nil {
			return err
		}
		if err := model.ReloadOptionsAfterRestore(maintenance); err != nil {
			return err
		}
		if common.PasswordLoginEncryptionEnabled {
			if err := model.InitPasswordEncryptionContext(maintenance); err != nil {
				return err
			}
		}
		if err := model.ReloadChannelCache(maintenance); err != nil {
			return err
		}
		if err := authz.ReloadPolicyAfterRestore(maintenance); err != nil {
			return err
		}
		if err := oauth.LoadCustomProvidersContext(maintenance); err != nil {
			return err
		}
		if lifecycle.ReloadPlugins != nil {
			if err := lifecycle.ReloadPlugins(maintenance); err != nil {
				return err
			}
		}
		if err := resetNodeSyncAfterRestore(maintenance); err != nil {
			return err
		}
		wsmanager.RestartSubscriber(context.Background())
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	next = lifecycle.local
	next.Phase, next.Error = "reloaded", ""
	next.Revision = command.Revision
	return lifecycle.commitLocalLocked(next)
}

func (lifecycle *DatabaseRestoreLifecycle) closeLocalDatabase(ctx context.Context, command backupNodeCommand) error {
	gate := common.BusinessWork.Status()
	if gate.Phase != common.MaintenanceFrozen || gate.Epoch != command.Epoch {
		return common.ErrMaintenanceEpoch
	}
	if !lifecycle.IsExecutor() && model.DB != nil {
		if err := model.CheckMainDatabaseDrained(); err != nil {
			return err
		}
		if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			if err := model.CloseMainDatabaseForRestore(common.MaintenanceContext(ctx)); err != nil {
				return err
			}
		}
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	next := lifecycle.local
	next.Phase, next.Error, next.Revision = "closed", "", command.Revision
	// A peer that missed a failed reload may still have the prior namespace.
	// It stays frozen until the subsequent reload installs a fresh generation.
	next.RedisNamespace = command.RedisNamespace
	return lifecycle.commitLocalLocked(next)
}

func (lifecycle *DatabaseRestoreLifecycle) resumeLocal(command backupNodeCommand) error {
	lifecycle.mu.Lock()
	// A participant may have closed SQLite just before persisting "closed"
	// failed. An abort must reopen it even if the last durable ACK is frozen.
	if !lifecycle.IsExecutor() && (lifecycle.local.Phase == "closed" || lifecycle.local.Phase == "frozen") && model.DB != nil && common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		lifecycle.mu.Unlock()
		if err := model.ReopenMainDatabase(common.MaintenanceContext(context.Background())); err != nil {
			return err
		}
		lifecycle.mu.Lock()
	}
	if lifecycle.local.acknowledged(command, "open") && common.BusinessWork.Status().Phase == common.MaintenanceOpen {
		lifecycle.mu.Unlock()
		return nil
	}
	if lifecycle.local.Phase != "open" && (lifecycle.local.Epoch != command.Epoch || lifecycle.local.OperationID != command.OperationID) {
		lifecycle.mu.Unlock()
		return common.ErrMaintenanceEpoch
	}
	if lifecycle.started && lifecycle.local.RedisNamespace != command.RedisNamespace {
		lifecycle.mu.Unlock()
		return common.ErrMaintenanceEpoch
	}
	if err := common.ConfigureRedisNamespace(command.RedisNamespace); err != nil {
		lifecycle.mu.Unlock()
		return err
	}
	next := lifecycle.local
	next.Phase, next.Error, next.RedisNamespace = "open", "", command.RedisNamespace
	next.Epoch, next.Revision, next.OperationID = command.Epoch, command.Revision, command.OperationID
	err := lifecycle.commitLocalLocked(next)
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if common.BusinessWork.Status().Phase == common.MaintenanceOpen {
		return nil
	}
	return common.BusinessWork.Resume(command.Epoch)
}

func clearDatabaseRestoreCaches(ctx context.Context) error {
	// The coordinator has already switched every cache command to a new
	// durable deployment generation. Unscoped legacy keys remain untouched.
	if err := model.PurgeSubscriptionPlanCache(); err != nil {
		return err
	}
	if err := getChannelAffinityCache().Purge(); err != nil {
		return err
	}
	if err := getChannelAffinityUsageCacheStatsCache().Purge(); err != nil {
		return err
	}
	common.ClearVerificationCodesAfterRestore()
	model.ClearWalletQuotaRemindersAfterRestore()
	perfmetrics.ResetAfterRestore()
	model.InvalidatePricingCache()
	ResetProxyClientCache()
	scheduledPlugins.mu.Lock()
	scheduledPlugins.entries = nil
	scheduledPlugins.mu.Unlock()
	return nil
}

func resetNodeSyncAfterRestore(ctx context.Context) error {
	var rows []struct {
		Type string
		ID   int64
	}
	if err := model.DB.WithContext(ctx).Model(&model.SystemTask{}).Select("type, MAX(id) AS id").Group("type").Scan(&rows).Error; err != nil {
		return err
	}
	revisions := make(map[string]int64)
	for _, row := range rows {
		if topic, ok := model.SyncTaskTopic(row.Type); ok {
			revisions[topic] = row.ID
		}
	}
	nodeSync.mu.Lock()
	defer nodeSync.mu.Unlock()
	nodeSync.states = make(map[string]NodeSyncTopicState)
	for topic := range nodeSync.reloads {
		nodeSync.states[topic] = NodeSyncTopicState{Revision: revisions[topic], AppliedAt: time.Now().Unix()}
	}
	return nil
}

// VerifyRegisteredDatabaseNodes fails closed for an old or unconfigured gateway
// still recorded by the application's own instance registry.
func (lifecycle *DatabaseRestoreLifecycle) VerifyRegisteredDatabaseNodes(ctx context.Context) error {
	var instances []model.SystemInstance
	if err := model.DB.WithContext(ctx).Find(&instances).Error; err != nil {
		return err
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	for _, instance := range instances {
		if _, retired := lifecycle.cluster.RetiredGateways[instance.NodeName]; retired {
			continue
		}
		if instance.NodeName == common.NodeName {
			continue
		}
		known := false
		for _, member := range lifecycle.cluster.Members {
			if member.GatewayNode == instance.NodeName {
				known = true
				break
			}
		}
		if !known {
			return common.NewMessage("Gateway node {{node}} is not enrolled in restoration coordination. Enroll it, or stop and isolate it before retiring it on the stopped executor with backup retire-node --gateway-node {{node}} --confirm-stopped", map[string]any{"node": instance.NodeName})
		}
	}
	return nil
}
