package perfmetrics

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/perf_metrics_setting"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var metricFlushMu sync.Mutex
var metricFlushID string
var metricFlushPending []*model.PerfMetric

func flushLoop() {
	for {
		interval := perf_metrics_setting.GetFlushIntervalMinutes()
		time.Sleep(time.Duration(interval) * time.Minute)
		setting := perf_metrics_setting.GetSetting()
		if !setting.Enabled {
			continue
		}
		common.RunBackgroundWork(func() {
			flushCompletedBuckets()
			cleanupExpiredMetrics(setting.RetentionDays)
		})
	}
}

func flushCompletedBuckets() {
	if err := flushMetricBuckets(context.Background(), false); err != nil {
		common.SysError(common.LogText("failed to flush performance metrics: %s", err))
	}
}

func FlushForMaintenance(ctx context.Context) error {
	return flushMetricBuckets(ctx, true)
}

func ResetAfterRestore() {
	metricFlushMu.Lock()
	defer metricFlushMu.Unlock()
	hotBuckets.Clear()
}

func flushMetricBuckets(ctx context.Context, includeCurrent bool) error {
	metricFlushMu.Lock()
	defer metricFlushMu.Unlock()
	currentBucket := bucketStart(time.Now().Unix())
	for range 2 {
		if len(metricFlushPending) == 0 {
			hotBuckets.Range(func(key, value any) bool {
				k := key.(bucketKey)
				if !includeCurrent && k.bucketTs >= currentBucket {
					return true
				}

				bucket := value.(*atomicBucket)
				drained := bucket.drain()
				if drained.requestCount == 0 {
					deleteOldEmptyBucket(k, key)
					return true
				}

				metricFlushPending = append(metricFlushPending, &model.PerfMetric{
					ModelName:      k.model,
					Group:          k.group,
					BucketTs:       k.bucketTs,
					RequestCount:   drained.requestCount,
					SuccessCount:   drained.successCount,
					TotalLatencyMs: drained.totalLatencyMs,
					TtftSumMs:      drained.ttftSumMs,
					TtftCount:      drained.ttftCount,
					OutputTokens:   drained.outputTokens,
					GenerationMs:   drained.generationMs,
				})

				deleteOldEmptyBucket(k, key)
				return true
			})
			if len(metricFlushPending) == 0 {
				return nil
			}
			metricFlushID = uuid.NewString()
		}
		err := model.CommitBufferedWrites(ctx, metricFlushID, func(tx *gorm.DB) error {
			for _, metric := range metricFlushPending {
				copy := *metric
				if err := model.UpsertPerfMetricTx(tx, &copy); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		id := metricFlushID
		metricFlushPending, metricFlushID = nil, ""
		model.AcknowledgeBufferedWrites(ctx, id)
	}
	return nil
}

func deleteOldEmptyBucket(k bucketKey, rawKey any) {
	if k.bucketTs < bucketStart(time.Now().Add(-24*time.Hour).Unix()) {
		hotBuckets.Delete(rawKey)
	}
}

func cleanupExpiredMetrics(retentionDays int) {
	if retentionDays <= 0 {
		return
	}
	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour).Unix()
	if err := model.DeletePerfMetricsBefore(cutoff); err != nil {
		common.SysError(common.LogText("failed to cleanup expired perf metrics: %s", err.Error()))
	}
}

func redisCounters(values map[string]string) counters {
	return counters{
		requestCount:   parseRedisInt(values["req"]),
		successCount:   parseRedisInt(values["ok"]),
		totalLatencyMs: parseRedisInt(values["lat"]),
		ttftSumMs:      parseRedisInt(values["ttft"]),
		ttftCount:      parseRedisInt(values["ttft_n"]),
		outputTokens:   parseRedisInt(values["out"]),
		generationMs:   parseRedisInt(values["gen_ms"]),
	}
}

func parseRedisInt(value string) int64 {
	if value == "" {
		return 0
	}
	parsed, _ := strconv.ParseInt(value, 10, 64)
	return parsed
}
