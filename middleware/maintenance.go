package middleware

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// Maintenance must precede authentication, which itself reads and writes the
// main database. Exempt handlers must enforce their own independent access.
func Maintenance(allowControl func(*gin.Context) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if allowControl != nil && allowControl(c) {
			c.Next()
			return
		}
		ctx, done, err := common.BusinessWork.Begin(c.Request.Context())
		if err != nil {
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": common.ErrMaintenanceInProgress.Error(), "code": "database_restore_in_progress"})
			return
		}
		defer done()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
