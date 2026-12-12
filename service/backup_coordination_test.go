package service

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func restoreCoordinatorFixture(t *testing.T) *DatabaseRestoreLifecycle {
	t.Helper()
	t.Setenv("BACKUP_CONTROL_URL", "")
	t.Setenv("BACKUP_NODE_ID", "executor")
	t.Setenv("BACKUP_NODE_TOKEN_FILE", "")
	t.Setenv("NODE_NAME", "")
	oldGate, oldDB := common.BusinessWork, model.DB
	oldName, oldSource, oldManual := common.NodeName, common.NodeNameSource, common.NodeNameManuallyConfigured
	oldNamespace := common.RedisNamespace()
	common.BusinessWork, model.DB = common.NewWorkGate(), nil
	t.Cleanup(func() {
		common.BusinessWork, model.DB = oldGate, oldDB
		common.NodeName, common.NodeNameSource, common.NodeNameManuallyConfigured = oldName, oldSource, oldManual
		common.ConfigureRedisNamespace("")
		if oldNamespace != "" {
			t.Fatal("test fixture inherited a live Redis namespace")
		}
	})
	lifecycle, err := NewDatabaseRestoreLifecycle(filepath.Join(t.TempDir(), "coordination"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lifecycle.Close()) })
	return lifecycle
}

func signedRestoreHeartbeat(t *testing.T, lifecycle *DatabaseRestoreLifecycle, node backupNodeState, issuedAt time.Time, nonce string) *http.Request {
	t.Helper()
	body, err := common.Marshal(node)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, backupHeartbeatPath, bytes.NewReader(body))
	issued := strconv.FormatInt(issuedAt.Unix(), 10)
	request.Header.Set(backupHeartbeatIssuedAtKey, issued)
	request.Header.Set(backupHeartbeatNonceKey, nonce)
	request.Header.Set("Authorization", backupHeartbeatAuthPrefix+hex.EncodeToString(backupHeartbeatSignature(lifecycle.token, request.Method, request.URL.EscapedPath(), issued, nonce, body)))
	return request
}

func TestRestoreCoordinatorHeartbeatRejectsInvalidProof(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset time.Duration
		mutate func(*http.Request, string)
	}{
		{name: "expired", offset: -time.Minute},
		{name: "future timestamp", offset: time.Minute},
		{name: "missing proof", mutate: func(request *http.Request, _ string) { request.Header.Del("Authorization") }},
		{name: "legacy bearer", mutate: func(request *http.Request, key string) { request.Header.Set("Authorization", "Bearer "+key) }},
		{name: "changed body", mutate: func(request *http.Request, _ string) {
			request.Body = io.NopCloser(strings.NewReader(`{"node_id":"attacker","storage_id":"other","phase":"open"}`))
		}},
		{name: "changed timestamp", mutate: func(request *http.Request, _ string) {
			issuedAt, _ := strconv.ParseInt(request.Header.Get(backupHeartbeatIssuedAtKey), 10, 64)
			request.Header.Set(backupHeartbeatIssuedAtKey, strconv.FormatInt(issuedAt-1, 10))
		}},
		{name: "changed nonce", mutate: func(request *http.Request, _ string) {
			request.Header.Set(backupHeartbeatNonceKey, strings.Repeat("b", 64))
		}},
		{name: "changed method", mutate: func(request *http.Request, _ string) { request.Method = http.MethodGet }},
		{name: "changed path", mutate: func(request *http.Request, _ string) { request.URL.Path += "/other" }},
		{name: "unsigned query", mutate: func(request *http.Request, _ string) { request.URL.RawQuery = "operation=other" }},
		{name: "ambiguous proof", mutate: func(request *http.Request, _ string) {
			request.Header.Add("Authorization", request.Header.Get("Authorization"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			lifecycle := restoreCoordinatorFixture(t)
			node := backupNodeState{NodeID: "signed-worker", StorageID: "worker-volume", Phase: "open"}
			request := signedRestoreHeartbeat(t, lifecycle, node, time.Now().Add(test.offset), strings.Repeat("a", 64))
			if test.mutate != nil {
				test.mutate(request, lifecycle.token)
			}
			response := httptest.NewRecorder()
			lifecycle.ServeHeartbeat(response, request)
			assert.Equal(t, http.StatusUnauthorized, response.Code)
			assert.NotContains(t, lifecycle.cluster.Members, node.NodeID)
			assert.NotContains(t, lifecycle.cluster.Members, "attacker")
		})
	}
}

func TestRestoreCoordinatorHeartbeatReplaySurvivesRestart(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	type observedRequest struct {
		headers http.Header
		body    []byte
	}
	observed := make(chan observedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, "cannot read test request", http.StatusBadRequest)
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		observed <- observedRequest{headers: request.Header.Clone(), body: body}
		lifecycle.ServeHeartbeat(writer, request)
	}))
	t.Cleanup(server.Close)
	participant := &DatabaseRestoreLifecycle{
		controlURL: server.URL, client: server.Client(), token: lifecycle.token,
		local: backupNodeState{NodeID: "signed-worker", StorageID: "worker-volume", Phase: "open"},
	}
	command, err := participant.heartbeat(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "open", command.Phase)
	requestData := <-observed
	assert.NotContains(t, requestData.headers.Get("Authorization"), lifecycle.token)
	assert.NotContains(t, string(requestData.body), lifecycle.token)
	request := httptest.NewRequest(http.MethodPost, backupHeartbeatPath, bytes.NewReader(requestData.body))
	request.Header = requestData.headers.Clone()
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusUnauthorized, response.Code)

	require.NoError(t, lifecycle.Close())
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	request = httptest.NewRequest(http.MethodPost, backupHeartbeatPath, bytes.NewReader(requestData.body))
	request.Header = requestData.headers.Clone()
	response = httptest.NewRecorder()
	restarted.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusUnauthorized, response.Code, "a restarted executor must still reject the same signed request")
	request = signedRestoreHeartbeat(t, restarted, participant.local, time.Now(), strings.Repeat("c", 64))
	response = httptest.NewRecorder()
	restarted.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusOK, response.Code)
}

