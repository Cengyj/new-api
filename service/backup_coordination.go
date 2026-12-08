package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

const (
	backupHeartbeatPath        = "/api/internal/database-backup/nodes/heartbeat"
	backupHeartbeatLifetime    = 45 * time.Second
	backupHeartbeatFutureSkew  = 5 * time.Second
	backupHeartbeatNonceLimit  = 8192
	backupHeartbeatAuthPrefix  = "Backup-HMAC-SHA256 "
	backupHeartbeatIssuedAtKey = "X-Newapi-Backup-Issued-At"
	backupHeartbeatNonceKey    = "X-Newapi-Backup-Nonce"
)

type backupNodeState struct {
	NodeID         string `json:"node_id"`
	StorageID      string `json:"storage_id"`
	GatewayNode    string `json:"gateway_node"`
	Epoch          uint64 `json:"epoch"`
	Revision       uint64 `json:"revision"`
	OperationID    string `json:"operation_id"`
	Phase          string `json:"phase"`
	Ready          bool   `json:"ready"`
	LastSeenAt     int64  `json:"last_seen_at"`
	Error          string `json:"error,omitempty"`
	RedisNamespace string `json:"redis_namespace,omitempty"`
}

type backupClusterState struct {
	Epoch           uint64                     `json:"epoch"`
	Revision        uint64                     `json:"revision"`
	OperationID     string                     `json:"operation_id"`
	Phase           string                     `json:"phase"`
	Members         map[string]backupNodeState `json:"members"`
	RedisNamespace  string                     `json:"redis_namespace,omitempty"`
	RetiredStorage  map[string]bool            `json:"retired_storage,omitempty"`
	RetiredGateways map[string]int64           `json:"retired_gateways,omitempty"`
	HeartbeatNonces map[string]int64           `json:"heartbeat_nonces,omitempty"`
}

type backupNodeCommand struct {
	Epoch          uint64 `json:"epoch"`
	Revision       uint64 `json:"revision"`
	OperationID    string `json:"operation_id"`
	Phase          string `json:"phase"`
	RedisNamespace string `json:"redis_namespace,omitempty"`
}

// DatabaseRestoreLifecycle is hosted by the gateway process, never a separate
// backup container. Members poll the fixed executor, so no inbound node URLs
// are needed and expired heartbeats never implicitly retire a member.
type DatabaseRestoreLifecycle struct {
	mu            sync.Mutex
	localMu       sync.Mutex
	dir           string
	controlURL    string
	token         string
	client        *http.Client
	lock          *flock.Flock
	local         backupNodeState
	cluster       backupClusterState
	started       bool
	closed        bool
	stop          context.CancelFunc
	stopped       chan struct{}
	ReloadPlugins func(context.Context) error
}

