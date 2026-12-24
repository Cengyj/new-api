package model

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	BatchUpdateTypeUserQuota = iota
	BatchUpdateTypeTokenQuota
	BatchUpdateTypeUsedQuota
	BatchUpdateTypeChannelUsedQuota
	BatchUpdateTypeRequestCount
	BatchUpdateTypeCount // if you add a new type, you need to add a new map and a new lock
)

var batchUpdateStores []map[int]int
var batchUpdateLocks []sync.Mutex
var batchFlushMu sync.Mutex
var batchFlushRevision uint64
var batchFlushID string
var batchFlushStores []map[int]int

func init() {
	for range BatchUpdateTypeCount {
		batchUpdateStores = append(batchUpdateStores, make(map[int]int))
		batchUpdateLocks = append(batchUpdateLocks, sync.Mutex{})
	}
}

func InitBatchUpdater() {
	gopool.Go(func() {
		for {
			time.Sleep(time.Duration(common.BatchUpdateInterval) * time.Second)
			common.RunBackgroundWork(batchUpdate)
		}
	})
}

func addNewRecord(type_ int, id int, value int) {
	batchUpdateLocks[type_].Lock()
	defer batchUpdateLocks[type_].Unlock()
	old, ok := batchUpdateStores[type_][id]
	if !ok {
		batchUpdateStores[type_][id] = value
		return
	}

	sum := old + value
	if (value > 0 && sum < old) || (value < 0 && sum > old) {
		common.SysError(common.LogText("batch update overflow: type=%d id=%d old=%d value=%d", type_, id, old, value))
		if value > 0 {
			sum = math.MaxInt
		} else {
			sum = math.MinInt
		}
	}
	batchUpdateStores[type_][id] = sum
}

func pendingBatchUpdateDelta(type_ int, id int) int {
	if !common.BatchUpdateEnabled {
		return 0
	}
	batchUpdateLocks[type_].Lock()
	delta := batchUpdateStores[type_][id]
	batchUpdateLocks[type_].Unlock()
	return delta
}

func batchUpdate() {
	if err := FlushBatchUpdates(context.Background()); err != nil {
		common.SysError(common.LogText("failed to flush batched database writes: %s", err))
	}
}

// FlushBatchUpdates retains an unsuccessful batch and its receipt ID. New
// requests accumulate separately; restoration calls this only after draining.
func FlushBatchUpdates(ctx context.Context) error {
	batchFlushMu.Lock()
	defer batchFlushMu.Unlock()
	for range 2 {
		if batchFlushStores == nil {
			stores := make([]map[int]int, BatchUpdateTypeCount)
			hasData := false
			for i := range BatchUpdateTypeCount {
				batchUpdateLocks[i].Lock()
				stores[i], batchUpdateStores[i] = batchUpdateStores[i], make(map[int]int)
				hasData = hasData || len(stores[i]) > 0
				batchUpdateLocks[i].Unlock()
			}
			if !hasData {
				return nil
			}
			batchFlushStores, batchFlushID = stores, uuid.NewString()
		}
		batchFlushRevision++
		err := CommitBufferedWrites(ctx, batchFlushID, func(tx *gorm.DB) error {
			for id, quota := range batchFlushStores[BatchUpdateTypeTokenQuota] {
				if err := tx.Model(&Token{}).Where("id = ?", id).Updates(map[string]any{
					"remain_quota":  gorm.Expr("remain_quota + ?", quota),
					"used_quota":    gorm.Expr("used_quota - ?", quota),
					"accessed_time": common.GetTimestamp(),
				}).Error; err != nil {
					return err
				}
			}
			for id, quota := range batchFlushStores[BatchUpdateTypeChannelUsedQuota] {
				if err := tx.Model(&Channel{}).Where("id = ?", id).Update("used_quota", gorm.Expr("used_quota + ?", quota)).Error; err != nil {
					return err
				}
			}
			userIDs := make(map[int]struct{})
			for _, kind := range []int{BatchUpdateTypeUserQuota, BatchUpdateTypeUsedQuota, BatchUpdateTypeRequestCount} {
				for id := range batchFlushStores[kind] {
					userIDs[id] = struct{}{}
				}
			}
			for id := range userIDs {
				if err := tx.Model(&User{}).Where("id = ?", id).Updates(map[string]any{
					"quota":         gorm.Expr("quota + ?", batchFlushStores[BatchUpdateTypeUserQuota][id]),
					"used_quota":    gorm.Expr("used_quota + ?", batchFlushStores[BatchUpdateTypeUsedQuota][id]),
					"request_count": gorm.Expr("request_count + ?", batchFlushStores[BatchUpdateTypeRequestCount][id]),
				}).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		id := batchFlushID
		batchFlushStores, batchFlushID = nil, ""
		AcknowledgeBufferedWrites(ctx, id)
	}
	return nil
}

func RecordExist(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

func shouldUpdateRedis(fromDB bool, err error) bool {
	return common.RedisEnabled && fromDB && err == nil
}