func TestRestoreCoordinatorHeartbeatRequiresDurableReceipt(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	node := backupNodeState{NodeID: "signed-worker", StorageID: "worker-volume", Phase: "open"}
	issuedAt, nonce := time.Now(), strings.Repeat("d", 64)
	path := filepath.Join(lifecycle.dir, "members.json")
	require.NoError(t, os.Rename(path, path+".saved"))
	require.NoError(t, os.Mkdir(path, 0700))
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, signedRestoreHeartbeat(t, lifecycle, node, issuedAt, nonce))
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.NotContains(t, lifecycle.cluster.Members, node.NodeID)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(path+".saved", path))
	response = httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, signedRestoreHeartbeat(t, lifecycle, node, issuedAt, nonce))
	assert.Equal(t, http.StatusOK, response.Code, "a request that never received a durable acknowledgement can retry")
	response = httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, signedRestoreHeartbeat(t, lifecycle, node, issuedAt, nonce))
	assert.Equal(t, http.StatusUnauthorized, response.Code)
}

func TestRestoreCoordinatorHeartbeatExpiresReplayReceipts(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	nonce := strings.Repeat("e", 64)
	lifecycle.cluster.HeartbeatNonces[nonce] = time.Now().Add(-time.Minute).Unix()
	require.NoError(t, lifecycle.saveClusterLocked())
	require.NoError(t, lifecycle.Close())
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	node := backupNodeState{NodeID: "signed-worker", StorageID: "worker-volume", Phase: "open"}
	response := httptest.NewRecorder()
	restarted.ServeHeartbeat(response, signedRestoreHeartbeat(t, restarted, node, time.Now(), nonce))
	assert.Equal(t, http.StatusOK, response.Code, "an expired nonce receipt cannot block a newly signed request forever")
	response = httptest.NewRecorder()
	restarted.ServeHeartbeat(response, signedRestoreHeartbeat(t, restarted, node, time.Now(), nonce))
	assert.Equal(t, http.StatusUnauthorized, response.Code, "the fresh acknowledgement starts a new replay window")
}

func TestRestoreCoordinatorRejectsImplicitMemberRetirement(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	command := backupNodeCommand{Epoch: 1, Revision: 1, OperationID: "restore-one", Phase: "freeze"}
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 1, 1
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = command.OperationID, command.Phase
	lifecycle.cluster.Members["offline"] = backupNodeState{NodeID: "offline", StorageID: "old-volume", Phase: "open", Ready: true, LastSeenAt: 1}
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, lifecycle.waitMembers(ctx, command, "frozen"), context.Canceled)
	assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	assert.Contains(t, lifecycle.cluster.Members, "offline")
	_, _, err := common.BusinessWork.Begin(context.Background())
	assert.ErrorIs(t, err, common.ErrMaintenanceInProgress)
	assert.Error(t, lifecycle.retireNode("offline", ""))
}

