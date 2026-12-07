package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// BufferedWriteReceipt commits with a buffer's increments. Keeping the same
// ID after an uncertain commit prevents a retry applying those increments twice.
type BufferedWriteReceipt struct {
	ID        string `gorm:"type:varchar(64);primaryKey"`
	Claim     string `gorm:"type:varchar(36);not null"`
	CreatedAt int64  `gorm:"bigint;index"`
}

func CommitBufferedWrites(ctx context.Context, id string, apply func(*gorm.DB) error) error {
	if id == "" {
		return errors.New("buffered write receipt id is required")
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		receipt := BufferedWriteReceipt{ID: id, Claim: uuid.NewString(), CreatedAt: common.GetTimestamp()}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
		if result.Error != nil {
			return result.Error
		}
		// MySQL CLIENT_FOUND_ROWS can report one affected row for an existing
		// no-op conflict. A stored claim, read under a current-row lock, gives
		// the same exactly-once decision on every supported driver setting.
		var stored BufferedWriteReceipt
		if err := lockForUpdate(tx).Where("id = ?", id).First(&stored).Error; err != nil {
			return err
		}
		if stored.Claim != receipt.Claim {
			return nil
		}
		return apply(tx)
	})
}

// AcknowledgeBufferedWrites is called only after the caller has forgotten the
// committed buffer. A failed deletion leaves a harmless receipt, never a retry.
func AcknowledgeBufferedWrites(ctx context.Context, id string) {
	if err := DB.WithContext(ctx).Where("id = ?", id).Delete(&BufferedWriteReceipt{}).Error; err != nil {
		common.SysError(common.LogText("failed to acknowledge buffered writes: %s", err))
	}
}