func NewDatabaseRestoreLifecycle(dir string) (*DatabaseRestoreLifecycle, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("backup coordination directory must be a private persistent directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	controlURL := strings.TrimRight(os.Getenv("BACKUP_CONTROL_URL"), "/")
	if controlURL != "" {
		parsed, err := url.Parse(controlURL)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" {
			return nil, errors.New("BACKUP_CONTROL_URL must be an HTTPS origin without credentials")
		}
		loopback := net.ParseIP(parsed.Hostname())
		if parsed.Scheme != "https" && !(parsed.Scheme == "http" && loopback != nil && loopback.IsLoopback()) {
			return nil, errors.New("BACKUP_CONTROL_URL requires verified HTTPS; HTTP is allowed only on a loopback address")
		}
	}
	lock := flock.New(filepath.Join(dir, "node.lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("the backup node persistent volume is already used by another process")
	}
	lifecycle := &DatabaseRestoreLifecycle{
		dir: dir, controlURL: controlURL, lock: lock,
		client: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if err := lifecycle.load(); err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	return lifecycle, nil
}

func (lifecycle *DatabaseRestoreLifecycle) load() error {
	markerPath := filepath.Join(lifecycle.dir, "node.json")
	data, err := os.ReadFile(markerPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fresh := errors.Is(err, os.ErrNotExist)
	if fresh {
		// A missing identity on an existing volume is damage, not enrollment.
		// Inspect before writing anything, including a replacement signing key.
		entries, err := os.ReadDir(lifecycle.dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() != "node.lock" {
				return errors.New("backup node identity is missing from an existing coordination volume")
			}
		}
		for _, name := range []string{"control/state.sqlite", "control/credential.key", "latest", "work"} {
			if _, err := os.Lstat(filepath.Join(lifecycle.dir, "..", name)); !errors.Is(err, os.ErrNotExist) {
				return errors.New("backup node identity is missing from an existing backup volume")
			}
		}
		nodeID := strings.TrimSpace(os.Getenv("BACKUP_NODE_ID"))
		if nodeID == "" {
			if !lifecycle.IsExecutor() {
				return errors.New("BACKUP_NODE_ID must be configured on a participating node")
			}
			nodeID = "backup-" + uuid.NewString()
		}
		lifecycle.local = backupNodeState{NodeID: nodeID, StorageID: uuid.NewString(), Phase: "open"}
	} else if err := common.Unmarshal(data, &lifecycle.local); err != nil {
		return errors.New("backup node state is unreadable; refusing to start database writers")
	}
	if lifecycle.local.NodeID == "" || len(lifecycle.local.NodeID) > 128 || lifecycle.local.StorageID == "" || len(lifecycle.local.StorageID) > 64 {
		return errors.New("backup node identity is invalid")
	}
	switch lifecycle.local.Phase {
	case "open", "draining", "frozen", "closed", "reloaded":
	default:
		return errors.New("backup node phase is invalid; refusing to start database writers")
	}
	if configured := strings.TrimSpace(os.Getenv("BACKUP_NODE_ID")); configured != "" && configured != lifecycle.local.NodeID {
		return errors.New("BACKUP_NODE_ID does not match the persistent node identity")
	}

	membershipPath := filepath.Join(lifecycle.dir, "members.json")
	if lifecycle.IsExecutor() && !fresh {
		data, err := os.ReadFile(membershipPath)
		if err != nil {
			return errors.New("backup membership state is unavailable; preserve and recover the original coordination volume")
		}
		if err := common.Unmarshal(data, &lifecycle.cluster); err != nil {
			return errors.New("backup membership state is unreadable")
		}
		switch lifecycle.cluster.Phase {
		case "open", "freeze", "close", "reload":
		default:
			return errors.New("backup membership phase is invalid")
		}
		member, ok := lifecycle.cluster.Members[lifecycle.local.NodeID]
		if !ok || member.NodeID != lifecycle.local.NodeID || member.StorageID != lifecycle.local.StorageID {
			return errors.New("backup executor identity does not match its original membership")
		}
		for id, member := range lifecycle.cluster.Members {
			if id == "" || member.NodeID != id || member.StorageID == "" {
				return errors.New("backup membership contains an invalid node identity")
			}
		}
		if lifecycle.cluster.Epoch < lifecycle.local.Epoch || lifecycle.cluster.Revision < lifecycle.local.Revision ||
			(lifecycle.cluster.Epoch == 0 && lifecycle.cluster.Phase != "open") ||
			(lifecycle.cluster.Epoch > 0 && lifecycle.cluster.OperationID == "") {
			return errors.New("backup membership generation is invalid")
		}
	} else if !lifecycle.IsExecutor() {
		if _, err := os.Lstat(membershipPath); !errors.Is(err, os.ErrNotExist) {
			return errors.New("an executor coordination volume cannot be used by a participating node")
		}
	}

	// Readiness is process-local; it is never inherited from an earlier boot.
	lifecycle.local.Ready, lifecycle.local.LastSeenAt = false, 0
	if os.Getenv("NODE_NAME") == "" {
		if lifecycle.local.GatewayNode == "" {
			lifecycle.local.GatewayNode = lifecycle.local.NodeID
		}
		common.NodeName = lifecycle.local.GatewayNode
		common.NodeNameSource = common.NodeNameSourceManual
		common.NodeNameManuallyConfigured = true
	} else {
		lifecycle.local.GatewayNode = common.NodeName
	}
	tokenPath := os.Getenv("BACKUP_NODE_TOKEN_FILE")
	if tokenPath == "" {
		if !lifecycle.IsExecutor() {
			return errors.New("BACKUP_NODE_TOKEN_FILE is required for a participating node")
		}
		tokenPath = filepath.Join(lifecycle.dir, "node-token")
	}
	info, err := os.Lstat(tokenPath)
	if errors.Is(err, os.ErrNotExist) && lifecycle.IsExecutor() && fresh {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return err
		}
		var file *os.File
		file, err = os.OpenFile(tokenPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := file.WriteString(hex.EncodeToString(key))
		syncErr := file.Sync()
		closeErr := file.Close()
		if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
			return err
		}
		directory, err := os.Open(filepath.Dir(tokenPath))
		if err != nil {
			return err
		}
		syncErr = directory.Sync()
		closeErr = directory.Close()
		if err := errors.Join(syncErr, closeErr); err != nil {
			return err
		}
		info, err = os.Lstat(tokenPath)
	}
	if errors.Is(err, os.ErrNotExist) && lifecycle.IsExecutor() && !fresh {
		// A healthy database may still serve, and local crash compensation must
		// remain possible. New restoration and all remote acknowledgements are
		// disabled until the original key is restored; never generate a new key.
		lifecycle.token = ""
	} else {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("backup node token file must be a private regular file")
		}
		secret, err := os.ReadFile(tokenPath)
		if err != nil {
			return err
		}
		lifecycle.token = strings.TrimSpace(string(secret))
		if len(lifecycle.token) < 32 {
			return errors.New("backup node token must have at least 32 characters")
		}
	}
	if fresh {
		if err := writeBackupCoordinationFile(markerPath, lifecycle.local); err != nil {
			return err
		}
	}
	if lifecycle.IsExecutor() {
		if fresh {
			lifecycle.cluster = backupClusterState{Phase: "open", Members: make(map[string]backupNodeState)}
		}
		if lifecycle.cluster.RetiredStorage == nil {
			lifecycle.cluster.RetiredStorage = make(map[string]bool)
		}
		if lifecycle.cluster.RetiredGateways == nil {
			lifecycle.cluster.RetiredGateways = make(map[string]int64)
		}
		if lifecycle.cluster.HeartbeatNonces == nil {
			lifecycle.cluster.HeartbeatNonces = make(map[string]int64)
		}
		now := time.Now().Unix()
		maps.DeleteFunc(lifecycle.cluster.HeartbeatNonces, func(_ string, expiry int64) bool { return expiry <= now })
		lifecycle.cluster.Members[lifecycle.local.NodeID] = lifecycle.local
		if err := lifecycle.saveClusterLocked(); err != nil {
			return err
		}
	}
	return nil
}

func writeBackupCoordinationFile(path string, value any) error {
	data, err := common.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".coordination-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (lifecycle *DatabaseRestoreLifecycle) saveClusterLocked() error {
	return writeBackupCoordinationFile(filepath.Join(lifecycle.dir, "members.json"), lifecycle.cluster)
}

func (lifecycle *DatabaseRestoreLifecycle) saveLocalLocked() error {
	return writeBackupCoordinationFile(filepath.Join(lifecycle.dir, "node.json"), lifecycle.local)
}

func (lifecycle *DatabaseRestoreLifecycle) commitClusterLocked(next backupClusterState) error {
	if err := writeBackupCoordinationFile(filepath.Join(lifecycle.dir, "members.json"), next); err != nil {
		return err
	}
	lifecycle.cluster = next
	return nil
}

func (lifecycle *DatabaseRestoreLifecycle) commitLocalLocked(next backupNodeState) error {
	if err := writeBackupCoordinationFile(filepath.Join(lifecycle.dir, "node.json"), next); err != nil {
		return err
	}
	lifecycle.local = next
	return nil
}

func (lifecycle *DatabaseRestoreLifecycle) commandLocked() backupNodeCommand {
	return backupNodeCommand{Revision: lifecycle.cluster.Revision, Epoch: lifecycle.cluster.Epoch, OperationID: lifecycle.cluster.OperationID, Phase: lifecycle.cluster.Phase, RedisNamespace: lifecycle.cluster.RedisNamespace}
}

func (lifecycle *DatabaseRestoreLifecycle) IsExecutor() bool { return lifecycle.controlURL == "" }

func (lifecycle *DatabaseRestoreLifecycle) Close() error {
	lifecycle.mu.Lock()
	lifecycle.closed = true
	stop, stopped := lifecycle.stop, lifecycle.stopped
	lifecycle.mu.Unlock()
	if stop != nil {
		stop()
		<-stopped
	}
	// No polling command may write the volume after another process takes it.
	lifecycle.localMu.Lock()
	defer lifecycle.localMu.Unlock()
	lifecycle.client.CloseIdleConnections()
	return lifecycle.lock.Unlock()
}

// BeforeDatabaseStartup runs before InitDB/AutoMigrate. A new or restarting
// remote process never infers permission to write from an unavailable executor.
func (lifecycle *DatabaseRestoreLifecycle) BeforeDatabaseStartup(ctx context.Context) error {
	lifecycle.mu.Lock()
	local := lifecycle.local
	command := lifecycle.commandLocked()
	lifecycle.mu.Unlock()
	if err := common.ConfigureRedisNamespace(local.RedisNamespace); err != nil {
		return err
	}
	if lifecycle.IsExecutor() {
		if command.Epoch < local.Epoch || command.Revision < local.Revision {
			return common.ErrMaintenanceEpoch
		}
		if command.Phase != "open" {
			if err := common.BusinessWork.HoldOnStartup(command.Epoch); err != nil {
				return err
			}
			// A fresh process owns no admitted work. Its persistent cluster
			// command is authoritative even if it crashed before the local ACK.
			lifecycle.mu.Lock()
			next := lifecycle.local
			next.Epoch, next.Revision, next.OperationID = command.Epoch, command.Revision, command.OperationID
			next.Phase, next.Error = "frozen", ""
			err := lifecycle.commitLocalLocked(next)
			lifecycle.mu.Unlock()
			return err
		}
		return lifecycle.applyCommand(ctx, command)
	}
	if local.Phase != "open" && local.Epoch > 0 {
		if err := common.BusinessWork.HoldOnStartup(local.Epoch); err != nil {
			return err
		}
	}
	for {
		command, err := lifecycle.heartbeat(ctx)
		if err != nil {
			return fmt.Errorf("cannot confirm backup node startup with the executor: %w", err)
		}
		if err := lifecycle.applyCommand(ctx, command); err != nil {
			return err
		}
		if command.Phase == "open" {
			return nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (lifecycle *DatabaseRestoreLifecycle) MarkStarted() {
	lifecycle.mu.Lock()
	lifecycle.started, lifecycle.local.Ready = true, true
	lifecycle.local.LastSeenAt = time.Now().Unix()
	if lifecycle.IsExecutor() {
		lifecycle.cluster.Members[lifecycle.local.NodeID] = lifecycle.local
	}
	lifecycle.mu.Unlock()
}

func (lifecycle *DatabaseRestoreLifecycle) Start(ctx context.Context) {
	lifecycle.mu.Lock()
	if lifecycle.closed || lifecycle.stop != nil {
		lifecycle.mu.Unlock()
		return
	}
	ctx, lifecycle.stop = context.WithCancel(ctx)
	lifecycle.stopped = make(chan struct{})
	stopped := lifecycle.stopped
	lifecycle.mu.Unlock()
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			if !lifecycle.IsExecutor() {
				command, err := lifecycle.heartbeat(ctx)
				if err == nil {
					// A participant must eventually return to polling so it can
					// observe an aborted drain's release command.
					applyContext, cancel := context.WithTimeout(ctx, 4*time.Minute)
					_ = lifecycle.applyCommand(applyContext, command)
					cancel()
				}
			} else {
				lifecycle.mu.Lock()
				lifecycle.local.LastSeenAt = time.Now().Unix()
				lifecycle.cluster.Members[lifecycle.local.NodeID] = lifecycle.local
				lifecycle.mu.Unlock()
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (lifecycle *DatabaseRestoreLifecycle) heartbeat(ctx context.Context) (backupNodeCommand, error) {
	lifecycle.mu.Lock()
	local := lifecycle.local
	lifecycle.mu.Unlock()
	data, err := common.Marshal(local)
	if err != nil {
		return backupNodeCommand{}, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, lifecycle.controlURL+backupHeartbeatPath, bytes.NewReader(data))
	if err != nil {
		return backupNodeCommand{}, err
	}
	var nonceBytes [32]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return backupNodeCommand{}, err
	}
	issuedAt := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := hex.EncodeToString(nonceBytes[:])
	request.Header.Set(backupHeartbeatIssuedAtKey, issuedAt)
	request.Header.Set(backupHeartbeatNonceKey, nonce)
	request.Header.Set("Authorization", backupHeartbeatAuthPrefix+hex.EncodeToString(backupHeartbeatSignature(lifecycle.token, request.Method, request.URL.EscapedPath(), issuedAt, nonce, data)))
	request.Header.Set("Content-Type", "application/json")
	response, err := lifecycle.client.Do(request)
	if err != nil {
		return backupNodeCommand{}, errors.New("backup executor is unreachable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return backupNodeCommand{}, fmt.Errorf("backup executor rejected node registration (%d)", response.StatusCode)
	}
	var command backupNodeCommand
	if err := common.DecodeJson(io.LimitReader(response.Body, 8192), &command); err != nil {
		return backupNodeCommand{}, errors.New("invalid backup executor response")
	}
	return command, nil
}

// The long-lived protected token is only an HMAC key. It is never sent over
// the network. The domain and complete request prevent cross-protocol reuse.
func backupHeartbeatSignature(key, method, path, issuedAt, nonce string, body []byte) []byte {
	signature := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(signature, "new-api-backup-heartbeat-v1\n"+method+"\n"+path+"\n"+issuedAt+"\n"+nonce+"\n")
	_, _ = signature.Write(body)
	return signature.Sum(nil)
}

func rejectBackupHeartbeat(writer http.ResponseWriter, request *http.Request, reason string) {
	// Do not log the signature, nonce, signing key or request body. Only the
	// network peer and a fixed failure category are needed for investigation.
	common.SysError(common.LogText("backup node heartbeat authentication rejected: peer=%s reason=%s", request.RemoteAddr, reason))
	http.Error(writer, "unauthorized", http.StatusUnauthorized)
}

func (lifecycle *DatabaseRestoreLifecycle) ServeHeartbeat(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	if lifecycle.token == "" {
		http.Error(writer, "backup node signing key is unavailable", http.StatusServiceUnavailable)
		return
	}
	if !lifecycle.IsExecutor() || request.Method != http.MethodPost || request.URL.EscapedPath() != backupHeartbeatPath || request.URL.RawQuery != "" {
		rejectBackupHeartbeat(writer, request, "invalid endpoint")
		return
	}
	if len(request.Header.Values("Authorization")) != 1 || len(request.Header.Values(backupHeartbeatIssuedAtKey)) != 1 || len(request.Header.Values(backupHeartbeatNonceKey)) != 1 {
		rejectBackupHeartbeat(writer, request, "missing or ambiguous credentials")
		return
	}
	issuedText := request.Header.Get(backupHeartbeatIssuedAtKey)
	issuedAt, err := strconv.ParseInt(issuedText, 10, 64)
	now := time.Now().Unix()
	if err != nil || strconv.FormatInt(issuedAt, 10) != issuedText || issuedAt > now+int64(backupHeartbeatFutureSkew/time.Second) || issuedAt <= now-int64(backupHeartbeatLifetime/time.Second) {
		rejectBackupHeartbeat(writer, request, "expired or invalid timestamp")
		return
	}
	nonce := request.Header.Get(backupHeartbeatNonceKey)
	providedText, signed := strings.CutPrefix(request.Header.Get("Authorization"), backupHeartbeatAuthPrefix)
	if !signed || len(nonce) != 64 || len(providedText) != 64 {
		rejectBackupHeartbeat(writer, request, "invalid credential format")
		return
	}
	nonceBytes, nonceErr := hex.DecodeString(nonce)
	provided, signatureErr := hex.DecodeString(providedText)
	if nonceErr != nil || hex.EncodeToString(nonceBytes) != nonce || signatureErr != nil {
		rejectBackupHeartbeat(writer, request, "invalid credential format")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 8192))
	if err != nil {
		http.Error(writer, "invalid node state", http.StatusBadRequest)
		return
	}
	if !hmac.Equal(provided, backupHeartbeatSignature(lifecycle.token, request.Method, request.URL.EscapedPath(), issuedText, nonce, body)) {
		rejectBackupHeartbeat(writer, request, "signature mismatch")
		return
	}
	var node backupNodeState
	if err := common.Unmarshal(body, &node); err != nil || node.NodeID == "" || len(node.NodeID) > 128 || node.StorageID == "" || len(node.StorageID) > 64 {
		http.Error(writer, "invalid node state", http.StatusBadRequest)
		return
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.closed {
		http.Error(writer, "backup coordination is shutting down", http.StatusServiceUnavailable)
		return
	}
	// Membership and replay protection are one durable acknowledgement. Never
	// publish success if the nonce cannot be persisted across executor restarts.
	now = time.Now().Unix()
	if issuedAt <= now-int64(backupHeartbeatLifetime/time.Second) {
		rejectBackupHeartbeat(writer, request, "expired request")
		return
	}
	next := lifecycle.cluster
	next.HeartbeatNonces = maps.Clone(lifecycle.cluster.HeartbeatNonces)
	if next.HeartbeatNonces == nil {
		next.HeartbeatNonces = make(map[string]int64)
	}
	maps.DeleteFunc(next.HeartbeatNonces, func(_ string, expiry int64) bool { return expiry <= now })
	if _, replay := next.HeartbeatNonces[nonce]; replay {
		rejectBackupHeartbeat(writer, request, "replayed request")
		return
	}
	if len(next.HeartbeatNonces) >= backupHeartbeatNonceLimit {
		http.Error(writer, "backup heartbeat request limit reached", http.StatusServiceUnavailable)
		return
	}
	next.HeartbeatNonces[nonce] = issuedAt + int64(backupHeartbeatLifetime/time.Second)
	existing, known := lifecycle.cluster.Members[node.NodeID]
	status, reason := http.StatusOK, ""
	if lifecycle.cluster.RetiredStorage[node.StorageID] {
		status, reason = http.StatusForbidden, "this persistent node identity was explicitly retired"
	} else if known && existing.StorageID != node.StorageID {
		status, reason = http.StatusConflict, "node identity is already registered to another persistent volume"
	} else if !known && lifecycle.cluster.Phase != "open" {
		// Joining nodes stay outside this operation's fixed member set and
		// remain stopped until the executor has committed its release.
		node.Ready = false
	} else {
		node.LastSeenAt = now
		next.Members = maps.Clone(lifecycle.cluster.Members)
		next.Members[node.NodeID] = node
	}
	if err := lifecycle.commitClusterLocked(next); err != nil {
		http.Error(writer, "cannot persist node state", http.StatusServiceUnavailable)
		return
	}
	if status != http.StatusOK {
		http.Error(writer, reason, status)
		return
	}
	command := lifecycle.commandLocked()
	data, err := common.Marshal(command)
	if err != nil {
		http.Error(writer, "cannot encode node command", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(data)
}

func (lifecycle *DatabaseRestoreLifecycle) applyCommand(ctx context.Context, command backupNodeCommand) error {
	lifecycle.localMu.Lock()
	defer lifecycle.localMu.Unlock()
	lifecycle.mu.Lock()
	local := lifecycle.local
	lifecycle.mu.Unlock()
	if command.Epoch < local.Epoch || command.Revision < local.Revision {
		return common.ErrMaintenanceEpoch
	}
	var err error
	switch command.Phase {
	case "freeze":
		if local.Revision == command.Revision && local.Epoch == command.Epoch && (local.Phase == "frozen" || local.Phase == "reloaded") {
			return nil
		}
		err = lifecycle.freezeLocal(ctx, command)
	case "reload":
		if local.Revision == command.Revision && local.Epoch == command.Epoch && local.Phase == "reloaded" {
			return nil
		}
		lifecycle.mu.Lock()
		started := lifecycle.started
		lifecycle.mu.Unlock()
		if !started && ((local.Phase != "frozen" && local.Phase != "reloaded" && local.Phase != "closed") || local.Epoch != command.Epoch) {
			if err = lifecycle.freezeLocal(ctx, command); err != nil {
				break
			}
			local.Phase, local.Epoch = "frozen", command.Epoch
		}
		if (local.Phase != "frozen" && local.Phase != "reloaded" && local.Phase != "closed") || local.Epoch != command.Epoch {
			err = errors.New("node has not acknowledged freezing")
		} else {
			err = lifecycle.reloadLocal(ctx, command)
		}
	case "close":
		if local.Revision == command.Revision && local.Epoch == command.Epoch && local.Phase == "closed" {
			return nil
		}
		lifecycle.mu.Lock()
		started := lifecycle.started
		lifecycle.mu.Unlock()
		if !started && local.Epoch != command.Epoch {
			if err = lifecycle.freezeLocal(ctx, command); err != nil {
				break
			}
			local.Phase, local.Epoch = "frozen", command.Epoch
		}
		if (local.Phase != "frozen" && local.Phase != "reloaded" && local.Phase != "closed") || local.Epoch != command.Epoch {
			err = errors.New("node has not acknowledged freezing")
		} else {
			err = lifecycle.closeLocalDatabase(ctx, command)
		}
	case "open":
		err = lifecycle.resumeLocal(command)
	default:
		err = errors.New("unknown backup coordination phase")
	}
	if err != nil {
		lifecycle.mu.Lock()
		next := lifecycle.local
		next.Error, next.Revision = err.Error(), command.Revision
		_ = lifecycle.commitLocalLocked(next)
		lifecycle.mu.Unlock()
	}
	return err
}

func (lifecycle *DatabaseRestoreLifecycle) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !lifecycle.IsExecutor() {
		return common.NewMessage("Database restoration must run on the fixed backup executor")
	}
	if lifecycle.token == "" {
		return common.NewMessage("Database restore coordination is unavailable: restore the original node signing key")
	}
	if err := lifecycle.VerifyRegisteredDatabaseNodes(ctx); err != nil {
		return err
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.cluster.Phase != "open" {
		return common.NewMessage("Another restoration is coordinating database writers")
	}
	now := time.Now().Unix()
	for _, member := range lifecycle.cluster.Members {
		if !member.Ready || member.Phase != "open" || now-member.LastSeenAt > 10 {
			return common.NewMessage("Database restoration requires node {{node}} to be online and ready", map[string]any{"node": member.NodeID})
		}
	}
	return nil
}

func (lifecycle *DatabaseRestoreLifecycle) Freeze(ctx context.Context, operationID string) error {
	if err := lifecycle.Ready(ctx); err != nil {
		return err
	}
	lifecycle.mu.Lock()
	next := lifecycle.cluster
	next.Epoch++
	next.OperationID, next.Phase = operationID, "freeze"
	next.Revision++
	err := lifecycle.commitClusterLocked(next)
	command := lifecycle.commandLocked()
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := lifecycle.applyCommand(ctx, command); err != nil {
		return err
	}
	return lifecycle.waitMembers(ctx, command, "frozen")
}

func (lifecycle *DatabaseRestoreLifecycle) Reload(ctx context.Context, operationID string) error {
	lifecycle.mu.Lock()
	if lifecycle.cluster.OperationID != operationID {
		lifecycle.mu.Unlock()
		return common.ErrMaintenanceEpoch
	}
	next := lifecycle.cluster
	next.Phase = "reload"
	next.Revision++
	// Switching generations while every node is frozen invalidates only this
	// deployment. Legacy/shared keys are never scanned or deleted.
	next.RedisNamespace = fmt.Sprintf("%s-%d-%d", lifecycle.local.StorageID, next.Epoch, next.Revision)
	err := lifecycle.commitClusterLocked(next)
	command := lifecycle.commandLocked()
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := lifecycle.applyCommand(ctx, command); err != nil {
		return err
	}
	acknowledgementContext, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return lifecycle.waitMembers(acknowledgementContext, command, "reloaded")
}

// PrepareOverwrite closes SQLite handles on every participant after the
// verified rollback point exists. The executor retains its pool until the
// engine finishes archive preflight and performs the atomic file replacement.
func (lifecycle *DatabaseRestoreLifecycle) PrepareOverwrite(ctx context.Context, operationID string) error {
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return nil
	}
	lifecycle.mu.Lock()
	if lifecycle.cluster.OperationID != operationID || lifecycle.cluster.Phase == "open" {
		lifecycle.mu.Unlock()
		return common.ErrMaintenanceEpoch
	}
	next := lifecycle.cluster
	next.Phase = "close"
	next.Revision++
	err := lifecycle.commitClusterLocked(next)
	command := lifecycle.commandLocked()
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := lifecycle.applyCommand(ctx, command); err != nil {
		return err
	}
	acknowledgementContext, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return lifecycle.waitMembers(acknowledgementContext, command, "closed")
}

func (lifecycle *DatabaseRestoreLifecycle) Resume(ctx context.Context, operationID string) error {
	lifecycle.mu.Lock()
	if lifecycle.cluster.Phase == "open" {
		command := lifecycle.commandLocked()
		lifecycle.mu.Unlock()
		// A queued restore may not have begun freezing at all.
		if err := lifecycle.applyCommand(ctx, command); err != nil {
			return err
		}
		if command.OperationID != operationID {
			return nil
		}
		resumeContext, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return lifecycle.waitMembers(resumeContext, command, "open")
	}
	if lifecycle.cluster.OperationID != operationID {
		lifecycle.mu.Unlock()
		return common.ErrMaintenanceEpoch
	}
	next := lifecycle.cluster
	next.Phase = "open"
	next.Revision++
	err := lifecycle.commitClusterLocked(next)
	command := lifecycle.commandLocked()
	lifecycle.mu.Unlock()
	if err != nil {
		return err
	}
	if err := lifecycle.applyCommand(ctx, command); err != nil {
		return err
	}
	resumeContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return lifecycle.waitMembers(resumeContext, command, "open")
}

func (lifecycle *DatabaseRestoreLifecycle) waitMembers(ctx context.Context, command backupNodeCommand, phase string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		lifecycle.mu.Lock()
		lifecycle.cluster.Members[lifecycle.local.NodeID] = lifecycle.local
		complete := true
		var failed error
		for _, member := range lifecycle.cluster.Members {
			if member.Revision != command.Revision || member.Epoch != command.Epoch || member.OperationID != command.OperationID || member.Phase != phase || member.RedisNamespace != command.RedisNamespace {
				complete = false
			}
			if member.Error != "" && member.Revision == command.Revision && member.Epoch == command.Epoch {
				failed = common.NewMessage("Node {{node}} could not complete restoration phase {{phase}}: {{reason}}", map[string]any{"node": member.NodeID, "phase": phase, "reason": member.Error})
				break
			}
		}
		lifecycle.mu.Unlock()
		if failed != nil {
			return failed
		}
		if complete {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