func TestRestoreCoordinatorRecoversMarkerBeforeMigrations(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 4, 9
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = "crashed-restore", "reload"
	lifecycle.cluster.RedisNamespace = "deployment-4-9"
	require.NoError(t, lifecycle.saveClusterLocked())
	// The executor crashed after publishing freeze but before saving its ACK.
	require.Equal(t, "open", lifecycle.local.Phase)
	require.NoError(t, lifecycle.BeforeDatabaseStartup(context.Background()))
	assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	assert.Equal(t, "frozen", lifecycle.local.Phase)
	require.NoError(t, lifecycle.Reload(context.Background(), "crashed-restore"))
	firstNamespace := common.RedisNamespace()
	require.NotEmpty(t, firstNamespace)
	require.NoError(t, lifecycle.Reload(context.Background(), "crashed-restore"))
	assert.NotEqual(t, firstNamespace, common.RedisNamespace(), "a rollback reload must not reuse restored cache state")
	require.NoError(t, lifecycle.Resume(context.Background(), "crashed-restore"))
	require.NoError(t, lifecycle.Resume(context.Background(), "queued-but-never-frozen"))
	assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase)
	assert.ErrorIs(t, lifecycle.applyCommand(context.Background(), backupNodeCommand{Epoch: 3, Revision: 1, Phase: "open"}), common.ErrMaintenanceEpoch)
}

func TestRestoreCoordinatorResumeWaitsForRemoteAcknowledgement(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 1, 1
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = "committed", "freeze"
	lifecycle.cluster.Members["offline"] = backupNodeState{NodeID: "offline", StorageID: "participant-volume", Phase: "frozen", Ready: true}
	require.NoError(t, lifecycle.applyCommand(context.Background(), lifecycle.commandLocked()))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, lifecycle.Resume(ctx, "committed"), context.Canceled)
	assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase, "a committed database is locally available while a participant is offline")
	assert.Contains(t, lifecycle.cluster.Members, "offline")
	revision := lifecycle.cluster.Revision
	require.ErrorIs(t, lifecycle.Resume(ctx, "committed"), context.Canceled)
	assert.Equal(t, revision, lifecycle.cluster.Revision, "release retries retain the acknowledged command")

	acknowledgement := lifecycle.local
	acknowledgement.NodeID, acknowledgement.StorageID = "offline", "participant-volume"
	request := signedRestoreHeartbeat(t, lifecycle, acknowledgement, time.Now(), strings.Repeat("a", 64))
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, lifecycle.Resume(context.Background(), "committed"))
	assert.Equal(t, revision, lifecycle.cluster.Revision)
}

func TestRestoreCoordinatorRequiresFreshMemberAcknowledgement(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	command := backupNodeCommand{Epoch: 1, Revision: 4, OperationID: "restore", Phase: "open", RedisNamespace: "backup-1-3"}
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = command.Epoch, command.Revision
	lifecycle.cluster.OperationID, lifecycle.cluster.RedisNamespace = command.OperationID, command.RedisNamespace
	require.NoError(t, lifecycle.applyCommand(t.Context(), command))
	lifecycle.MarkStarted()
	peer := lifecycle.local
	peer.NodeID, peer.StorageID, peer.GatewayNode = "worker", "volume", "gateway"
	lifecycle.cluster.Members[peer.NodeID] = peer
	require.NoError(t, lifecycle.saveClusterLocked())
	require.NoError(t, lifecycle.Close())

	common.BusinessWork = common.NewWorkGate()
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	defer restarted.Close()
	require.NoError(t, restarted.BeforeDatabaseStartup(t.Context()))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, restarted.Resume(cancelled, command.OperationID), context.Canceled,
		"an open receipt from before executor restart cannot confirm a live participant")
	require.Contains(t, restarted.cluster.Members, peer.NodeID)
	response := httptest.NewRecorder()
	restarted.ServeHeartbeat(response, signedRestoreHeartbeat(t, restarted, peer, time.Now(), strings.Repeat("d", 64)))
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, restarted.Resume(cancelled, command.OperationID))
}

