package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/shopspring/decimal"
)

const quotaReminderMarkTTL = 30 * 24 * time.Hour

// quotaReminderMarks stores per-user low-balance reminder marks when Redis is
// disabled.
var quotaReminderMarks sync.Map

func quotaReminderKey(userId int) string {
	return fmt.Sprintf("quota_reminded:%d", userId)
}

// GetSettledUserQuota returns the wallet balance for low-quota reminders.
// A live Redis balance already includes pending writes. When it expires, a
// reminder must neither ignore those writes nor repopulate Redis from stale SQL.
func GetSettledUserQuota(userId int) (int, error) {
	if !common.BatchUpdateEnabled {
		return GetUserQuota(userId, false)
	}
	balance, _, err := batchedWalletReminderBalance(userId)
	return balance, err
}

// batchedWalletReminderBalance also reads the user's threshold settings when
// Redis is enabled, so a second lookup cannot hydrate a missing balance.
func batchedWalletReminderBalance(userId int) (int, string, error) {
	if common.RedisEnabled {
		cached, err := cacheGetUserBase(userId)
		if err == nil {
			return cached.Quota, cached.Setting, nil
		}
		// Rely on the guarded read itself to distinguish a missing key from
		// an invalid hash, even if the key changes before another command.
		if !errors.Is(err, errUserCacheMissing) {
			return 0, "", err
		}
	}
	columns := "quota"
	if common.RedisEnabled {
		columns += ", auth_version, setting"
	}
	for {
		batchFlushMu.Lock()
		revision, flushID := batchFlushRevision, batchFlushID
		var retained int
		if batchFlushStores != nil {
			retained = batchFlushStores[BatchUpdateTypeUserQuota][userId]
		}
		batchFlushMu.Unlock()

		var balance struct {
			Quota        int
			Setting      string
			AuthVersion  int64
			FlushApplied bool
		}
		query := DB.Model(&User{}).Where("id = ?", userId)
		if retained == 0 {
			query = query.Select(columns)
		} else {
			// A lost commit response leaves the batch in memory. Read the receipt
			// and balance in one snapshot so committed deltas are never counted twice.
			receipt := DB.Model(&BufferedWriteReceipt{}).Select("1").Where("id = ?", flushID)
			query = query.Select(columns+", EXISTS (?) AS flush_applied", receipt)
		}
		if err := query.Take(&balance).Error; err != nil {
			return 0, "", err
		}
		if common.RedisEnabled {
			floor, err := getUserAuthVersionFloor(context.Background(), common.RDB, userId)
			if err != nil {
				return 0, "", err
			}
			if floor > balance.AuthVersion {
				return 0, "", ErrUserAuthCachePending
			}
		}
		pending := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, userId)
		// Retry if a flush could have moved a pending delta into SQL during
		// the read. Never hold the flush lock while querying the database.
		batchFlushMu.Lock()
		changed := batchFlushRevision != revision
		batchFlushMu.Unlock()
		if changed {
			continue
		}
		total := decimal.NewFromInt(int64(balance.Quota)).Add(decimal.NewFromInt(int64(pending)))
		if !balance.FlushApplied && retained != 0 {
			total = total.Add(decimal.NewFromInt(int64(retained)))
		}
		quota, err := common.WalletQuotaFromDecimalStrict(total)
		return quota, balance.Setting, err
	}
}

// ClaimWalletQuotaReminder updates the low-balance reminder latch for userId.
// While below is true, only the first call of a drop returns true; calls with
// below false clear the latch so the next drop reminds again. With Redis, all
// nodes share the latch.
func ClaimWalletQuotaReminder(userId int, below bool) (bool, error) {
	if !below {
		return false, ClearWalletQuotaReminder(userId)
	}
	if !common.RedisEnabled {
		_, reminded := quotaReminderMarks.LoadOrStore(userId, struct{}{})
		return !reminded, nil
	}
	return common.RDB.SetNX(context.Background(), quotaReminderKey(userId), 1, quotaReminderMarkTTL).Result()
}

// ClearWalletQuotaReminder clears the low-balance reminder latch for userId.
func ClearWalletQuotaReminder(userId int) error {
	if !common.RedisEnabled {
		quotaReminderMarks.Delete(userId)
		return nil
	}
	return common.RDB.Del(context.Background(), quotaReminderKey(userId)).Err()
}

// ClearWalletQuotaRemindersAfterRestore forgets marks for the previous database.
// Redis keys already belong to the previous deployment generation.
func ClearWalletQuotaRemindersAfterRestore() {
	quotaReminderMarks.Clear()
}

// rearmWalletQuotaReminderIfRecovered clears a user's reminder latch after a
// credit lifts the wallet balance back to or above the reminder threshold.
// Credits that keep the balance below the threshold leave the latch in place.
func rearmWalletQuotaReminderIfRecovered(userId int) {
	if userId <= 0 {
		return
	}
	if !common.RedisEnabled {
		if _, marked := quotaReminderMarks.Load(userId); !marked {
			return
		}
	} else {
		exists, err := common.RDB.Exists(context.Background(), quotaReminderKey(userId)).Result()
		if err != nil || exists == 0 {
			return
		}
	}
	var balance int
	var threshold float64
	if common.RedisEnabled && common.BatchUpdateEnabled {
		quota, rawSetting, err := batchedWalletReminderBalance(userId)
		if err != nil {
			return
		}
		balance = quota
		threshold = (&UserBase{Setting: rawSetting}).GetSetting().QuotaWarningThreshold
	} else {
		quota, err := GetSettledUserQuota(userId)
		if err != nil {
			return
		}
		balance = quota
		if setting, settingErr := GetUserSetting(userId, false); settingErr == nil {
			threshold = setting.QuotaWarningThreshold
		}
	}
	if threshold == 0 {
		common.OptionMapRWMutex.RLock()
		threshold = float64(common.QuotaRemindThreshold)
		common.OptionMapRWMutex.RUnlock()
	}
	if float64(balance) >= threshold {
		if err := ClearWalletQuotaReminder(userId); err != nil {
			common.SysLog(common.LogText("failed to clear the quota reminder mark of user %d: %s", userId, err.Error()))
		}
	}
}
