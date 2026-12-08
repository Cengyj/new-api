package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/databasebackup"
	"github.com/gin-gonic/gin"
)

var databaseBackupManager atomic.Pointer[databasebackup.Manager]

func SetDatabaseBackupManager(manager *databasebackup.Manager) { databaseBackupManager.Store(manager) }

// Backup nodes forward the authenticated browser request to the fixed executor.
// The executor validates the original session again; no root impersonation or
// forwarded role header is trusted.
func backupManager(c *gin.Context) *databasebackup.Manager {
	if address := os.Getenv("BACKUP_CONTROL_URL"); address != "" {
		target, err := url.Parse(address)
		valid := err == nil && target.Host != "" && target.User == nil && target.RawQuery == "" && target.Fragment == "" && target.Path == ""
		if valid && target.Scheme != "https" {
			loopback := net.ParseIP(target.Hostname())
			valid = target.Scheme == "http" && loopback != nil && loopback.IsLoopback()
		}
		if !valid {
			common.ApiErrorStatus(c, http.StatusServiceUnavailable, common.NewMessage("The backup executor requires a valid internal HTTPS address"))
			return nil
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		} else {
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
		}
		transport.TLSClientConfig.InsecureSkipVerify = false
		transport.TLSClientConfig.MinVersion = max(tls.VersionTLS12, transport.TLSClientConfig.MinVersion)
		proxy.Transport = transport
		defer transport.CloseIdleConnections()
		proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"success":false,"message":"The fixed backup executor is unavailable"}`))
		}
		proxy.ServeHTTP(c.Writer, c.Request)
		return nil
	}
	manager := databaseBackupManager.Load()
	if manager == nil {
		common.ApiErrorStatus(c, http.StatusServiceUnavailable, common.NewMessage("The persistent backup executor is unavailable"))
	}
	return manager
}

func databaseBackupError(c *gin.Context, err error) {
	var message *common.Message
	if errors.As(err, &message) {
		common.ApiErrorStatus(c, http.StatusBadRequest, message)
		return
	}
	common.ApiErrorStatus(c, http.StatusBadRequest, common.NewMessage(err.Error()))
}

func DatabaseBackupStatus(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	status, err := manager.Status(ctx)
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, status)
}

func ClearDatabaseBackupLogs(c *gin.Context) {
	// A full selection contains at most 1,000 UUIDs. Bound the body on both
	// the forwarding node and the executor before decoding the selection.
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input struct {
		TaskIDs []string `json:"task_ids"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, databasebackup.ErrInvalidBackupLogSelection)
		return
	}
	deleted, err := manager.ClearTaskLogs(input.TaskIDs)
	if errors.Is(err, databasebackup.ErrInvalidBackupLogSelection) {
		databaseBackupError(c, err)
		return
	}
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, common.NewMessage("Could not clear backup logs"))
		return
	}
	common.ApiSuccess(c, gin.H{"deleted_count": deleted})
}

func SaveDatabaseBackupConfig(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input databasebackup.ConfigInput
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, errors.New("Invalid database backup settings"))
		return
	}
	config, err := manager.SaveConfig(input)
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, config)
}

func TestDatabaseBackupConnection(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input databasebackup.ConfigInput
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, errors.New("Invalid database backup settings"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	if err := manager.TestConnection(ctx, input); err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"message": "R2 connection verified"})
}

func ListDatabaseBackupBuckets(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input databasebackup.ConfigInput
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, errors.New("Invalid database backup settings"))
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	buckets, manual, err := manager.ListBuckets(ctx, input)
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"buckets": buckets, "manual_entry_required": manual})
}

func CreateDatabaseBackupTask(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var kind string
	switch c.FullPath() {
	case "/api/database-backup/backup":
		kind = databasebackup.TaskBackup
	case "/api/database-backup/refresh":
		kind = databasebackup.TaskInventory
	case "/api/database-backup/local-repair":
		kind = databasebackup.TaskLocalRepair
	case "/api/database-backup/local-reupload":
		kind = databasebackup.TaskLocalReupload
	default:
		databaseBackupError(c, errors.New("Unknown database backup operation"))
		return
	}
	task, err := manager.Enqueue(c.Request.Context(), kind, "")
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, task)
}

func GetDatabaseBackupTask(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	task, err := manager.Task(c.Param("id"))
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, task)
}

func CreateDatabaseRestorePreflight(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input struct {
		BackupID string `json:"backup_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, errors.New("Invalid backup ID"))
		return
	}
	task, err := manager.Enqueue(c.Request.Context(), databasebackup.TaskPreflight, input.BackupID)
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"task": task})
}

func GetDatabaseRestorePreflight(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	task, taskErr := manager.Task(c.Param("id"))
	if taskErr == nil && (task.Status == "pending" || task.Status == "running") {
		common.ApiSuccess(c, gin.H{"task": task})
		return
	}
	restore, found, err := manager.RestoreTaskForPreflight(c.Param("id"))
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	if found {
		common.ApiSuccess(c, gin.H{"task": restore})
		return
	}
	if taskErr != nil {
		databaseBackupError(c, taskErr)
		return
	}
	preflight, err := manager.Preflight(c.Param("id"))
	if err != nil {
		if task.ErrorMessage != nil {
			err = task.ErrorMessage
		} else if task.Error != "" {
			err = errors.New(task.Error)
		}
		databaseBackupError(c, err)
		return
	}
	common.ApiSuccess(c, preflight)
}

func ExecuteDatabaseRestore(c *gin.Context) {
	manager := backupManager(c)
	if manager == nil {
		return
	}
	var input struct {
		PreflightID string `json:"preflight_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		databaseBackupError(c, errors.New("Invalid restore preflight"))
		return
	}
	preflight, err := manager.Preflight(input.PreflightID)
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	binding, err := common.Marshal(service.DatabaseRestoreContext{BackupID: preflight.BackupID, TargetFingerprint: preflight.TargetFingerprint, PreflightID: preflight.ID})
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	if middleware.RequireSecurityProof(c, service.VerificationOperation{Scope: service.VerificationScopeDatabaseRestore, Context: binding}) == nil {
		return
	}
	task, token, err := manager.BeginRestore(c.Request.Context(), input.PreflightID, strings.TrimSpace(c.GetHeader("X-Security-Proof")))
	if err != nil {
		databaseBackupError(c, err)
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: "backup_restore_progress", Value: token, Path: "/api/database-backup/restore-status/" + task.ID, MaxAge: 86400, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	common.ApiSuccess(c, task)
}

func GetDatabaseRestoreStatus(c *gin.Context) {
	cookie, err := c.Request.Cookie("backup_restore_progress")
	if err != nil || cookie.Value == "" {
		common.ApiErrorStatus(c, http.StatusUnauthorized, common.NewMessage(databasebackup.ErrRestoreProgressAuthorization.Error()))
		return
	}
	manager := backupManager(c)
	if manager == nil {
		return
	}
	task, err := manager.RestoreStatus(c.Param("id"), cookie.Value)
	if err != nil {
		if errors.Is(err, databasebackup.ErrRestoreProgressAuthorization) {
			common.ApiErrorStatus(c, http.StatusUnauthorized, common.NewMessage(err.Error()))
		} else {
			common.ApiErrorStatus(c, http.StatusServiceUnavailable, common.NewMessage("The persistent backup executor is unavailable"))
		}
		return
	}
	common.ApiSuccess(c, task)
}