func TestRestoreCoordinatorRejectsConflictingNodeGenerations(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	executor := lifecycle.local
	peer := backupNodeState{NodeID: "worker", StorageID: "other-volume", GatewayNode: "peer", Phase: "open"}
	lifecycle.cluster.Members[peer.NodeID] = peer
	for i, conflict := range []backupNodeState{
		executor,
		{NodeID: "other", StorageID: peer.StorageID, Phase: "open"},
		{NodeID: peer.NodeID, StorageID: peer.StorageID, Epoch: 1, Revision: 2, Phase: "open", OperationID: "future"},
	} {
		response := httptest.NewRecorder()
		lifecycle.ServeHeartbeat(response, signedRestoreHeartbeat(t, lifecycle, conflict, time.Now(), strings.Repeat(strconv.Itoa(i), 64)))
		assert.Equal(t, http.StatusConflict, response.Code)
	}
	assert.Equal(t, peer, lifecycle.cluster.Members[peer.NodeID])
	assert.NotContains(t, lifecycle.cluster.Members, "other")

	freeze := backupNodeCommand{Epoch: 1, Revision: 1, OperationID: "restore", Phase: "freeze"}
	require.NoError(t, lifecycle.applyCommand(t.Context(), freeze))
	for _, conflict := range []backupNodeCommand{
		{Epoch: 1, Revision: 1, OperationID: "restore", Phase: "open"},
		{Epoch: 1, Revision: 2, OperationID: "wrong-operation", Phase: "reload"},
	} {
		assert.ErrorIs(t, lifecycle.applyCommand(t.Context(), conflict), common.ErrMaintenanceEpoch)
		assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	}
	require.NoError(t, lifecycle.applyCommand(t.Context(), freeze))
}

func TestRestoreCoordinatorNewNodeCannotJoinDuringFreeze(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 2, 3
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = "active", "freeze"
	newNode := backupNodeState{NodeID: "joining", StorageID: "new-storage", Phase: "open", Ready: false}
	request := signedRestoreHeartbeat(t, lifecycle, newNode, time.Now(), strings.Repeat("a", 64))
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, lifecycle.cluster.Members, "joining")
	var command backupNodeCommand
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &command))
	assert.Equal(t, "freeze", command.Phase)
	assert.Equal(t, uint64(2), command.Epoch)
}

func TestRestoreCoordinatorRetriesOnlyTheFailedCommand(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	_, done, err := common.BusinessWork.Begin(t.Context())
	require.NoError(t, err)
	defer done()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	command := backupNodeCommand{Epoch: 1, Revision: 1, OperationID: "restore", Phase: "freeze"}
	require.ErrorIs(t, lifecycle.applyCommand(cancelled, command), context.Canceled)
	require.NotEmpty(t, lifecycle.local.Error)
	open := command
	open.Phase = "open"
	require.ErrorIs(t, lifecycle.applyCommand(t.Context(), open), common.ErrMaintenanceEpoch)
	require.Equal(t, common.MaintenanceDraining, common.BusinessWork.Status().Phase)
	done()
	require.NoError(t, lifecycle.applyCommand(t.Context(), command))
	require.Empty(t, lifecycle.local.Error)
	require.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	open.Revision++
	require.NoError(t, lifecycle.applyCommand(t.Context(), open))
	require.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase)
}

func TestRestoreCoordinatorNeverPublishesRawNodeErrors(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	node := backupNodeState{NodeID: "worker", StorageID: "other-volume", Phase: "open", Error: "test-private-connection-detail"}
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, signedRestoreHeartbeat(t, lifecycle, node, time.Now(), strings.Repeat("b", 64)))
	require.Equal(t, http.StatusOK, response.Code)
	data, err := os.ReadFile(filepath.Join(lifecycle.dir, "members.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), node.Error)
	err = lifecycle.waitMembers(t.Context(), lifecycle.commandLocked(), "open")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), node.Error)
}

func TestRestoreCoordinatorRetiredIdentityCannotRejoin(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	node := backupNodeState{NodeID: "worker", StorageID: "retired-volume", GatewayNode: "worker-gateway", Phase: "open"}
	lifecycle.cluster.Members[node.NodeID] = node
	require.NoError(t, lifecycle.retireNode(node.NodeID, ""))
	assert.NotContains(t, lifecycle.cluster.Members, node.NodeID)
	assert.Contains(t, lifecycle.cluster.RetiredGateways, node.GatewayNode)
	request := signedRestoreHeartbeat(t, lifecycle, node, time.Now(), strings.Repeat("a", 64))
	response := httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code)
	request = signedRestoreHeartbeat(t, lifecycle, node, time.Now(), strings.Repeat("b", 64))
	request.Header.Del("Authorization")
	response = httptest.NewRecorder()
	lifecycle.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusUnauthorized, response.Code)
}

func TestRestoreCoordinatorStartupFollowerAcknowledgesReloadWithoutDatabase(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	command := backupNodeCommand{Epoch: 2, Revision: 5, OperationID: "interrupted", Phase: "reload", RedisNamespace: "test-deployment-2-5"}
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	assert.Equal(t, "reloaded", lifecycle.local.Phase)
	assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	assert.Equal(t, "new-api:deployment:test-deployment-2-5:", common.RedisNamespace())
}

func TestRestoreCoordinatorChecksRecoveryBeforeServingCommands(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	lifecycle.cluster.OperationID = "restore"
	for _, tc := range []struct {
		command, phase, id string
		allowed            bool
	}{
		{"open", "", "", true},
		{"open", "queued", "next", true},
		{"freeze", "draining", "restore", true},
		{"close", "frozen", "restore", true},
		{"freeze", "restoring", "restore", true}, // pre-upgrade network backup
		{"reload", "rolling_back", "restore", true},
		{"reload", "committed", "restore", true},
		{"open", "rollback_committed", "restore", true},
		{"open", "restoring", "restore", false},
		{"open", "rolling_back", "restore", false},
		{"close", "restoring", "other", false},
		{"freeze", "completed", "restore", false},
		{"close", "committed", "restore", false},
		{"reload", "frozen", "restore", false},
		{"reload", "", "", false},
		{"open", "unknown", "restore", false},
	} {
		lifecycle.cluster.Phase = tc.command
		assert.Equal(t, tc.allowed, lifecycle.CheckRecovery(tc.id, tc.phase) == nil, "%+v", tc)
	}
}

func TestRestoreCoordinatorOverwriteRequiresMatchingFenceOnEveryEngine(t *testing.T) {
	oldType := common.MainDatabaseType()
	t.Cleanup(func() { common.SetMainDatabaseType(oldType) })
	for _, engine := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(engine), func(t *testing.T) {
			lifecycle := restoreCoordinatorFixture(t)
			common.SetMainDatabaseType(engine)
			require.ErrorIs(t, lifecycle.PrepareOverwrite(t.Context(), "another"), common.ErrMaintenanceEpoch)
			lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 1, 1
			lifecycle.cluster.OperationID, lifecycle.cluster.Phase = "restore", "freeze"
			require.NoError(t, lifecycle.applyCommand(t.Context(), lifecycle.commandLocked()))
			require.ErrorIs(t, lifecycle.PrepareOverwrite(t.Context(), "another"), common.ErrMaintenanceEpoch)
			require.NoError(t, lifecycle.Reload(t.Context(), "restore"))
			// A participant may still be handling the previous reload. Its old
			// phase cannot authorize rollback, including on a network database.
			peer := lifecycle.local
			peer.NodeID, peer.StorageID = "peer", "peer-volume"
			lifecycle.cluster.Members[peer.NodeID] = peer
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, lifecycle.PrepareOverwrite(cancelled, "restore"), context.Canceled)
			assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
		})
	}
}

func TestRestoreCoordinatorClosesParticipantsBeforeOverwrite(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	oldType := common.MainDatabaseType()
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetMainDatabaseType(oldType) })
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = 1, 1
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = "overwrite", "freeze"
	require.NoError(t, lifecycle.applyCommand(context.Background(), lifecycle.commandLocked()))
	require.NoError(t, lifecycle.PrepareOverwrite(context.Background(), "overwrite"))
	assert.Equal(t, "closed", lifecycle.local.Phase)
	assert.Equal(t, "close", lifecycle.cluster.Phase)
	assert.Equal(t, common.MaintenanceFrozen, common.BusinessWork.Status().Phase)
	require.NoError(t, lifecycle.Reload(context.Background(), "overwrite"))
	assert.Equal(t, "reloaded", lifecycle.local.Phase)
	require.NoError(t, lifecycle.PrepareOverwrite(context.Background(), "overwrite"))
	assert.Equal(t, "closed", lifecycle.local.Phase, "rollback closes newly reopened participant handles again")
	require.NoError(t, lifecycle.Resume(context.Background(), "overwrite"))
	assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase)
}

func TestRestoreCoordinatorRetirementCLIRequiresStoppedExecutor(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	t.Setenv("DATABASE_BACKUP_DIR", filepath.Dir(lifecycle.dir))
	lifecycle.cluster.Members["worker"] = backupNodeState{NodeID: "worker", StorageID: "retired-storage", GatewayNode: "worker-gateway", Phase: "open"}
	require.NoError(t, lifecycle.saveClusterLocked())
	var output bytes.Buffer
	assert.Equal(t, 2, RunBackupCoordinationCLI([]string{"retire-node", "--node-id", "worker"}, &output, &output))
	assert.Equal(t, 1, RunBackupCoordinationCLI([]string{"retire-node", "--node-id", "worker", "--confirm-stopped"}, &output, &output))
	require.NoError(t, lifecycle.Close())
	require.Equal(t, 0, RunBackupCoordinationCLI([]string{"retire-node", "--node-id", "worker", "--confirm-stopped"}, &output, &output))
	opened, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	defer opened.Close()
	assert.True(t, opened.cluster.RetiredStorage["retired-storage"])
	assert.NotContains(t, opened.cluster.Members, "worker")
}

func TestRestoreCoordinatorRequiresOriginalNodeAndMembership(t *testing.T) {
	for _, damaged := range []string{"missing node", "missing membership", "empty membership", "wrong local volume", "executor used as participant", "unknown node phase", "unknown cluster phase", "empty member identity"} {
		t.Run(damaged, func(t *testing.T) {
			lifecycle := restoreCoordinatorFixture(t)
			require.NoError(t, lifecycle.Close())
			nodePath := filepath.Join(lifecycle.dir, "node.json")
			memberPath := filepath.Join(lifecycle.dir, "members.json")
			switch damaged {
			case "missing node":
				require.NoError(t, os.Remove(nodePath))
			case "missing membership":
				require.NoError(t, os.Remove(memberPath))
			case "empty membership":
				require.NoError(t, os.WriteFile(memberPath, []byte("{}"), 0600))
			case "wrong local volume":
				lifecycle.local.StorageID = "other-volume"
				require.NoError(t, lifecycle.saveLocalLocked())
			case "executor used as participant":
				t.Setenv("BACKUP_CONTROL_URL", "http://127.0.0.1:18080")
				t.Setenv("BACKUP_NODE_TOKEN_FILE", filepath.Join(lifecycle.dir, "node-token"))
			case "unknown node phase":
				lifecycle.local.Phase = ""
				require.NoError(t, lifecycle.saveLocalLocked())
			case "unknown cluster phase":
				lifecycle.cluster.Phase = ""
				require.NoError(t, lifecycle.saveClusterLocked())
			case "empty member identity":
				lifecycle.cluster.Members["damaged"] = backupNodeState{}
				require.NoError(t, lifecycle.saveClusterLocked())
			}
			nodeBefore, nodeErr := os.ReadFile(nodePath)
			membersBefore, membersErr := os.ReadFile(memberPath)
			restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
			if restarted != nil {
				require.NoError(t, restarted.Close())
			}
			assert.Error(t, err)
			nodeAfter, err := os.ReadFile(nodePath)
			assert.Equal(t, os.IsNotExist(nodeErr), os.IsNotExist(err))
			assert.Equal(t, nodeBefore, nodeAfter)
			membersAfter, err := os.ReadFile(memberPath)
			assert.Equal(t, os.IsNotExist(membersErr), os.IsNotExist(err))
			assert.Equal(t, membersBefore, membersAfter)
		})
	}
}

func TestRestoreCoordinatorMissingSigningKeyPreservesMembershipAndHealthyStartup(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	lifecycle.cluster.Members["member"] = backupNodeState{NodeID: "member", StorageID: "original-volume", Phase: "open"}
	require.NoError(t, lifecycle.saveClusterLocked())
	require.NoError(t, lifecycle.Close())
	path := filepath.Join(lifecycle.dir, "node-token")
	require.NoError(t, os.Remove(path))
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	defer restarted.Close()
	assert.NoFileExists(t, path)
	assert.Contains(t, restarted.cluster.Members, "member")
	require.NoError(t, restarted.BeforeDatabaseStartup(t.Context()))
	assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase)
	request := signedRestoreHeartbeat(t, lifecycle, lifecycle.cluster.Members["member"], time.Now(), strings.Repeat("3", 64))
	result := httptest.NewRecorder()
	restarted.ServeHeartbeat(result, request)
	assert.Equal(t, http.StatusServiceUnavailable, result.Code)
	if restarted.token == "" {
		assert.ErrorContains(t, restarted.Ready(t.Context()), "coordination is unavailable")
	}
}

func TestRestoreCoordinatorDrainsConfiguredLogConnection(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			oldGate, oldDB, oldLog := common.BusinessWork, model.DB, model.LOG_DB
			oldType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			oldPath, oldMaster := common.SQLitePath, common.IsMasterNode
			common.BusinessWork, common.IsMasterNode = common.NewWorkGate(), false
			t.Cleanup(func() {
				common.BusinessWork, model.DB, model.LOG_DB = oldGate, oldDB, oldLog
				common.SQLitePath, common.IsMasterNode = oldPath, oldMaster
				common.SetDatabaseTypes(oldType, oldLogType)
			})
			dsn := "local"
			if engine == "sqlite" {
				common.SQLitePath = filepath.Join(t.TempDir(), "main.sqlite") + "?_pragma=journal_mode(WAL)"
			} else {
				dsn = os.Getenv("TEST_BACKUP_" + strings.ToUpper(engine) + "_DSN")
				if dsn == "" {
					t.Skip("requires a disposable backup validation " + engine + " database")
				}
			}
			t.Setenv("SQL_DSN", dsn)
			t.Setenv("LOG_SQL_DSN", dsn)
			require.NoError(t, model.OpenMainDatabase())
			require.NoError(t, model.InitLogDB())
			t.Cleanup(func() { require.NoError(t, model.CloseDB()) })
			if engine != "sqlite" {
				q := "SELECT DATABASE()"
				if engine == "postgres" {
					q = "SELECT current_database()"
				}
				var name string
				require.NoError(t, model.DB.Raw(q).Scan(&name).Error)
				require.True(t, strings.HasPrefix(name, "backup_validation") || strings.HasPrefix(name, "newapi_backup_"))
			}
			require.NoError(t, model.DB.Exec("CREATE TABLE backup_log_fence_test (id INTEGER PRIMARY KEY)").Error)
			t.Cleanup(func() { require.NoError(t, model.DB.Exec("DROP TABLE backup_log_fence_test").Error) })
			defer common.BusinessWork.Resume(1)
			pool, err := model.LOG_DB.DB()
			require.NoError(t, err)
			conn, err := pool.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, common.BusinessWork.HoldOnStartup(1))
			assert.Error(t, model.CheckMainDatabaseDrained(), "a checked-out log connection prevents the frozen acknowledgement")
			require.NoError(t, conn.Close())
			require.NoError(t, model.CheckMainDatabaseDrained())
			assert.ErrorIs(t, model.LOG_DB.Exec("INSERT INTO backup_log_fence_test VALUES (1)").Error, common.ErrMaintenanceInProgress)
			require.NoError(t, model.ReopenMainDatabase(common.MaintenanceContext(t.Context())))
			require.NoError(t, common.BusinessWork.Resume(1))
			require.NoError(t, model.LOG_DB.Exec("INSERT INTO backup_log_fence_test VALUES (1)").Error)
			var count int
			require.NoError(t, model.DB.Raw("SELECT COUNT(*) FROM backup_log_fence_test").Scan(&count).Error)
			assert.Equal(t, 1, count)
		})
	}
}

func TestRestoreCoordinatorSQLiteFollowerClosesAndReopensReplacedFile(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	t.Setenv("SQL_DSN", "")
	t.Setenv("LOG_SQL_DSN", "local")
	oldLog := model.LOG_DB
	oldPath, oldMaster := common.SQLitePath, common.IsMasterNode
	oldType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	path := filepath.Join(t.TempDir(), "primary.sqlite")
	common.SQLitePath, common.IsMasterNode = path+"?_pragma=journal_mode(WAL)", false
	t.Cleanup(func() {
		require.NoError(t, model.CloseDB())
		model.LOG_DB = oldLog
		common.SQLitePath, common.IsMasterNode = oldPath, oldMaster
		common.SetDatabaseTypes(oldType, oldLogType)
	})
	require.NoError(t, model.InitDB())
	require.NoError(t, model.InitLogDB())
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.UserSession{}, &model.AuthFlow{}, &model.SystemTask{}, &model.SystemTaskLock{}))
	user := model.User{Username: "before-overwrite", Password: "unused", AffCode: "before-overwrite", Quota: 40}
	require.NoError(t, model.DB.Create(&user).Error)
	archive := filepath.Join(filepath.Dir(path), "snapshot.sqlite")
	require.NoError(t, model.DB.Exec("VACUUM INTO ?", archive).Error)
	require.NoError(t, model.LOG_DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 90).Error)
	lifecycle.controlURL = "https://executor.invalid"
	command := backupNodeCommand{Epoch: 1, Revision: 1, OperationID: "sqlite-abort", Phase: "freeze"}
	require.NoError(t, lifecycle.applyCommand(t.Context(), command))
	command.Phase, command.Revision = "close", 2
	dir := lifecycle.dir
	lifecycle.dir = filepath.Join(dir, "unwritable")
	require.Error(t, lifecycle.applyCommand(t.Context(), command))
	lifecycle.dir = dir
	command.Phase, command.Revision = "open", 3
	require.NoError(t, lifecycle.applyCommand(t.Context(), command))
	require.NoError(t, model.LOG_DB.First(&user, user.Id).Error, "a failed close acknowledgement must not strand the pool")
	require.Equal(t, 90, user.Quota)
	command = backupNodeCommand{Epoch: 2, Revision: 4, OperationID: "sqlite-overwrite", Phase: "freeze"}
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	command.Phase, command.Revision = "close", 5
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	pool, err := model.DB.DB()
	require.NoError(t, err)
	require.Error(t, pool.Ping())
	logPool, err := model.LOG_DB.DB()
	require.NoError(t, err)
	require.Error(t, logPool.Ping())
	require.NoError(t, os.Rename(archive, path))
	command.Phase, command.Revision, command.RedisNamespace = "reload", 6, "sqlite-replaced-2-6"
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	command.Phase, command.Revision = "open", 7
	require.NoError(t, lifecycle.applyCommand(context.Background(), command))
	require.NoError(t, model.LOG_DB.First(&user, user.Id).Error)
	assert.Equal(t, 40, user.Quota)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 41).Error)
}

func TestRestoreCoordinatorMissingKeyKeepsUnfinishedRestoreFenced(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	command := backupNodeCommand{Epoch: 1, Revision: 1, OperationID: "pending-restore", Phase: "freeze"}
	lifecycle.cluster.Epoch, lifecycle.cluster.Revision = command.Epoch, command.Revision
	lifecycle.cluster.OperationID, lifecycle.cluster.Phase = command.OperationID, command.Phase
	require.NoError(t, lifecycle.saveClusterLocked())
	require.NoError(t, lifecycle.applyCommand(t.Context(), command))
	require.NoError(t, lifecycle.Close())
	require.NoError(t, os.Remove(filepath.Join(lifecycle.dir, "node-token")))
	common.BusinessWork = common.NewWorkGate()
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	defer restarted.Close()
	require.NoError(t, restarted.BeforeDatabaseStartup(t.Context()))
	_, _, err = common.BusinessWork.Begin(t.Context())
	assert.ErrorIs(t, err, common.ErrMaintenanceInProgress)
	// An empty-key HMAC must never become a usable node credential.
	node := backupNodeState{NodeID: "unsigned-member", StorageID: "other-volume", Phase: "open"}
	request := signedRestoreHeartbeat(t, restarted, node, time.Now(), strings.Repeat("4", 64))
	response := httptest.NewRecorder()
	restarted.ServeHeartbeat(response, request)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.NotContains(t, restarted.cluster.Members, node.NodeID)
	assert.NoFileExists(t, filepath.Join(lifecycle.dir, "node-token"))
}

type stoppingBackupTransport struct {
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
}

func (transport *stoppingBackupTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	close(transport.started)
	<-request.Context().Done()
	close(transport.canceled)
	<-transport.release
	return nil, request.Context().Err()
}

func TestRestoreCoordinatorCloseRetainsVolumeUntilPollingStops(t *testing.T) {
	lifecycle := restoreCoordinatorFixture(t)
	transport := &stoppingBackupTransport{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	defer func() {
		select {
		case <-transport.release:
		default:
			close(transport.release)
		}
	}()
	lifecycle.controlURL = "http://127.0.0.1:1"
	lifecycle.client = &http.Client{Transport: transport}
	lifecycle.Start(t.Context())
	<-transport.started
	closed := make(chan error, 1)
	go func() { closed <- lifecycle.Close() }()
	select {
	case <-transport.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the coordinator did not cancel its outstanding heartbeat")
	}
	restarted, err := NewDatabaseRestoreLifecycle(lifecycle.dir)
	assert.ErrorContains(t, err, "already used by another process")
	if restarted != nil {
		_ = restarted.Close()
	}
	close(transport.release)
	require.NoError(t, <-closed)
	restarted, err = NewDatabaseRestoreLifecycle(lifecycle.dir)
	require.NoError(t, err)
	require.NoError(t, restarted.BeforeDatabaseStartup(t.Context()))
	require.NoError(t, restarted.Close())
}
