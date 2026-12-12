package databasebackup

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type backupTestEngine struct {
	data         []byte
	fingerprint  string
	probeError   error
	exports      int
	restores     int
	validations  int
	restoreError bool
}

func (e *backupTestEngine) Probe(context.Context) (DatabaseInfo, error) {
	if e.probeError != nil {
		return DatabaseInfo{}, e.probeError
	}
	fingerprint := e.fingerprint
	if fingerprint == "" {
		fingerprint = strings.Repeat("a", 64)
	}
	return DatabaseInfo{Engine: "sqlite", Name: "test-main", Version: "3.50.4", Supported: true, Fingerprint: fingerprint}, nil
}
func (e *backupTestEngine) Export(_ context.Context, path string) (ArchiveInfo, error) {
	e.exports++
	err := os.WriteFile(path, e.data, 0600)
	hash := sha256.Sum256(e.data)
	return ArchiveInfo{SnapshotAt: time.Now().Unix(), Size: int64(len(e.data)), SHA256: hex.EncodeToString(hash[:]), Format: "sqlite-v1", ToolVersion: "test"}, err
}
func (e *backupTestEngine) ValidateArchive(ctx context.Context, path string, manifest Manifest) error {
	e.validations++
	return verifyLocal(ctx, path, manifest)
}
func (e *backupTestEngine) Restore(context.Context, string, Manifest, string) error {
	e.restores++
	if e.restoreError && e.restores == 1 {
		return errors.New("Injected restore failure")
	}
	return nil
}
func (e *backupTestEngine) VerifyPostRestore(context.Context) error { return nil }

type backupTestLifecycle struct {
	frozen, resumed, reloaded int
	reloadFailures            int
	drainFailure              bool
	resumeFailure             bool
	useGate                   bool
}

func (*backupTestLifecycle) Ready(context.Context) error { return nil }
func (l *backupTestLifecycle) Freeze(ctx context.Context, _ string) error {
	l.frozen++
	if l.drainFailure {
		return errors.New("Injected drain failure")
	}
	if !l.useGate {
		return nil
	}
	epoch := common.BusinessWork.Status().Epoch + 1
	if err := common.BusinessWork.Pause(epoch); err != nil {
		return err
	}
	if err := common.BusinessWork.Drain(ctx, epoch); err != nil {
		return err
	}
	return common.BusinessWork.Freeze(epoch)
}
func (l *backupTestLifecycle) Reload(context.Context, string) error {
	l.reloaded++
	if l.reloaded <= l.reloadFailures {
		return errors.New("Failed to load plugins")
	}
	return nil
}
func (l *backupTestLifecycle) Resume(context.Context, string) error {
	l.resumed++
	if l.resumeFailure {
		return context.DeadlineExceeded
	}
	if l.useGate {
		return common.BusinessWork.Resume(common.BusinessWork.Status().Epoch)
	}
	return nil
}

type backupTestRemote struct {
	namespace                 string
	objects                   map[string]Manifest
	content                   map[string][]byte
	removed                   []string
	multipart                 []multipartObject
	aborted                   []string
	calls, downloads, uploads int
	bucketCalls               int
	bucketExtraBytes          int64
	bucketUsageError          error
	uploadError               bool
	uploadResponseLost        bool
	listError                 bool
	manifestDeleteError       bool
	manifestWriteError        bool
	abortError                bool
	afterDownload             func()
	afterUpload               func(Manifest)
	afterList                 func()
	afterDelete               func()
	afterBucketUsage          func(context.Context)
	guard                     func() error
}

func (*backupTestRemote) Close() {}

func (r *backupTestRemote) List(context.Context) (inventory, error) {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return inventory{}, err
		}
	}
	r.calls++
	if r.afterList != nil {
		defer r.afterList()
	}
	if r.listError {
		return inventory{}, errors.New("Injected list failure")
	}
	inv := inventory{Namespace: r.namespace, Backups: []Backup{}, Multipart: slices.Clone(r.multipart), manifests: make(map[string]listedManifest)}
	for _, part := range inv.Multipart {
		inv.UsedBytes += part.Size
	}
	for _, m := range r.objects {
		inv.manifests[m.ID] = listedManifest{manifest: m}
		if _, ok := r.content[m.ID]; !ok {
			inv.OrphanManifests = append(inv.OrphanManifests, m)
			continue
		}
		size := int64(len(r.content[m.ID]))
		inv.UsedBytes += size
		inv.Backups = append(inv.Backups, Backup{Manifest: m, ActualSize: size, Restorable: m.VerifiedAt > 0 && size == m.Size})
	}
	slices.SortFunc(inv.Backups, func(a, b Backup) int {
		if a.SnapshotAt > b.SnapshotAt {
			return -1
		}
		if a.SnapshotAt < b.SnapshotAt {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return inv, nil
}
func (r *backupTestRemote) BucketUsage(ctx context.Context) (int64, error) {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return 0, err
		}
	}
	r.calls++
	r.bucketCalls++
	if r.afterBucketUsage != nil {
		defer r.afterBucketUsage(ctx)
	}
	if r.bucketUsageError != nil {
		return 0, r.bucketUsageError
	}
	used := r.bucketExtraBytes
	for _, content := range r.content {
		used += int64(len(content))
	}
	for _, part := range r.multipart {
		used += part.Size
	}
	return used, nil
}
func (r *backupTestRemote) Upload(_ context.Context, m Manifest, path string) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	r.calls++
	r.uploads++
	if r.uploadError {
		return errors.New("Injected upload failure")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	r.objects[m.ID] = m
	r.content[m.ID] = data
	if r.afterUpload != nil {
		r.afterUpload(m)
	}
	if r.uploadResponseLost {
		return errors.New("Injected lost upload response")
	}
	return nil
}
func (r *backupTestRemote) Verify(_ context.Context, m Manifest) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	r.calls++
	data, ok := r.content[m.ID]
	if !ok {
		return errors.New("Missing test object")
	}
	hash := sha256.Sum256(data)
	if hex.EncodeToString(hash[:]) != m.SHA256 || int64(len(data)) != m.Size {
		return ErrBackupChecksum
	}
	return nil
}
func (r *backupTestRemote) Download(ctx context.Context, m Manifest, path string) error {
	r.downloads++
	if r.afterDownload != nil {
		defer r.afterDownload()
	}
	if err := r.Verify(ctx, m); err != nil {
		return err
	}
	if err := os.WriteFile(path, r.content[m.ID], 0600); err != nil {
		return err
	}
	return nil
}
func (r *backupTestRemote) Delete(_ context.Context, m Manifest) (deleteResult, error) {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return deleteResult{}, err
		}
	}
	r.calls++
	if r.afterDelete != nil {
		defer r.afterDelete()
	}
	r.removed = append(r.removed, m.ID)
	delete(r.content, m.ID)
	if r.manifestDeleteError {
		return deleteResult{ArchiveDeleted: true}, errors.New("Injected manifest deletion failure")
	}
	delete(r.objects, m.ID)
	return deleteResult{ArchiveDeleted: true, ManifestDeleted: true}, nil
}
func (r *backupTestRemote) DeleteManifest(_ context.Context, m Manifest) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	if r.manifestDeleteError {
		return errors.New("Injected manifest deletion failure")
	}
	if r.afterDelete != nil {
		defer r.afterDelete()
	}
	delete(r.objects, m.ID)
	return nil
}
func (r *backupTestRemote) PutManifest(_ context.Context, m Manifest) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	r.calls++
	if r.manifestWriteError {
		return errors.New("Injected manifest write failure")
	}
	r.objects[m.ID] = m
	return nil
}
func (r *backupTestRemote) Test(context.Context) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	r.calls++
	return nil
}
func (r *backupTestRemote) Buckets(context.Context) ([]string, bool, error) {
	r.calls++
	return nil, true, nil
}
func (r *backupTestRemote) Abort(_ context.Context, part multipartObject) error {
	if r.guard != nil {
		if err := r.guard(); err != nil {
			return err
		}
	}
	r.calls++
	if r.abortError {
		return errors.New("Injected multipart abort failure")
	}
	r.aborted = append(r.aborted, part.ID)
	r.multipart = slices.DeleteFunc(r.multipart, func(item multipartObject) bool { return item.ID == part.ID })
	return nil
}

func newBackupManagerFixture(t *testing.T) (*Manager, *backupTestEngine, *backupTestRemote) {
	t.Helper()
	engine := &backupTestEngine{data: []byte("new")}
	manager, err := NewManager(t.TempDir(), engine, &backupTestLifecycle{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	state, err := manager.store.read()
	require.NoError(t, err)
	storage := &backupTestRemote{namespace: state.DeploymentID, objects: map[string]Manifest{}, content: map[string][]byte{}}
	manager.remoteFactory = func(_ Config, _ string, guard func() error) (remote, error) {
		storage.guard = guard
		return storage, nil
	}
	require.NoError(t, manager.store.update(func(state *controlState) error {
		state.Config = Config{Enabled: true, AccountID: strings.Repeat("a", 32), Bucket: "test-bucket", AccessKeyID: "test-access", SecretAccessKey: "test-secret", Prefix: "new-api/test", CapacityBytes: 100, DailyLimit: 5, IntervalSeconds: 21600, Timezone: "Asia/Shanghai", Revision: 1}
		return nil
	}))
	return manager, engine, storage
}

func backupProjectionFixture(t *testing.T) {
	t.Helper()
	db, _ := engineFixture(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
}

func fixtureConfig(m *Manager) (Config, error) {
	state, err := m.store.read()
	return state.Config, err
}

func retainFixture(t *testing.T, manager *Manager, path string, manifest Manifest) {
	t.Helper()
	config, err := fixtureConfig(manager)
	require.NoError(t, err)
	require.NoError(t, manager.promoteLocal(t.Context(), path, manifest, config))
}

func addCloudFixture(r *backupTestRemote, data string, snapshot int64) Manifest {
	digest := sha256.Sum256([]byte(data))
	m := Manifest{ID: uuid.NewString(), DeploymentID: r.namespace, Engine: "sqlite", DatabaseName: "test-main", DatabaseVersion: "3.50.4", ToolVersion: "test", ArchiveVersion: 1, ArchiveFormat: "sqlite-v1", SnapshotAt: snapshot, UploadedAt: snapshot + 1, VerifiedAt: snapshot + 2, Size: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	r.objects[m.ID] = m
	r.content[m.ID] = []byte(data)
	return m
}

func TestR2JurisdictionsUseOfficialEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name         string
		jurisdiction string
		endpoint     string
	}{
		{"default", "", "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com"},
		{"European Union", "eu", "https://0123456789abcdef0123456789abcdef.eu.r2.cloudflarestorage.com"},
		{"United States", "us", "https://0123456789abcdef0123456789abcdef.us.r2.cloudflarestorage.com"},
		{"FedRAMP", "fedramp", "https://0123456789abcdef0123456789abcdef.fedramp.r2.cloudflarestorage.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, _, _ := newBackupManagerFixture(t)
			config, err := fixtureConfig(manager)
			require.NoError(t, err)
			config.AccountID = "0123456789abcdef0123456789abcdef"
			config.Jurisdiction = tc.jurisdiction
			config, err = manager.SaveConfig(ConfigInput{Config: config})
			require.NoError(t, err)
			manager.remoteFactory = newR2
			storage, err := manager.testRemote(ConfigInput{Config: config}, true)
			require.NoError(t, err)
			options := storage.(*r2Remote).client.Options()
			require.NotNil(t, options.BaseEndpoint)
			assert.Equal(t, tc.endpoint, *options.BaseEndpoint)
			assert.Equal(t, "auto", options.Region)
		})
	}
	t.Run("unsupported jurisdiction", func(t *testing.T) {
		manager, _, _ := newBackupManagerFixture(t)
		config, err := fixtureConfig(manager)
		require.NoError(t, err)
		config.Jurisdiction = "unsupported"
		_, err = manager.SaveConfig(ConfigInput{Config: config})
		require.EqualError(t, err, "Invalid R2 jurisdiction")
		manager.remoteFactory = newR2
		_, err = manager.testRemote(ConfigInput{Config: config}, true)
		require.EqualError(t, err, "Invalid R2 jurisdiction")
	})
}

func TestManualInventoryUsesOnlyReadRequestsWithoutCreatingNamespace(t *testing.T) {
	for _, markerExists := range []bool{false, true} {
		t.Run(strconv.FormatBool(markerExists), func(t *testing.T) {
			m, _, fixtureRemote := newBackupManagerFixture(t)
			manifest := addCloudFixture(fixtureRemote, "archive", time.Now().Add(-time.Hour).Unix())
			metadata, err := common.Marshal(manifest)
			require.NoError(t, err)
			marker, err := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": fixtureRemote.namespace})
			require.NoError(t, err)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				state.Config.CapacityBytes, state.Config.DailyLimit = 0, 0
				return nil
			}))
			var mutations, metadataReads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/xml")
				if request.Method != http.MethodGet && request.Method != http.MethodHead {
					mutations.Add(1)
					writer.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(writer, "<Error><Code>AccessDenied</Code></Error>")
					return
				}
				switch {
				case strings.HasSuffix(request.URL.Path, "/namespace.json"):
					if !markerExists {
						writer.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(writer, "<Error><Code>NoSuchKey</Code></Error>")
						return
					}
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write(marker)
				case request.URL.Query().Get("list-type") == "2":
					key := "new-api/test/archives/" + manifest.ID
					_, _ = io.WriteString(writer, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>"+key+".archive</Key><Size>7</Size></Contents><Contents><Key>"+key+".json</Key><Size>"+strconv.Itoa(len(metadata))+"</Size></Contents></ListBucketResult>")
				case request.URL.Query().Has("uploads"):
					_, _ = io.WriteString(writer, "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated></ListMultipartUploadsResult>")
				case strings.HasSuffix(request.URL.Path, "/"+manifest.ID+".json"):
					metadataReads.Add(1)
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write(metadata)
				default:
					writer.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(writer, "<Error><Code>NoSuchKey</Code></Error>")
				}
			}))
			t.Cleanup(server.Close)
			m.remoteFactory = func(config Config, deploymentID string, guard func() error) (remote, error) {
				storage, err := newR2(config, deploymentID, guard)
				if err != nil {
					return nil, err
				}
				r := storage.(*r2Remote)
				options := r.client.Options()
				options.BaseEndpoint = aws.String(server.URL)
				options.HTTPClient = &http.Client{Transport: guardedTransport{base: server.Client().Transport, guard: guard}}
				r.client = s3.New(options)
				return r, nil
			}
			task, err := m.Enqueue(context.Background(), TaskInventory, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "succeeded", finished.Status, finished.Error)
			assert.Zero(t, mutations.Load(), "history refresh must not initialize or modify remote objects")
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, int64(7), state.UsedBytes, "objects still consume capacity when their namespace cannot be confirmed")
			assert.True(t, state.BucketUsageKnown)
			assert.Equal(t, int64(7+len(metadata)), state.BucketUsedBytes, "whole-bucket usage includes backup metadata")
			require.Len(t, state.Backups, 1)
			assert.Equal(t, markerExists, state.Backups[0].Restorable)
			if markerExists {
				assert.EqualValues(t, 1, metadataReads.Load())
			} else {
				assert.Zero(t, metadataReads.Load(), "a missing namespace already rules out ownership")
			}
		})
	}
}

func TestR2BucketUsagePagesAllObjectsAndMultipartParts(t *testing.T) {
	var requests []string
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, http.MethodGet, request.Method)
		assert.True(t, request.URL.Path == "/test-bucket" || strings.HasPrefix(request.URL.Path, "/test-bucket/"), "usage must not require account-wide bucket listing")
		query := request.URL.Query()
		assert.False(t, query.Has("prefix"), "other prefixes and unrelated files must be counted")
		assert.False(t, query.Has("delimiter"))
		writer.Header().Set("Content-Type", "application/xml")
		switch {
		case query.Get("list-type") == "2":
			token := query.Get("continuation-token")
			requests = append(requests, "objects:"+token)
			if token == "" {
				_, _ = io.WriteString(writer, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>objects-2</NextContinuationToken><Contents><Key>external/photos.jpg</Key><Size>11</Size></Contents><Contents><Key>new-api/test/namespace.json</Key><Size>13</Size></Contents></ListBucketResult>")
			} else {
				assert.Equal(t, "objects-2", token)
				_, _ = io.WriteString(writer, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>other-deployment/archives/backup.archive</Key><Size>17</Size></Contents></ListBucketResult>")
			}
		case query.Has("uploads"):
			marker := query.Get("key-marker")
			requests = append(requests, "uploads:"+marker)
			if marker == "" {
				_, _ = io.WriteString(writer, "<ListMultipartUploadsResult><IsTruncated>true</IsTruncated><NextKeyMarker>media/draft.bin</NextKeyMarker><NextUploadIdMarker>upload-1</NextUploadIdMarker><Upload><Key>media/draft.bin</Key><UploadId>upload-1</UploadId></Upload></ListMultipartUploadsResult>")
			} else {
				assert.Equal(t, "media/draft.bin", marker)
				assert.Equal(t, "upload-1", query.Get("upload-id-marker"))
				_, _ = io.WriteString(writer, "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated><Upload><Key>new-api/another-prefix/upload.json</Key><UploadId>upload-2</UploadId></Upload></ListMultipartUploadsResult>")
			}
		case query.Get("uploadId") == "upload-1":
			assert.Equal(t, "/test-bucket/media/draft.bin", request.URL.Path)
			marker := query.Get("part-number-marker")
			requests = append(requests, "parts:upload-1:"+marker)
			if marker == "" {
				_, _ = io.WriteString(writer, "<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>1</NextPartNumberMarker><Part><PartNumber>1</PartNumber><Size>19</Size></Part></ListPartsResult>")
			} else {
				assert.Equal(t, "1", marker)
				_, _ = io.WriteString(writer, "<ListPartsResult><IsTruncated>false</IsTruncated><Part><PartNumber>2</PartNumber><Size>23</Size></Part></ListPartsResult>")
			}
		case query.Get("uploadId") == "upload-2":
			assert.Equal(t, "/test-bucket/new-api/another-prefix/upload.json", request.URL.Path)
			requests = append(requests, "parts:upload-2")
			_, _ = io.WriteString(writer, "<ListPartsResult><IsTruncated>false</IsTruncated><Part><PartNumber>1</PartNumber><Size>29</Size></Part></ListPartsResult>")
		default:
			t.Errorf("unexpected usage request: %s", request.URL.Path)
			writer.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	storage, err := newR2(Config{AccountID: strings.Repeat("a", 32), Bucket: "test-bucket", Prefix: "new-api/test", AccessKeyID: "test-access", SecretAccessKey: "test-secret"}, uuid.NewString(), nil)
	require.NoError(t, err)
	r := storage.(*r2Remote)
	options := r.client.Options()
	options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
	r.client = s3.New(options)
	used, err := r.BucketUsage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(112), used)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"objects:", "objects:objects-2", "uploads:", "parts:upload-1:", "parts:upload-1:1", "uploads:media/draft.bin", "parts:upload-2"}, requests)
}

func TestR2InventoryTracksManifestAndArchiveChangesWithinTask(t *testing.T) {
	m, _, fixture := newBackupManagerFixture(t)
	manifest := addCloudFixture(fixture, "archive", time.Now().Unix())
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	base := config.Prefix + "/archives/" + manifest.ID
	steps := []struct {
		name, listedTag, readTag string
		size                     int64
		verified, otherNamespace bool
		restorable, changed      bool
	}{
		{"initial read", `"one"`, `"one"`, 7, true, false, true, false},
		{"archive shrinks", `"one"`, `"one"`, 0, true, false, false, false},
		{"manifest loses verification", `"two"`, `"two"`, 7, false, false, false, false},
		{"namespace replaced", `"two"`, `"two"`, 7, false, true, false, false},
		{"untagged manifest", "", "", 7, true, false, true, false},
		{"untagged manifest changes", "", "", 7, false, false, false, false},
		{"weak validator", `W/"one"`, `W/"one"`, 7, true, false, true, false},
		{"weak validator reused", `W/"one"`, `W/"one"`, 7, false, false, false, false},
		{"manifest changes between list and get", `"three"`, `"four"`, 7, true, false, false, true},
	}
	var step atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tc := steps[step.Load()]
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case strings.HasSuffix(req.URL.Path, "/namespace.json"):
			namespace := fixture.namespace
			if tc.otherNamespace {
				namespace = uuid.Nil.String()
			}
			data, err := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": namespace})
			require.NoError(t, err)
			_, _ = w.Write(data)
		case req.URL.Query().Get("list-type") == "2":
			_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>"+base+".archive</Key><Size>"+strconv.FormatInt(tc.size, 10)+"</Size></Contents><Contents><Key>"+base+".json</Key><Size>500</Size><ETag>"+tc.listedTag+"</ETag></Contents></ListBucketResult>")
		case req.URL.Query().Has("uploads"):
			_, _ = io.WriteString(w, "<ListMultipartUploadsResult/>")
		case strings.HasSuffix(req.URL.Path, "/"+manifest.ID+".json"):
			current := manifest
			if !tc.verified {
				current.VerifiedAt = 0
			}
			w.Header().Set("ETag", tc.readTag)
			data, err := common.Marshal(current)
			require.NoError(t, err)
			_, _ = w.Write(data)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	raw, err := newR2(config, fixture.namespace, nil)
	require.NoError(t, err)
	r := raw.(*r2Remote)
	options := r.client.Options()
	options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
	r.client = s3.New(options)
	for i, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			step.Store(int32(i))
			inv, err := r.List(t.Context())
			if tc.changed {
				require.EqualError(t, err, "The R2 backup object changed during this operation")
				return
			}
			require.NoError(t, err)
			require.Len(t, inv.Backups, 1)
			assert.Equal(t, tc.size, inv.UsedBytes)
			assert.Equal(t, tc.restorable, inv.Backups[0].Restorable)
			assert.Equal(t, !tc.otherNamespace, inv.canDelete(inv.Backups[0].Manifest))
		})
	}
}

func TestR2BucketUsageRejectsIncompleteOrInvalidMeasurements(t *testing.T) {
	objects := "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>external.bin</Key><Size>13</Size></Contents></ListBucketResult>"
	objectPage := "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>page-2</NextContinuationToken><Contents><Key>external.bin</Key><Size>13</Size></Contents></ListBucketResult>"
	upload := "<Upload><Key>unrelated/draft.bin</Key><UploadId>unfinished</UploadId></Upload>"
	uploads := "<ListMultipartUploadsResult><IsTruncated>false</IsTruncated>" + upload + "</ListMultipartUploadsResult>"
	uploadPage := "<ListMultipartUploadsResult><IsTruncated>true</IsTruncated><NextKeyMarker>unrelated/draft.bin</NextKeyMarker><NextUploadIdMarker>unfinished</NextUploadIdMarker>" + upload + "</ListMultipartUploadsResult>"
	parts := "<ListPartsResult><IsTruncated>false</IsTruncated><Part><PartNumber>1</PartNumber><Size>17</Size></Part></ListPartsResult>"
	partPage := "<ListPartsResult><IsTruncated>true</IsTruncated><NextPartNumberMarker>1</NextPartNumberMarker><Part><PartNumber>1</PartNumber><Size>17</Size></Part></ListPartsResult>"
	denied := "<Error><Code>AccessDenied</Code><Message>private-bucket private-secret</Message></Error>"
	multipartPage := func(marker string) string {
		return "<ListMultipartUploadsResult><IsTruncated>true</IsTruncated><NextKeyMarker>unfinished.bin</NextKeyMarker><NextUploadIdMarker>" + marker + "</NextUploadIdMarker></ListMultipartUploadsResult>"
	}
	for _, tc := range []struct {
		name       string
		responses  []string
		lastStatus int
		wantError  string
	}{
		{"object page denied", []string{objectPage, denied}, http.StatusForbidden, "R2 access denied; check credentials and bucket permissions"},
		{"missing object cursor", []string{"<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>"}, 0, ""},
		{"duplicate object", []string{objectPage, objects}, 0, ""},
		{"negative size", []string{strings.Replace(objects, "<Size>13</Size>", "<Size>-1</Size>", 1)}, 0, ""},
		{"missing size", []string{strings.Replace(objects, "<Size>13</Size>", "", 1)}, 0, ""},
		{"size overflow", []string{strings.Replace(objectPage, "<Size>13</Size>", "<Size>9223372036854775807</Size>", 1), strings.Replace(objects, "external.bin", "next.bin", 1)}, 0, ""},
		{"multipart listing denied", []string{objects, denied}, http.StatusForbidden, "R2 access denied; check credentials and bucket permissions"},
		{"duplicate upload across pages", []string{objects, uploadPage, parts, uploads}, 0, ""},
		{"cycling multipart cursor", []string{objects, multipartPage("a"), multipartPage("b"), multipartPage("a")}, 0, ""},
		{"missing multipart cursor", []string{objects, "<ListMultipartUploadsResult><IsTruncated>true</IsTruncated></ListMultipartUploadsResult>"}, 0, ""},
		{"parts page denied", []string{objects, uploads, partPage, denied}, http.StatusForbidden, "R2 access denied; check credentials and bucket permissions"},
		{"duplicate part", []string{objects, uploads, partPage, parts}, 0, ""},
		{"missing part size", []string{objects, uploads, strings.Replace(parts, "<Size>17</Size>", "", 1)}, 0, ""},
		{"cursor skips unlisted parts", []string{objects, uploads, strings.Replace(partPage, "<NextPartNumberMarker>1", "<NextPartNumberMarker>9", 1)}, 0, ""},
		{"missing part cursor", []string{objects, uploads, strings.Replace(partPage, "<NextPartNumberMarker>1</NextPartNumberMarker>", "", 1)}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				assert.Equal(t, http.MethodGet, request.Method)
				assert.True(t, strings.HasPrefix(request.URL.Path, "/test-bucket"))
				assert.False(t, request.URL.Query().Has("prefix"))
				index := int(calls.Add(1)) - 1
				if index >= len(tc.responses) {
					t.Error("measurement continued after the invalid page")
					writer.WriteHeader(http.StatusForbidden)
					return
				}
				writer.Header().Set("Content-Type", "application/xml")
				if index == len(tc.responses)-1 && tc.lastStatus != 0 {
					writer.WriteHeader(tc.lastStatus)
				}
				_, _ = io.WriteString(writer, tc.responses[index])
			}))
			t.Cleanup(server.Close)
			storage, err := newR2(Config{AccountID: strings.Repeat("a", 32), Bucket: "test-bucket", Prefix: "new-api/test", AccessKeyID: "test-access", SecretAccessKey: "test-secret"}, uuid.NewString(), nil)
			require.NoError(t, err)
			r := storage.(*r2Remote)
			options := r.client.Options()
			options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
			r.client = s3.New(options)
			used, err := r.BucketUsage(context.Background())
			wantError := tc.wantError
			if wantError == "" {
				wantError = "R2 bucket usage could not be determined"
			}
			require.EqualError(t, err, wantError)
			assert.Zero(t, used, "a partial scan must never become a known total")
			assert.Equal(t, int32(len(tc.responses)), calls.Load())
			assert.NotContains(t, err.Error(), "private-")
		})
	}
}

func TestR2TransportRequiresVerifiedTLSAndRejectsRedirects(t *testing.T) {
	var requests, redirected atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.URL.Path == "/redirected" {
			redirected.Add(1)
			writer.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(writer, request, "/redirected", http.StatusFound)
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	previousTransport := http.DefaultTransport
	transport := previousTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10}
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previousTransport
		transport.CloseIdleConnections()
	})
	config := Config{AccountID: strings.Repeat("a", 32), AccessKeyID: "test-access", SecretAccessKey: "test-secret"}
	storage, err := newR2(config, uuid.NewString(), nil)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	_, err = storage.(*r2Remote).client.Options().HTTPClient.Do(request)
	require.Error(t, err, "the upstream TLS bypass must not expose R2 credentials to an untrusted server")
	assert.Zero(t, requests.Load())

	// A trusted endpoint can be contacted, but must not redirect a credentialed
	// request elsewhere. Custom trust roots remain compatible with strict TLS.
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport.TLSClientConfig.RootCAs = roots
	storage, err = newR2(config, uuid.NewString(), nil)
	require.NoError(t, err)
	response, err := storage.(*r2Remote).client.Options().HTTPClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusFound, response.StatusCode)
	assert.Equal(t, int32(1), requests.Load())
	assert.Zero(t, redirected.Load(), "R2 redirects must be returned without following them")

	legacyServer := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	legacyServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	legacyServer.TLS = &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
	legacyServer.StartTLS()
	t.Cleanup(legacyServer.Close)
	request, err = http.NewRequestWithContext(context.Background(), http.MethodGet, legacyServer.URL, nil)
	require.NoError(t, err)
	_, err = storage.(*r2Remote).client.Options().HTTPClient.Do(request)
	require.Error(t, err, "R2 connections require TLS 1.2 or newer")
}

func TestR2MultipartUsesContentMD5AndVerifiesArchiveByReadback(t *testing.T) {
	data := append(bytes.Repeat([]byte("archive/"), 2<<20), []byte("tail")...)
	digest := sha256.Sum256(data)
	manifest := Manifest{ID: uuid.NewString(), DeploymentID: uuid.NewString(), SnapshotAt: time.Now().Unix(), ArchiveVersion: ArchiveVersion, Size: int64(len(data)), SHA256: hex.EncodeToString(digest[:])}
	path := filepath.Join(t.TempDir(), "multipart.archive")
	require.NoError(t, os.WriteFile(path, data, 0600))
	marker, err := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": manifest.DeploymentID})
	require.NoError(t, err)
	type completedPart struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var mu sync.Mutex
	var uploaded bytes.Buffer
	var parts []completedPart
	var completed bool
	var corrupt atomic.Bool
	var dropCompletion atomic.Bool
	var reads, readBytes atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writer.Header().Set("Content-Type", "application/xml")
		for name := range request.Header {
			assert.False(t, strings.HasPrefix(strings.ToLower(name), "x-amz-checksum-"), "R2 multipart must not receive unsupported checksum headers")
		}
		assert.Empty(t, request.Header.Get("X-Amz-Sdk-Checksum-Algorithm"))
		assert.Empty(t, request.Header.Get("X-Amz-Trailer"))
		switch {
		case request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/namespace.json"):
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(marker)
		case request.Method == http.MethodPut && strings.HasSuffix(request.URL.Path, ".json"):
			_, _ = io.Copy(io.Discard, request.Body)
			writer.Header().Set("ETag", `"manifest"`)
		case request.Method == http.MethodPost && request.URL.Query().Has("uploads"):
			_, _ = io.WriteString(writer, "<InitiateMultipartUploadResult><UploadId>test-upload</UploadId></InitiateMultipartUploadResult>")
		case request.Method == http.MethodPut && request.URL.Query().Has("partNumber"):
			assert.Equal(t, "test-upload", request.URL.Query().Get("uploadId"))
			body, readErr := io.ReadAll(io.LimitReader(request.Body, manifest.Size+1))
			if !assert.NoError(t, readErr) {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			checksum := md5.Sum(body)
			assert.Equal(t, base64.StdEncoding.EncodeToString(checksum[:]), request.Header.Get("Content-MD5"), "each transmitted part needs its own Content-MD5")
			number, parseErr := strconv.Atoi(request.URL.Query().Get("partNumber"))
			assert.NoError(t, parseErr)
			assert.Equal(t, len(parts)+1, number)
			etag := `"part-` + strconv.Itoa(number) + `"`
			parts = append(parts, completedPart{Number: number, ETag: etag})
			_, _ = uploaded.Write(body)
			writer.Header().Set("ETag", etag)
		case request.Method == http.MethodPost && request.URL.Query().Has("uploadId"):
			assert.Equal(t, "test-upload", request.URL.Query().Get("uploadId"))
			assert.Equal(t, "*", request.Header.Get("If-None-Match"), "multipart completion must not overwrite an existing backup")
			body, readErr := io.ReadAll(io.LimitReader(request.Body, 65536))
			if !assert.NoError(t, readErr) {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			decoder := xml.NewDecoder(bytes.NewReader(body))
			for {
				token, tokenErr := decoder.Token()
				if errors.Is(tokenErr, io.EOF) {
					break
				}
				if !assert.NoError(t, tokenErr) {
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				if element, ok := token.(xml.StartElement); ok {
					assert.False(t, strings.HasPrefix(element.Name.Local, "Checksum"), "completion must not include unsupported checksum elements")
				}
			}
			var completion struct {
				Parts []completedPart `xml:"Part"`
			}
			assert.NoError(t, xml.Unmarshal(body, &completion))
			assert.Equal(t, parts, completion.Parts)
			completed = true
			if dropCompletion.Load() {
				conn, _, err := writer.(http.Hijacker).Hijack()
				if assert.NoError(t, err) {
					_ = conn.Close()
				}
				return
			}
			_, _ = io.WriteString(writer, "<CompleteMultipartUploadResult><ETag>multipart-etag-is-not-a-sha256</ETag></CompleteMultipartUploadResult>")
		case request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, ".archive"):
			assert.True(t, completed)
			body := uploaded.Bytes()
			if corrupt.Load() {
				body = bytes.Clone(body)
				body[len(body)-1] ^= 0xff
			}
			writer.Header().Set("Content-Type", "application/octet-stream")
			writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
			reads.Add(1)
			readBytes.Add(int64(len(body)))
			_, _ = writer.Write(body)
		default:
			writer.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(writer, "<Error><Code>NoSuchKey</Code></Error>")
		}
	}))
	t.Cleanup(server.Close)
	storage, err := newR2(Config{AccountID: strings.Repeat("a", 32), Bucket: "test-bucket", Prefix: "new-api/test", AccessKeyID: "test-access", SecretAccessKey: "test-secret"}, manifest.DeploymentID, nil)
	require.NoError(t, err)
	r := storage.(*r2Remote)
	options := r.client.Options()
	options.BaseEndpoint = aws.String(server.URL)
	options.HTTPClient = server.Client()
	options.Retryer = aws.NopRetryer{}
	r.client = s3.New(options)
	require.NoError(t, r.Upload(context.Background(), manifest, path))
	mu.Lock()
	assert.True(t, completed)
	assert.GreaterOrEqual(t, len(parts), 2, "the archive must exercise more than one multipart chunk")
	assert.Equal(t, data, uploaded.Bytes())
	mu.Unlock()
	require.NoError(t, r.Verify(context.Background(), manifest))
	corrupt.Store(true)
	require.ErrorIs(t, r.Verify(context.Background(), manifest), ErrBackupChecksum, "a successful multipart ETag must not make corrupted bytes pass verification")
	mu.Lock()
	parts, completed = nil, false
	uploaded.Reset()
	mu.Unlock()
	corrupt.Store(false)
	dropCompletion.Store(true)
	reads.Store(0)
	readBytes.Store(0)
	manifest.ID = uuid.NewString()
	manager, _, _ := newBackupManagerFixture(t)
	task, err := manager.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	require.NoError(t, manager.uploadAndVerify(t.Context(), r, task.ID, &manifest, path))
	require.Positive(t, manifest.VerifiedAt)
	t.Logf("lost completion archive GETs=%d bytes=%d", reads.Load(), readBytes.Load())
	assert.EqualValues(t, 1, reads.Load())
	assert.Equal(t, manifest.Size, readBytes.Load())
	mu.Lock()
	parts, completed = nil, false
	uploaded.Reset()
	mu.Unlock()
	corrupt.Store(true)
	manifest.ID, manifest.VerifiedAt = uuid.NewString(), 0
	require.Error(t, manager.uploadAndVerify(t.Context(), r, task.ID, &manifest, path))
	assert.Zero(t, manifest.VerifiedAt)
}

func TestR2FailureDiagnosticsExposeOnlySafeOperationStatusAndCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"unsupported operation", http.StatusNotImplemented, "<Error><Code>NotImplemented</Code><Message>private-upstream-secret https://private.example/secret-path</Message><RequestId>private-request-id</RequestId></Error>", "NotImplemented"},
		{"untrusted error code", http.StatusBadRequest, "<Error><Code>PrivateAccessKeyMustNotLeak</Code><Message>private-upstream-secret</Message></Error>", "UnknownError"},
		{"unparseable error body", http.StatusBadGateway, "private-upstream-secret https://private.example/secret-path", "UnknownError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := uuid.NewString()
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if strings.HasSuffix(request.URL.Path, "/namespace.json") {
					marker, err := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": namespace})
					require.NoError(t, err)
					_, _ = writer.Write(marker)
					return
				}
				assert.Equal(t, http.MethodPut, request.Method)
				_, _ = io.Copy(io.Discard, request.Body)
				writer.Header().Set("Content-Type", "application/xml")
				writer.Header().Set("X-Amz-Request-Id", "private-request-id")
				writer.WriteHeader(tc.status)
				_, _ = io.WriteString(writer, tc.body)
			}))
			t.Cleanup(server.Close)
			storage, err := newR2(Config{AccountID: strings.Repeat("a", 32), Bucket: "private-bucket", Prefix: "private-prefix", AccessKeyID: "private-access-key", SecretAccessKey: "private-secret-key"}, uuid.NewString(), nil)
			require.NoError(t, err)
			r := storage.(*r2Remote)
			options := r.client.Options()
			options.BaseEndpoint = aws.String(server.URL)
			options.HTTPClient = server.Client()
			options.Retryer = aws.NopRetryer{}
			r.client = s3.New(options)
			operation := "PutObject"
			if tc.code == "NotImplemented" {
				operation = "UploadPart"
				_, err = r.client.UploadPart(context.Background(), &s3.UploadPartInput{Bucket: aws.String("private-bucket"), Key: aws.String("private-prefix/archive"), UploadId: aws.String("private-upload-id"), PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("fixture"))})
				err = r2Error(err)
			} else {
				err = r.PutManifest(context.Background(), Manifest{ID: uuid.NewString(), DeploymentID: namespace})
			}
			require.Error(t, err)
			var diagnostic *common.Message
			require.ErrorAs(t, err, &diagnostic)
			assert.Equal(t, "R2 {{operation}} failed (HTTP {{status}}, code {{code}})", diagnostic.Key)
			assert.Equal(t, map[string]any{"operation": operation, "status": tc.status, "code": tc.code}, diagnostic.Params)
			assert.Equal(t, "R2 "+operation+" failed (HTTP "+strconv.Itoa(tc.status)+", code "+tc.code+")", err.Error())
			encoded, marshalErr := common.Marshal(diagnostic)
			require.NoError(t, marshalErr)
			for _, secret := range []string{"private-", "PrivateAccessKeyMustNotLeak", "private.example", server.URL} {
				assert.NotContains(t, err.Error(), secret)
				assert.NotContains(t, string(encoded), secret)
			}
		})
	}
}

func TestLocalReuploadConflictsCannotRotateOrChangeSnapshot(t *testing.T) {
	for _, conflict := range []string{"changed snapshot", "unverified archive", "changed orphan", "unknown multipart"} {
		t.Run(conflict, func(t *testing.T) {
			m, _, cloud := newBackupManagerFixture(t)
			local := addCloudFixture(cloud, "local", time.Now().Unix()-300)
			path := filepath.Join(m.store.Dir, "work", local.ID+".archive")
			require.NoError(t, os.WriteFile(path, cloud.content[local.ID], 0600))
			retainFixture(t, m, path, local)
			addCloudFixture(cloud, "old", local.SnapshotAt-200)
			other := local
			if conflict == "unverified archive" {
				other.VerifiedAt = 0
			} else {
				other.SnapshotAt++
			}
			cloud.objects[local.ID] = other
			if conflict == "changed orphan" {
				delete(cloud.content, local.ID)
			}
			if conflict == "unknown multipart" {
				cfg, err := fixtureConfig(m)
				require.NoError(t, err)
				delete(cloud.content, local.ID)
				delete(cloud.objects, local.ID)
				cloud.multipart = []multipartObject{{Key: cfg.Prefix + "/archives/" + local.ID + ".archive", ID: "unknown", Size: 1}}
			}
			require.NoError(t, m.store.update(func(s *controlState) error {
				s.Config.CapacityBytes = local.Size + 3
				return nil
			}))
			task, err := m.Enqueue(t.Context(), TaskLocalReupload, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			task, err = m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", task.Status)
			assert.Equal(t, errRemoteChanged.Error(), task.Error)
			assert.Empty(t, cloud.removed)
			assert.Empty(t, cloud.aborted)
			assert.Zero(t, cloud.uploads)
			s, err := m.store.read()
			require.NoError(t, err)
			assert.Empty(t, s.SuccessfulUploads)
			assert.Equal(t, local, s.Local.Manifest)
			require.NoError(t, verifyLocal(t.Context(), s.Local.Path, local))
		})
	}
}

func TestLocalReuploadReclaimsInterruptedPartsBeforeRotation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		fail    bool
	}{
		{"manual only", false, false},
		{"during retry backoff", true, false},
		{"abort denied", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, cloud := newBackupManagerFixture(t)
			now := time.Now().Unix()
			old := addCloudFixture(cloud, "old", now-100)
			local := addCloudFixture(cloud, "latest", now-10)
			path := filepath.Join(m.store.Dir, "work", local.ID+".archive")
			require.NoError(t, os.WriteFile(path, cloud.content[local.ID], 0600))
			retainFixture(t, m, path, local)
			path = filepath.Join(m.store.Dir, "work", uuid.NewString()+".reupload")
			require.NoError(t, os.WriteFile(path, cloud.content[local.ID], 0600))
			local.VerifiedAt, local.UploadedAt = 0, 0
			cloud.objects[local.ID] = local
			delete(cloud.content, local.ID)
			cfg, err := fixtureConfig(m)
			require.NoError(t, err)
			other := multipartObject{Key: cfg.Prefix + "/archives/other.archive", ID: "foreign", Size: 1}
			cloud.multipart = []multipartObject{other, {Key: cfg.Prefix + "/archives/" + local.ID + ".archive", ID: "interrupted", Size: 2}}
			cloud.abortError = tc.fail
			intent := uploadIntent{Manifest: local, Path: path, AccountID: cfg.AccountID, Bucket: cfg.Bucket, Prefix: cfg.Prefix, ReservedAt: now, Attempts: 1, RetryAt: now + 3600}
			require.NoError(t, m.store.update(func(s *controlState) error {
				s.Config.Enabled, s.Config.DailyLimit = tc.enabled, 1
				s.Config.CapacityBytes = old.Size + local.Size + other.Size
				s.Uploads[local.ID] = intent
				return nil
			}))
			task, err := m.Enqueue(t.Context(), TaskLocalReupload, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			task, err = m.Task(task.ID)
			require.NoError(t, err)
			s, err := m.store.read()
			require.NoError(t, err)
			assert.Empty(t, cloud.removed)
			assert.Contains(t, cloud.content, old.ID)
			require.NoError(t, verifyLocal(t.Context(), s.Local.Path, local))
			if tc.fail {
				assert.Equal(t, "failed", task.Status)
				assert.Zero(t, cloud.uploads)
				assert.Equal(t, intent, s.Uploads[local.ID])
				assert.Empty(t, s.SuccessfulUploads)
				assert.FileExists(t, path)
				return
			}
			assert.Equal(t, "succeeded", task.Status, task.Error)
			assert.Equal(t, []string{"interrupted"}, cloud.aborted)
			assert.Equal(t, []multipartObject{other}, cloud.multipart)
			assert.Equal(t, 1, cloud.uploads)
			assert.Empty(t, s.Uploads)
			assert.Len(t, s.SuccessfulUploads, 1)
			assert.NoFileExists(t, path)
		})
	}
}

func TestLocalReuploadAdoptsDestinationNamespaceWithoutDoubleCounting(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	state, err := m.store.read()
	require.NoError(t, err)
	deploymentID := state.DeploymentID
	// A newly configured executor can adopt an existing prefix whose durable
	// namespace predates this control store, then retain one of its archives.
	remote.namespace = uuid.NewString()
	original := addCloudFixture(remote, "retained backup", time.Now().Add(-time.Hour).Unix())
	original.UploadedAt, original.VerifiedAt = time.Now().Unix(), time.Now().Unix()
	remote.objects[original.ID] = original
	path := filepath.Join(m.store.Dir, "work", "adopted-local.archive")
	require.NoError(t, os.WriteFile(path, remote.content[original.ID], 0600))
	retainFixture(t, m, path, original)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.SuccessfulUploads[original.ID] = original.VerifiedAt
		state.Config.DailyLimit = 1
		return nil
	}))
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	config.Prefix = "new-api/new-prefix"
	_, err = m.SaveConfig(ConfigInput{Config: config})
	require.NoError(t, err)
	remote.namespace = deploymentID
	remote.objects = map[string]Manifest{}
	remote.content = map[string][]byte{}
	task, err := m.Enqueue(context.Background(), TaskLocalReupload, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	task, err = m.Task(task.ID)
	require.NoError(t, err)
	require.Equal(t, "succeeded", task.Status, task.Error)
	uploaded, exists := remote.objects[original.ID]
	require.True(t, exists)
	require.True(t, validManifest(uploaded, remote.namespace, original.ID), "the destination inventory must recognize and expose the reuploaded archive")
	assert.Equal(t, original.ID, uploaded.ID)
	assert.Equal(t, original.SnapshotAt, uploaded.SnapshotAt)
	assert.Equal(t, original.Size, uploaded.Size)
	assert.Equal(t, original.SHA256, uploaded.SHA256)
	preflightTask, err := m.Enqueue(context.Background(), TaskPreflight, original.ID)
	require.NoError(t, err)
	m.runNext(context.Background())
	preflight, err := m.Preflight(preflightTask.ID)
	require.NoError(t, err)
	assert.Equal(t, original.ID, preflight.BackupID)
	assert.Equal(t, original.SHA256, preflight.Manifest.SHA256)
	state, err = m.store.read()
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{original.ID: original.VerifiedAt}, state.SuccessfulUploads)
	assert.Equal(t, 1, dailyUsed(state, time.Now()), "a reupload remains allowed at quota and never charges the same backup again")
}

func TestDestinationSwitchCancelsUploadReconciliation(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	manifest := addCloudFixture(remote, "pending", time.Now().Unix())
	path := filepath.Join(m.store.Dir, "work", manifest.ID+".archive")
	require.NoError(t, os.WriteFile(path, remote.content[manifest.ID], 0600))
	delete(remote.objects, manifest.ID)
	delete(remote.content, manifest.ID)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Uploads[manifest.ID] = uploadIntent{Manifest: manifest, Path: path, Bucket: config.Bucket, Prefix: config.Prefix, AccountID: config.AccountID, Attempts: 1}
		return nil
	}))
	lists := 0
	remote.afterList = func() {
		lists++
		if lists == 2 {
			next := config
			next.Prefix = "new-api/changed-destination"
			_, err := m.SaveConfig(ConfigInput{Config: next})
			require.NoError(t, err)
		}
	}
	var task Task
	require.NoError(t, m.store.update(func(state *controlState) error {
		task = appendTask(state, TaskInventory, "")
		return nil
	}))
	m.runNext(context.Background())
	task, err = m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", task.Status)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Empty(t, state.Uploads)
	assert.Empty(t, state.Backups)
	assert.Zero(t, remote.uploads)
	remote.afterList = nil
	// Make any incorrectly resurrected retry due without a wall-clock sleep.
	require.NoError(t, m.store.update(func(state *controlState) error {
		for id, intent := range state.Uploads {
			intent.RetryAt = 1
			state.Uploads[id] = intent
		}
		return nil
	}))
	requests := remote.calls
	m.runNext(context.Background())
	assert.Equal(t, requests, remote.calls, "the new destination must not receive background inventory for a discarded upload")
}

func TestDestinationSwitchDiscardsStaleInventory(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "successful old list"
		if failed {
			name = "failed old list"
		}
		t.Run(name, func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			addCloudFixture(remote, "old", time.Now().Add(-time.Hour).Unix())
			current := Manifest{ID: uuid.NewString(), Size: 7, SnapshotAt: time.Now().Unix()}
			remote.listError = failed
			remote.afterList = func() {
				remote.afterList = nil
				config, err := fixtureConfig(m)
				require.NoError(t, err)
				config.Prefix = "new-api/changed-destination"
				_, err = m.SaveConfig(ConfigInput{Config: config})
				require.NoError(t, err)
				// Model an already known catalog for the newly selected target.
				require.NoError(t, m.store.update(func(state *controlState) error {
					state.CapacityKnown, state.UsedBytes = true, current.Size
					state.Backups = []Backup{{Manifest: current, Restorable: true}}
					return nil
				}))
			}
			task, err := m.Enqueue(context.Background(), TaskInventory, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			task, err = m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", task.Status)
			state, err := m.store.read()
			require.NoError(t, err)
			require.Len(t, state.Backups, 1)
			assert.Equal(t, current.ID, state.Backups[0].ID)
			assert.Equal(t, current.Size, state.UsedBytes)
			assert.True(t, state.CapacityKnown)
		})
	}
}

func TestOrphanDeletionReceiptKeepsNewPolicyIntent(t *testing.T) {
	manager, _, remote := newBackupManagerFixture(t)
	config, err := fixtureConfig(manager)
	require.NoError(t, err)
	orphan := addCloudFixture(remote, "old-manifest", time.Now().Unix())
	require.NoError(t, manager.store.update(func(state *controlState) error {
		state.PendingManifestDeletes[orphan.ID] = orphan
		return nil
	}))
	remote.afterDelete = func() {
		require.NoError(t, manager.store.update(func(state *controlState) error {
			state.Config.Revision++
			state.PendingManifestDeletes[orphan.ID] = orphan
			return nil
		}))
	}
	_, err = manager.deletePendingManifests(t.Context(), remote, inventory{OrphanManifests: []Manifest{orphan}}, config, false)
	require.NoError(t, err)
	state, err := manager.store.read()
	require.NoError(t, err)
	assert.Contains(t, state.PendingManifestDeletes, orphan.ID)
	assert.NotContains(t, remote.objects, orphan.ID)
}

func TestDestinationSwitchDoesNotApplyOldDeletionToNewCapacity(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	old := addCloudFixture(remote, "old", time.Now().Add(-48*time.Hour).Unix())
	require.NoError(t, m.store.update(func(state *controlState) error {
		days := 1
		state.Config.RetentionDays = &days
		return nil
	}))
	current := Manifest{ID: uuid.NewString(), Size: 7, SnapshotAt: time.Now().Unix()}
	remote.afterDelete = func() {
		remote.afterDelete = nil
		config, err := fixtureConfig(m)
		require.NoError(t, err)
		config.Prefix = "new-api/changed-destination"
		_, err = m.SaveConfig(ConfigInput{Config: config})
		require.NoError(t, err)
		require.NoError(t, m.store.update(func(state *controlState) error {
			state.CapacityKnown, state.UsedBytes = true, current.Size
			state.Backups = []Backup{{Manifest: current, Restorable: true}}
			return nil
		}))
	}
	task, err := m.Enqueue(context.Background(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, []string{old.ID}, remote.removed)
	require.NotNil(t, state.Local, "%+v", state.Tasks)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old), "the deleted last cloud archive remains protected locally")
	require.Len(t, state.Backups, 1)
	assert.Equal(t, current.ID, state.Backups[0].ID)
	assert.Equal(t, current.Size, state.UsedBytes)
	assert.True(t, state.CapacityKnown)
	assert.Empty(t, state.PendingManifestDeletes)
	original, err := m.Task(task.ID)
	require.NoError(t, err)
	require.NotNil(t, original.Cleanup)
	assert.Equal(t, 1, original.Cleanup.DeletedCount)
	assert.Equal(t, old.Size, original.Cleanup.FreedBytes)
	assert.Zero(t, state.Cleanup.LastRunAt, "the new destination keeps its own cleanup history and deadline")
	assert.Positive(t, state.Cleanup.NextRunAt)
}

func TestBackupDisabledNeverContactsR2WithoutManualTask(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		days := 1
		state.Config.RetentionDays = &days
		state.Config.ScheduleEnabled = true
		state.NextBackupAt = 1
		state.Cleanup.NextRunAt = 1
		state.Uploads[uuid.NewString()] = uploadIntent{Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Attempts: 1, RetryAt: 1}
		for _, kind := range []string{TaskBackup, TaskInventory, TaskCleanup, TaskLocalRepair, TaskLocalReupload} {
			appendTask(state, kind, "")
		}
		return nil
	}))
	m.runNext(context.Background())
	assert.Zero(t, remote.calls, "old tasks without a manual source never authorize R2 while disabled")
	require.NoError(t, m.Recover(context.Background()))
	_, err := m.Status(context.Background())
	require.NoError(t, err)
	m.runNext(context.Background())
	_, err = m.Enqueue(context.Background(), TaskCleanup, uuid.NewString())
	require.EqualError(t, err, "R2 backups are disabled")
	_, _, err = m.BeginRestore(context.Background(), uuid.NewString(), "unused-proof")
	require.EqualError(t, err, "Restore preflight expired; run it again")
	assert.Zero(t, remote.calls)
	assert.Zero(t, engine.exports)
	task, err := m.Enqueue(context.Background(), TaskPreflight, uuid.NewString())
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	assert.Equal(t, "The selected backup is not available for restoration", finished.Error)
	assert.Equal(t, 1, remote.calls, "only the explicit preflight may read cloud history")
	assert.Zero(t, engine.exports)
	assert.Zero(t, engine.restores)
	m.runNext(context.Background())
	assert.Equal(t, 1, remote.calls)
}

func TestManualLocalRepairDisabledUsesCloudHistoryWithoutUploadLimits(t *testing.T) {
	for _, localState := range []string{"valid", "corrupt", "missing"} {
		t.Run(localState, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			addCloudFixture(remote, "older", time.Now().Add(-72*time.Hour).Unix())
			latest := addCloudFixture(remote, "latest", time.Now().Add(-48*time.Hour).Unix())
			path := filepath.Join(m.store.Dir, "work", latest.ID+".archive")
			require.NoError(t, os.WriteFile(path, remote.content[latest.ID], 0600))
			retainFixture(t, m, path, latest)
			engine.probeError = errors.New("Database export tools are unavailable")
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				state.Config.CapacityBytes, state.Config.DailyLimit = 0, 0
				state.Config.ScheduleEnabled = true
				state.NextBackupAt = 1
				days := 1
				state.Config.RetentionDays = &days
				state.Cleanup.NextRunAt = 1
				state.SuccessfulUploads[latest.ID] = time.Now().Unix()
				state.Uploads["previous-retry"] = uploadIntent{Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Attempts: 1, RetryAt: 1}
				return nil
			}))
			before, err := m.store.read()
			require.NoError(t, err)
			switch localState {
			case "corrupt":
				require.NoError(t, os.WriteFile(before.Local.Path, []byte("damage"), 0600))
			case "missing":
				require.NoError(t, os.Remove(before.Local.Path))
			}
			task, err := m.Enqueue(context.Background(), TaskLocalRepair, "")
			require.NoError(t, err)
			repeated, err := m.Enqueue(context.Background(), TaskLocalRepair, "")
			require.NoError(t, err)
			assert.Equal(t, task.ID, repeated.ID)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "succeeded", finished.Status, finished.Error)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, before.Config, state.Config, "a manual repair must not enable or change automatic policy")
			assert.Equal(t, before.NextBackupAt, state.NextBackupAt)
			assert.Equal(t, before.SuccessfulUploads, state.SuccessfulUploads)
			assert.Equal(t, before.Uploads, state.Uploads, "repair must not retry unrelated uploads")
			require.NotNil(t, state.Local)
			assert.Equal(t, latest.ID, state.Local.ID)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, latest))
			if localState == "valid" {
				assert.Zero(t, remote.downloads, "a matching complete local copy is verified and reused")
			} else {
				assert.Equal(t, 1, remote.downloads, "repair downloads the newest recoverable archive")
			}
			assert.Empty(t, remote.removed, "retention remains disabled during a manual repair")
			assert.Empty(t, remote.aborted)
			assert.Zero(t, remote.uploads)
			assert.Zero(t, engine.exports)
			requests := remote.calls
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls, "completion must not release scheduled work while disabled")
		})
	}
}

func TestManualLocalReuploadDisabledPreservesIdentityAndEnforcesLimits(t *testing.T) {
	for _, tc := range []struct {
		name        string
		counted     bool
		limit       int
		capacity    int64
		wantError   string
		uploadError bool
	}{
		{"counted backup at quota", true, 1, 100, "", false},
		{"previously uncounted backup", false, 2, 100, "", false},
		{"daily quota exhausted", false, 1, 100, "Daily backup upload limit reached", false},
		{"single archive exceeds capacity", true, 1, 2, "This backup alone exceeds the R2 capacity limit", false},
		{"capacity rotation", true, 1, 6, "", false},
		{"upload failure", true, 1, 100, "Injected upload failure", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			remote.uploadError = tc.uploadError
			old := addCloudFixture(remote, "old", time.Now().Add(-72*time.Hour).Unix())
			local := addCloudFixture(remote, "latest", time.Now().Add(-48*time.Hour).Unix())
			path := filepath.Join(m.store.Dir, "work", local.ID+".archive")
			require.NoError(t, os.WriteFile(path, remote.content[local.ID], 0600))
			retainFixture(t, m, path, local)
			delete(remote.objects, local.ID)
			delete(remote.content, local.ID)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				state.Config.CapacityBytes, state.Config.DailyLimit = tc.capacity, tc.limit
				state.Config.ScheduleEnabled = true
				state.NextBackupAt = 1
				days := 1
				state.Config.RetentionDays = &days
				state.Cleanup.NextRunAt = 1
				countedID := old.ID
				if tc.counted {
					countedID = local.ID
				}
				state.SuccessfulUploads[countedID] = time.Now().Unix()
				return nil
			}))
			before, err := m.store.read()
			require.NoError(t, err)
			task, err := m.Enqueue(context.Background(), TaskLocalReupload, "")
			require.NoError(t, err)
			repeated, err := m.Enqueue(context.Background(), TaskLocalReupload, "")
			require.NoError(t, err)
			assert.Equal(t, task.ID, repeated.ID)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, before.Config, state.Config)
			assert.Equal(t, before.NextBackupAt, state.NextBackupAt)
			assert.Zero(t, state.Cleanup.LastRunAt)
			assert.Zero(t, engine.exports, "re-upload must use the retained archive without exporting a new snapshot")
			if tc.wantError != "" {
				assert.Equal(t, "failed", finished.Status)
				assert.Contains(t, finished.Error, tc.wantError)
				if tc.uploadError {
					assert.Equal(t, 1, remote.uploads)
					require.Len(t, state.Uploads, 1)
				} else {
					assert.Zero(t, remote.calls, "quota and capacity rejection must precede remote rotation or upload")
				}
				assert.Equal(t, before.SuccessfulUploads, state.SuccessfulUploads)
			} else {
				assert.Equal(t, "succeeded", finished.Status, finished.Error)
				assert.Equal(t, 1, remote.uploads)
				uploaded := remote.objects[local.ID]
				assert.Equal(t, local.ID, uploaded.ID)
				assert.Equal(t, local.SnapshotAt, uploaded.SnapshotAt)
				assert.Equal(t, local.SHA256, uploaded.SHA256)
				if tc.counted {
					assert.Equal(t, before.SuccessfulUploads, state.SuccessfulUploads, "same-ID retry must not count a second upload")
				} else {
					assert.Equal(t, 2, dailyUsed(state, time.Now()))
				}
				if tc.name == "capacity rotation" {
					assert.Equal(t, []string{old.ID}, remote.removed)
				} else {
					assert.Empty(t, remote.removed, "expired archives are not removed by disabled retention")
				}
			}
			require.NotNil(t, state.Local)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, local))
			requests := remote.calls
			if tc.uploadError {
				require.NoError(t, m.store.update(func(state *controlState) error {
					intent := state.Uploads[local.ID]
					intent.RetryAt = 1
					state.Uploads[local.ID] = intent
					return nil
				}))
				m.runNext(context.Background())
				assert.Equal(t, requests, remote.calls, "failed manual uploads must not start background retries")
				dir := m.store.Dir
				require.NoError(t, m.store.Close())
				m.store, err = OpenStore(dir)
				require.NoError(t, err)
				require.NoError(t, m.Recover(context.Background()))
			}
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls)
		})
	}
}

func TestManualLocalOperationsAreNotResumedAfterRestartWhileDisabled(t *testing.T) {
	for _, kind := range []string{TaskLocalRepair, TaskLocalReupload} {
		for _, status := range []string{"pending", "running"} {
			t.Run(kind+"/"+status, func(t *testing.T) {
				m, _, remote := newBackupManagerFixture(t)
				require.NoError(t, m.store.update(func(state *controlState) error {
					state.Config.Enabled = false
					state.Config.ScheduleEnabled = true
					state.NextBackupAt = 1
					return nil
				}))
				task, err := m.Enqueue(context.Background(), kind, "")
				require.NoError(t, err)
				require.NoError(t, m.store.update(func(state *controlState) error {
					state.Tasks[len(state.Tasks)-1].Status = status
					return nil
				}))
				dir := m.store.Dir
				require.NoError(t, m.store.Close())
				m.store, err = OpenStore(dir)
				require.NoError(t, err)
				require.NoError(t, m.Recover(context.Background()))
				m.runNext(context.Background())
				finished, err := m.Task(task.ID)
				require.NoError(t, err)
				assert.Equal(t, "failed", finished.Status)
				assert.Zero(t, remote.calls, "restart must invalidate the previous explicit authorization")
				config, err := fixtureConfig(m)
				require.NoError(t, err)
				assert.False(t, config.Enabled)
			})
		}
	}
}

func TestManualInventoryDisabledOnlyReadsCloudHistory(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	remote.bucketExtraBytes = 1000
	expired := addCloudFixture(remote, "expired", time.Now().Add(-48*time.Hour).Unix())
	unfinished := addCloudFixture(remote, "unverified", time.Now().Unix())
	unfinished.VerifiedAt, unfinished.UploadedAt = 0, 0
	remote.objects[unfinished.ID] = unfinished
	orphan := addCloudFixture(remote, "orphan", time.Now().Add(-48*time.Hour).Unix())
	delete(remote.content, orphan.ID)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		days := 1
		state.Config.RetentionDays = &days
		state.Config.ScheduleEnabled = true
		state.NextBackupAt = 1
		state.Cleanup.NextRunAt = 1
		state.Config.DailyLimit = 1
		state.SuccessfulUploads[expired.ID] = time.Now().Unix()
		state.Uploads[unfinished.ID] = uploadIntent{Manifest: unfinished, Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Attempts: 1, RetryAt: 1}
		state.PendingManifestDeletes[orphan.ID] = orphan
		remote.multipart = []multipartObject{{Key: state.Config.Prefix + "/archives/" + unfinished.ID + ".archive", ID: "old-parts", Size: 2}}
		return nil
	}))
	before, err := m.store.read()
	require.NoError(t, err)
	task, err := m.Enqueue(context.Background(), TaskInventory, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, 2, remote.calls, "an explicit history refresh only reads the backup inventory and whole-bucket usage")
	assert.Equal(t, 1, remote.bucketCalls)
	assert.Zero(t, engine.exports)
	assert.Zero(t, remote.uploads)
	assert.Zero(t, remote.downloads)
	assert.Empty(t, remote.removed)
	assert.Empty(t, remote.aborted)
	assert.Equal(t, unfinished, remote.objects[unfinished.ID])
	assert.Contains(t, remote.objects, orphan.ID)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, before.Config, state.Config)
	assert.Equal(t, before.Uploads, state.Uploads)
	assert.Equal(t, before.PendingManifestDeletes, state.PendingManifestDeletes)
	assert.Equal(t, before.SuccessfulUploads, state.SuccessfulUploads)
	assert.Equal(t, int64(1), state.NextBackupAt)
	assert.Zero(t, state.Cleanup.NextRunAt)
	require.Len(t, state.Backups, 2)
	assert.False(t, state.Backups[0].Restorable)
	assert.True(t, state.Backups[1].Restorable)
	assert.Equal(t, expired.ID, state.Backups[1].ID)
	assert.True(t, state.BucketUsageKnown)
	assert.Equal(t, int64(1019), state.BucketUsedBytes, "the selected bucket includes unrelated bytes and all uploaded parts")
	assert.Equal(t, int64(19), state.UsedBytes, "the backup prefix keeps its independent capacity budget")
	assert.Positive(t, state.BucketUsageCheckedAt)
	status, err := m.Status(context.Background())
	require.NoError(t, err)
	assert.Equal(t, state.BucketUsedBytes, status.BucketUsedBytes)
	assert.Equal(t, state.BucketUsageCheckedAt, status.BucketUsageCheckedAt)
	m.runNext(context.Background())
	assert.Equal(t, 2, remote.calls, "refresh completion must not release deferred background work")
}

func TestBucketUsageFailureDoesNotChangeBackupOrInventoryResult(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      string
		listError bool
	}{
		{"backup succeeds", TaskBackup, false},
		{"inventory succeeds", TaskInventory, false},
		{"inventory keeps its own failure", TaskInventory, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			original := addCloudFixture(remote, "existing", time.Now().Add(-time.Hour).Unix())
			remote.bucketExtraBytes = 1000
			remote.bucketUsageError = common.NewMessage("R2 {{operation}} failed (HTTP {{status}}, code {{code}})", map[string]any{"operation": "ListParts", "status": 501, "code": "NotImplemented"})
			remote.listError = tc.listError
			remote.afterBucketUsage = func(ctx context.Context) {
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.WithinDuration(t, time.Now().Add(time.Minute), deadline, time.Second)
			}
			task, err := m.Enqueue(context.Background(), tc.kind, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			if tc.listError {
				assert.Equal(t, "failed", finished.Status)
				assert.Equal(t, "Injected list failure", finished.Error)
			} else {
				assert.Equal(t, "succeeded", finished.Status, finished.Error)
				assert.Equal(t, "completed", finished.Phase)
				assert.Empty(t, finished.Error)
			}
			status, err := m.Status(context.Background())
			require.NoError(t, err)
			assert.False(t, status.BucketUsageKnown)
			assert.Positive(t, status.BucketUsageCheckedAt)
			assert.Equal(t, "R2 ListParts failed (HTTP 501, code NotImplemented)", status.BucketUsageError)
			require.NotNil(t, status.BucketUsageErrorMessage)
			assert.Equal(t, "R2 {{operation}} failed (HTTP {{status}}, code {{code}})", status.BucketUsageErrorMessage.Key)
			assert.Equal(t, !tc.listError, status.CapacityKnown)
			assert.Equal(t, 1, remote.bucketCalls, "each remote task makes at most one complete measurement")
			if tc.kind == TaskBackup {
				assert.Equal(t, 1, status.DailyUsed)
				require.NotNil(t, status.Local)
				assert.True(t, status.Local.Valid)
			}
			remote.bucketUsageError, remote.listError = nil, false
			_, err = m.Enqueue(context.Background(), TaskInventory, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			status, err = m.Status(context.Background())
			require.NoError(t, err)
			assert.True(t, status.BucketUsageKnown)
			assert.GreaterOrEqual(t, status.BucketUsedBytes, 1000+original.Size)
			assert.Empty(t, status.BucketUsageError)
			assert.Nil(t, status.BucketUsageErrorMessage)
			assert.Equal(t, 2, remote.bucketCalls, "an explicit refresh retries only the display measurement")
			assert.Empty(t, remote.removed)
		})
	}
}

func TestBucketUsageDiscardsResultsAfterConfigurationChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"bucket", func(config *Config) { config.Bucket = "other-bucket" }},
		{"account", func(config *Config) { config.AccountID = strings.Repeat("b", 32) }},
		{"jurisdiction", func(config *Config) { config.Jurisdiction = "eu" }},
		{"prefix", func(config *Config) { config.Prefix = "new-api/other-prefix" }},
		{"credentials revision", func(config *Config) { config.AccessKeyID = "new-test-access" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			remote.bucketExtraBytes = 1000
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.BucketUsedBytes, state.BucketUsageCheckedAt = 42, 1
				state.BucketUsageKnown = true
				state.BucketUsageError = "previous measurement failure"
				state.BucketUsageErrorMessage = common.NewMessage("R2 bucket usage could not be determined")
				return nil
			}))
			remote.afterBucketUsage = func(context.Context) {
				config, err := fixtureConfig(m)
				require.NoError(t, err)
				tc.change(&config)
				_, err = m.SaveConfig(ConfigInput{Config: config})
				require.NoError(t, err)
				if tc.name == "credentials revision" {
					// A more recent observation using updated credentials wins.
					require.NoError(t, m.store.update(func(state *controlState) error {
						state.BucketUsedBytes, state.BucketUsageCheckedAt = 84, 2
						state.BucketUsageKnown = true
						state.BucketUsageError, state.BucketUsageErrorMessage = "", nil
						return nil
					}))
				}
			}
			_, err := m.Enqueue(context.Background(), TaskInventory, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			status, err := m.Status(context.Background())
			require.NoError(t, err)
			if tc.name == "credentials revision" {
				assert.True(t, status.BucketUsageKnown)
				assert.Equal(t, int64(84), status.BucketUsedBytes)
				assert.Equal(t, int64(2), status.BucketUsageCheckedAt)
			} else {
				assert.False(t, status.BucketUsageKnown)
				assert.Zero(t, status.BucketUsedBytes)
				assert.Zero(t, status.BucketUsageCheckedAt)
			}
			assert.Empty(t, status.BucketUsageError)
			assert.Nil(t, status.BucketUsageErrorMessage)
			assert.Equal(t, 1, remote.bucketCalls)
		})
	}
}

func TestBucketUsageCancellationDoesNotStartAnotherRemoteRequest(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	remote.afterList = cancel
	_, err := m.Enqueue(ctx, TaskInventory, "")
	require.NoError(t, err)
	m.runNext(ctx)
	status, err := m.Status(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, remote.calls)
	assert.Zero(t, remote.bucketCalls, "measurement must inherit cancellation instead of starting with a fresh context")
	assert.False(t, status.BucketUsageKnown)
	assert.Equal(t, "R2 request was cancelled or timed out", status.BucketUsageError)
}

func TestManualBackupDisabledPreservesPolicyAndSkipsAutomaticCleanup(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	expired := addCloudFixture(remote, "expired", time.Now().Add(-48*time.Hour).Unix())
	orphan := addCloudFixture(remote, "orphan", time.Now().Add(-48*time.Hour).Unix())
	delete(remote.content, orphan.ID)
	absent := addCloudFixture(remote, "retry", time.Now().Add(-time.Hour).Unix())
	delete(remote.content, absent.ID)
	delete(remote.objects, absent.ID)
	path := filepath.Join(m.store.Dir, "work", absent.ID+".archive")
	require.NoError(t, os.WriteFile(path, []byte("retry"), 0600))
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		days := 1
		state.Config.RetentionDays = &days
		state.Config.ScheduleEnabled = true
		state.NextBackupAt = 1
		state.Uploads[absent.ID] = uploadIntent{Manifest: absent, Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Path: path, Attempts: 1, RetryAt: 1}
		state.PendingManifestDeletes[orphan.ID] = orphan
		return nil
	}))
	before, err := m.store.read()
	require.NoError(t, err)
	task, err := m.Enqueue(context.Background(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, 1, engine.exports)
	assert.Equal(t, 1, remote.uploads, "an explicit backup must not retry a previously absent archive while disabled")
	assert.Contains(t, remote.content, expired.ID, "age-based cleanup stays disabled even during a manual backup")
	assert.Contains(t, remote.objects, orphan.ID)
	assert.Empty(t, remote.removed)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, before.Config, state.Config)
	assert.Equal(t, before.Uploads, state.Uploads)
	assert.Equal(t, before.PendingManifestDeletes, state.PendingManifestDeletes)
	assert.Equal(t, before.NextBackupAt, state.NextBackupAt)
	assert.Zero(t, state.Cleanup.LastRunAt)
	assert.Zero(t, state.Cleanup.NextRunAt)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	require.NotNil(t, state.Local)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, state.Local.Manifest))
	requests := remote.calls
	m.runNext(context.Background())
	assert.Equal(t, requests, remote.calls)
}

func TestManualBackupDisabledReconcilesLostReceiptBeforeQuota(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		state.Config.DailyLimit = 1
		return nil
	}))
	remote.uploadResponseLost = true
	first, err := m.Enqueue(context.Background(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	failed, err := m.Task(first.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", failed.Status)
	state, err := m.store.read()
	require.NoError(t, err)
	require.Len(t, state.Uploads, 1)
	assert.Empty(t, state.SuccessfulUploads)
	requests := remote.calls
	m.runNext(context.Background())
	assert.Equal(t, requests, remote.calls)
	remote.uploadResponseLost = false
	second, err := m.Enqueue(context.Background(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(second.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	assert.Contains(t, finished.Error, "Daily backup upload limit reached")
	assert.Equal(t, 1, engine.exports, "the recovered successful upload consumes quota before another export")
	assert.Equal(t, 1, remote.uploads)
	assert.Empty(t, remote.removed)
	state, err = m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	assert.Empty(t, state.Uploads)
	require.NotNil(t, state.Local)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, state.Local.Manifest))
	_, err = m.Enqueue(context.Background(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	state, err = m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	assert.Equal(t, 1, engine.exports)
	assert.Equal(t, 1, remote.uploads)
}

func TestManualOperationConfigurationChangeCancelsOldAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		stage   string
		kind    string
	}{
		{"enabled pending", true, "pending", TaskBackup},
		{"disabled pending", false, "pending", TaskBackup},
		{"disable during inventory", true, "inventory", TaskBackup},
		{"disabled inventory", false, "inventory", TaskBackup},
		{"disable during last copy", true, "last copy", TaskBackup},
		{"disabled last copy", false, "last copy", TaskBackup},
		{"disabled pending preflight", false, "pending", TaskPreflight},
		{"disabled preflight download", false, "download", TaskPreflight},
		{"disabled pending local repair", false, "pending", TaskLocalRepair},
		{"disabled local repair inventory", false, "inventory", TaskLocalRepair},
		{"disabled pending local reupload", false, "pending", TaskLocalReupload},
		{"disabled local reupload inventory", false, "inventory", TaskLocalReupload},
		{"disable during local reupload", true, "inventory", TaskLocalReupload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			old := addCloudFixture(remote, "old", time.Now().Add(-time.Hour).Unix())
			if tc.kind == TaskLocalReupload {
				path := filepath.Join(m.store.Dir, "work", old.ID+".archive")
				require.NoError(t, os.WriteFile(path, remote.content[old.ID], 0600))
				retainFixture(t, m, path, old)
			}
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = tc.enabled
				state.Config.CapacityBytes = 3
				return nil
			}))
			changeConfig := func() {
				config, err := fixtureConfig(m)
				require.NoError(t, err)
				config.CapacityBytes++
				if tc.stage != "pending" {
					config.Enabled = false
				}
				_, err = m.SaveConfig(ConfigInput{Config: config})
				require.NoError(t, err)
			}
			backupID := ""
			if tc.kind == TaskPreflight {
				backupID = old.ID
			}
			task, err := m.Enqueue(context.Background(), tc.kind, backupID)
			require.NoError(t, err)
			switch tc.stage {
			case "pending":
				changeConfig()
			case "inventory":
				remote.afterList = changeConfig
			case "last copy", "download":
				remote.afterDownload = changeConfig
			}
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", finished.Status)
			assert.Contains(t, remote.content, old.ID)
			assert.Empty(t, remote.removed)
			assert.Zero(t, remote.uploads)
			assert.Zero(t, engine.restores)
			if tc.kind == TaskPreflight {
				_, err := m.Preflight(task.ID)
				require.Error(t, err)
				assert.Zero(t, m.lifecycle.(*backupTestLifecycle).frozen)
			}
			if tc.stage == "pending" {
				assert.Zero(t, engine.exports)
				assert.Zero(t, remote.calls)
			}
			requests := remote.calls
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls)
		})
	}
}

func TestManualOperationDisabledRequiresValidConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"account", func(config *Config) { config.AccountID = "https://untrusted.example" }},
		{"bucket", func(config *Config) { config.Bucket = "" }},
		{"credentials", func(config *Config) { config.SecretAccessKey = "" }},
		{"jurisdiction", func(config *Config) { config.Jurisdiction = "unsupported" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				tc.change(&state.Config)
				return nil
			}))
			for _, kind := range []string{TaskBackup, TaskInventory, TaskPreflight, TaskLocalRepair, TaskLocalReupload} {
				_, err := m.Enqueue(context.Background(), kind, uuid.NewString())
				require.Error(t, err)
			}
			m.runNext(context.Background())
			assert.Zero(t, remote.calls)
			assert.Zero(t, engine.exports)
		})
	}
	t.Run("history does not require upload limits", func(t *testing.T) {
		m, engine, remote := newBackupManagerFixture(t)
		require.NoError(t, m.store.update(func(state *controlState) error {
			state.Config.Enabled = false
			state.Config.CapacityBytes = 0
			state.Config.DailyLimit = 0
			return nil
		}))
		_, err := m.Enqueue(context.Background(), TaskBackup, "")
		require.Error(t, err)
		task, err := m.Enqueue(context.Background(), TaskInventory, "")
		require.NoError(t, err)
		m.runNext(context.Background())
		finished, err := m.Task(task.ID)
		require.NoError(t, err)
		assert.Equal(t, "succeeded", finished.Status, finished.Error)
		assert.Equal(t, 2, remote.calls)
		assert.Equal(t, 1, remote.bucketCalls)
		assert.Zero(t, engine.exports)
	})
}

func TestBackupQuotaAndOversizedArchiveDoNotRotate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		quota   bool
	}{
		{"enabled quota", true, true},
		{"disabled quota", false, true},
		{"enabled oversized", true, false},
		{"disabled oversized", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			old := addCloudFixture(remote, "old", time.Now().Unix()-100)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = tc.enabled
				state.Config.CapacityBytes = 2
				if tc.quota {
					state.Config.DailyLimit = 1
					state.SuccessfulUploads[old.ID] = time.Now().Unix()
				}
				return nil
			}))
			task, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", finished.Status)
			assert.Empty(t, remote.removed)
			assert.Zero(t, remote.uploads)
			assert.Zero(t, remote.bucketCalls, "quota and archive-size rejection must not start a bucket scan")
			if tc.quota {
				assert.Zero(t, engine.exports)
			} else {
				assert.Equal(t, 1, engine.exports)
			}
		})
	}
}

func TestBackupRotatesOnlyEnoughOldestDataAndRetainsNewestLocal(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			now := time.Now().Unix()
			remote.bucketExtraBytes = 1000
			first := addCloudFixture(remote, "aa", now-300)
			addCloudFixture(remote, "bbbb", now-200)
			addCloudFixture(remote, "ccc", now-100)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = enabled
				state.Config.CapacityBytes = 10
				return nil
			}))
			task, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "succeeded", finished.Status, finished.Error)
			assert.Equal(t, []string{first.ID}, remote.removed)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, int64(10), state.UsedBytes)
			assert.Equal(t, int64(1010), state.BucketUsedBytes, "unrelated bucket data must not change prefix rotation")
			assert.True(t, state.BucketUsageKnown)
			assert.Equal(t, 1, remote.bucketCalls)
			assert.Equal(t, enabled, state.Config.Enabled)
			require.NotNil(t, state.Local)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, state.Local.Manifest))
			assert.Equal(t, 1, dailyUsed(state, time.Now()))
			files, err := os.ReadDir(filepath.Join(m.store.Dir, "latest"))
			require.NoError(t, err)
			assert.Len(t, files, 1)
		})
	}
}

func TestLastCloudCopySurvivesInterruptedReplacementLocally(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			old := addCloudFixture(remote, "old", time.Now().Unix()-100)
			remote.uploadError = true
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = enabled
				state.Config.CapacityBytes = 3
				return nil
			}))
			task, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			finished, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", finished.Status)
			assert.Equal(t, []string{old.ID}, remote.removed)
			state, err := m.store.read()
			require.NoError(t, err)
			require.NotNil(t, state.Local)
			assert.Equal(t, old.ID, state.Local.ID)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old))
			assert.Zero(t, dailyUsed(state, time.Now()))
			assert.False(t, state.CapacityKnown, "an uncertain multipart upload must invalidate cached prefix capacity")
			assert.True(t, state.BucketUsageKnown, "the independent bucket scan may still confirm actual occupancy")
			assert.Zero(t, state.BucketUsedBytes)
			if enabled {
				require.NoError(t, m.store.update(func(state *controlState) error {
					for id, intent := range state.Uploads {
						intent.RetryAt = 1
						state.Uploads[id] = intent
					}
					appendTask(state, TaskInventory, "")
					return nil
				}))
				m.runNext(context.Background())
				state, err = m.store.read()
				require.NoError(t, err)
				assert.Equal(t, 2, remote.uploads)
				assert.False(t, state.CapacityKnown, "a failed retry must invalidate the inventory read before that attempt")
				assert.True(t, state.BucketUsageKnown)
				assert.Equal(t, 2, remote.bucketCalls)
				return
			}
			// Persist a due retry and an unexecuted manual click before reopening
			// the actual control store. Neither may contact R2 on restart.
			require.NoError(t, m.store.update(func(state *controlState) error {
				for id, intent := range state.Uploads {
					intent.RetryAt = 1
					state.Uploads[id] = intent
				}
				return nil
			}))
			requests := remote.calls
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls)
			queued, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			dir := m.store.Dir
			require.NoError(t, m.store.Close())
			m.store, err = OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, m.Recover(context.Background()))
			_, err = m.Status(context.Background())
			require.NoError(t, err)
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls)
			finished, err = m.Task(queued.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", finished.Status)
			state, err = m.store.read()
			require.NoError(t, err)
			require.Len(t, state.Uploads, 1)
			assert.False(t, state.Config.Enabled)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old))
		})
	}
}

func TestRetentionRunsWhenDailyQuotaIsFullAndKeepsItsCount(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	old := addCloudFixture(remote, "old", time.Now().Unix()-8*86400)
	require.NoError(t, m.store.update(func(state *controlState) error {
		days := 7
		state.Config.RetentionDays = &days
		state.Config.DailyLimit = 1
		state.SuccessfulUploads[old.ID] = time.Now().Unix()
		return nil
	}))
	task, err := m.Enqueue(context.Background(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, []string{old.ID}, remote.removed)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	require.NotNil(t, state.Local)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old))
	assert.Equal(t, 1, state.Cleanup.DeletedCount)
}

func TestTaskReceiptsFollowCommittedControlState(t *testing.T) {
	m, _, _ := newBackupManagerFixture(t)
	var running, queued Task
	require.NoError(t, m.store.update(func(s *controlState) error {
		running = appendTask(s, TaskBackup, "")
		s.Tasks[len(s.Tasks)-1].Status = "running"
		queued = appendTask(s, TaskInventory, "")
		return nil
	}))
	require.NoError(t, m.taskPhase(running.ID, "uploading", 50))

	require.NoError(t, m.store.db.Exec(`CREATE TRIGGER refuse_receipt BEFORE UPDATE ON control_documents
		BEGIN SELECT RAISE(ABORT, 'receipt write refused'); END`).Error)
	require.Error(t, m.taskPhase(running.ID, "verifying", 80))
	task, err := m.Task(running.ID)
	require.NoError(t, err)
	assert.Equal(t, "uploading", task.Phase)
	require.NoError(t, m.store.db.Exec("DROP TRIGGER refuse_receipt").Error)
	require.NoError(t, m.finishTask(running, common.NewMessage("Failure at {{step}}", map[string]any{"step": "upload"})))
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)

	task, err = m.Task(running.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", task.Status)
	require.NotNil(t, task.ErrorMessage)
	assert.Equal(t, "upload", task.ErrorMessage.Params["step"])
	task, err = m.Task(queued.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", task.Status)
}

func TestClearTaskLogsOnlyRemovesConfirmedHistory(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	manifest := addCloudFixture(remote, "snapshot", time.Now().Unix())
	path := filepath.Join(m.store.Dir, "latest", manifest.ID+".archive")
	require.NoError(t, os.WriteFile(path, remote.content[manifest.ID], 0600))
	failed := Task{ID: uuid.NewString(), Type: TaskBackup, Status: "failed"}
	done := Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded"}
	pending := Task{ID: uuid.NewString(), Type: TaskBackup, Status: "pending"}
	running := Task{ID: uuid.NewString(), Type: TaskLocalRepair, Status: "running"}
	unknown := Task{ID: uuid.NewString(), Type: TaskLocalRepair, Status: "unknown"}
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.Enabled = false
		s.Tasks = []Task{failed, pending, unknown, running, done}
		s.Backups = []Backup{{Manifest: manifest, Restorable: true}}
		s.Local = &LocalCopy{Manifest: manifest, Path: path, Valid: true}
		s.SuccessfulUploads[manifest.ID] = manifest.UploadedAt
		return nil
	}))
	status, err := m.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{done.ID, failed.ID}, status.ClearableTaskIDs)

	// A task that finishes after the dialog opens must survive confirmation.
	newer := Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded"}
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Tasks = append(s.Tasks, newer)
		return nil
	}))
	for _, invalid := range [][]string{nil, {failed.ID, "invalid"}, make([]string, taskLogLimit+1)} {
		count, err := m.ClearTaskLogs(invalid)
		require.ErrorIs(t, err, ErrInvalidBackupLogSelection)
		assert.Zero(t, count)
	}
	ids := append(slices.Clone(status.ClearableTaskIDs), done.ID, pending.ID, running.ID, unknown.ID, uuid.NewString())
	before, err := m.store.read()
	require.NoError(t, err)
	require.NoError(t, m.store.db.Exec(`CREATE TRIGGER refuse_clear BEFORE UPDATE ON control_documents
		BEGIN SELECT RAISE(ABORT, 'control write refused'); END`).Error)
	deleted, err := m.ClearTaskLogs(ids)
	require.Error(t, err)
	assert.Zero(t, deleted)
	require.NoError(t, m.store.db.Exec("DROP TRIGGER refuse_clear").Error)
	deleted, err = m.ClearTaskLogs(ids)
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)

	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	deleted, err = m.ClearTaskLogs(ids)
	require.NoError(t, err)
	assert.Zero(t, deleted)
	after, err := m.store.read()
	require.NoError(t, err)
	before.Tasks = []Task{pending, unknown, running, newer}
	assert.Equal(t, before, after)
	_, err = m.Task(done.ID)
	assert.ErrorIs(t, err, errBackupTaskNotFound)
	require.NoError(t, verifyLocal(t.Context(), path, manifest))
	assert.Zero(t, remote.calls)
}

func TestClearTaskLogsPreservesRestorePreflightAndProgress(t *testing.T) {
	backupProjectionFixture(t)
	m, _, _ := newBackupManagerFixture(t)
	now := time.Now().Unix()
	valid := Task{ID: uuid.NewString(), Type: TaskPreflight, Status: "succeeded", Phase: "awaiting_confirmation"}
	expired := Task{ID: uuid.NewString(), Type: TaskPreflight, Status: "succeeded"}
	reconfigured := Task{ID: uuid.NewString(), Type: TaskPreflight, Status: "succeeded"}
	restore := Task{ID: uuid.NewString(), Type: TaskRestore, Status: "succeeded"}
	token := strings.Repeat("0", 64)
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Tasks = []Task{valid, expired, reconfigured, restore}
		s.Preflights[valid.ID] = savedPreflight{Preflight: Preflight{ID: valid.ID, ExpiresAt: now + 600}, Revision: s.Config.Revision}
		s.Preflights[expired.ID] = savedPreflight{Preflight: Preflight{ID: expired.ID, ExpiresAt: now - 1}, Revision: s.Config.Revision}
		s.Preflights[reconfigured.ID] = savedPreflight{Preflight: Preflight{ID: reconfigured.ID, ExpiresAt: now + 600}, Revision: s.Config.Revision - 1}
		s.Recovery = &recoveryRecord{TaskID: restore.ID, Phase: "completed", StatusTokenHash: tokenHash(token), StatusTokenExpiresAt: now + 600}
		s.ConsumedProofs[tokenHash("consumed proof")] = restore.ID
		return nil
	}))
	status, err := m.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{reconfigured.ID, expired.ID}, status.ClearableTaskIDs)
	count, err := m.ClearTaskLogs([]string{valid.ID, expired.ID, reconfigured.ID, restore.ID})
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	preflight, err := m.Preflight(valid.ID)
	require.NoError(t, err)
	assert.Equal(t, valid.ID, preflight.ID)
	receipt, err := m.RestoreStatus(restore.ID, token)
	require.NoError(t, err)
	assert.Equal(t, restore, receipt)

	require.NoError(t, m.store.update(func(s *controlState) error {
		delete(s.Preflights, valid.ID)
		s.Recovery.Phase, s.Recovery.StatusTokenExpiresAt = "committed", now-1
		return nil
	}))
	count, err = m.ClearTaskLogs([]string{valid.ID, restore.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	require.NoError(t, m.finishRestore(restore.ID, nil))
	count, err = m.ClearTaskLogs([]string{restore.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	require.NoError(t, m.finishTask(restore, nil), "an expired long-running restore can be cleared before the worker saves its final receipt")
	status, err = m.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{}, status.ClearableTaskIDs)
	s, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, restore.ID, s.ConsumedProofs[tokenHash("consumed proof")])
}

func TestBackupLogLimitProtectsRestoreReceiptsAndBoundsEachSelection(t *testing.T) {
	m, _, _ := newBackupManagerFixture(t)
	protected := Task{ID: uuid.NewString(), Type: TaskPreflight, Status: "succeeded"}
	awaitingProjection := Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded", ProjectionPending: true}
	history := make([]Task, taskLogLimit+2)
	for i := range history {
		history[i] = Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded"}
	}
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Preflights[protected.ID] = savedPreflight{Preflight: Preflight{ID: protected.ID, ExpiresAt: time.Now().Add(time.Hour).Unix()}, Revision: s.Config.Revision}
		s.Tasks = append([]Task{protected, awaitingProjection}, history...)
		return nil
	}))
	status, err := m.Status(t.Context())
	require.NoError(t, err)
	require.Len(t, status.ClearableTaskIDs, taskLogLimit)
	assert.Equal(t, history[len(history)-1].ID, status.ClearableTaskIDs[0])
	assert.Equal(t, history[2].ID, status.ClearableTaskIDs[taskLogLimit-1])
	require.NoError(t, m.store.update(func(s *controlState) error {
		appendTask(s, TaskInventory, "")
		return nil
	}))
	after, err := m.Status(t.Context())
	require.NoError(t, err)
	assert.Len(t, after.Tasks, taskLogLimit, "after a projection outage the excess must drain while protected tasks stay")
	_, err = m.Task(history[0].ID)
	assert.ErrorIs(t, err, errBackupTaskNotFound)
	count, err := m.ClearTaskLogs(status.ClearableTaskIDs)
	require.NoError(t, err)
	assert.Equal(t, taskLogLimit-3, count)
	status, err = m.Status(t.Context())
	require.NoError(t, err)
	assert.Empty(t, status.ClearableTaskIDs)
	_, err = m.Task(protected.ID)
	assert.NoError(t, err)
	_, err = m.Task(awaitingProjection.ID)
	assert.NoError(t, err)
}

func TestClearTaskLogsKeepsConcurrentTerminalSystemTaskProjection(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, _ := engineFixture(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
			m, _, _ := newBackupManagerFixture(t)
			task, err := m.Enqueue(t.Context(), TaskInventory, "")
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, db.Where("task_id = ?", task.ID).Delete(&model.SystemTask{}).Error) })

			// Cleanup must wait until the terminal receipt reaches the main DB.
			m.projectionMu.Lock()
			unlock := sync.OnceFunc(m.projectionMu.Unlock)
			defer unlock()
			wrote := make(chan struct{})
			signal := sync.OnceFunc(func() { close(wrote) })
			require.NoError(t, m.store.db.Callback().Update().After("gorm:update").Register("test:task_finished", func(*gorm.DB) { signal() }))
			finished := make(chan error, 1)
			go func() { finished <- m.finishTask(task, nil) }()
			select {
			case <-wrote:
			case err := <-finished:
				t.Fatalf("final receipt was not written: %v", err)
			}
			count, err := m.ClearTaskLogs([]string{task.ID})
			unlock()
			require.NoError(t, <-finished)
			require.NoError(t, err)
			assert.Zero(t, count)
			count, err = m.ClearTaskLogs([]string{task.ID})
			require.NoError(t, err)
			assert.Equal(t, 1, count)
			m.projectTasks(task) // A delayed queue notification cannot undo the result.
			projected, err := model.GetSystemTaskByTaskID(task.ID)
			require.NoError(t, err)
			require.NotNil(t, projected)
			assert.Equal(t, model.SystemTaskStatusSucceeded, projected.Status)
		})
	}
}

func TestFailedTerminalProjectionSurvivesRestartBeforeLogsCanBeCleared(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db, _ := engineFixture(t, dialect)
			require.NoError(t, db.AutoMigrate(&model.SystemTask{}))
			m, engine, remote := newBackupManagerFixture(t)
			var completed, restored, cancelled Task
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				completed = appendTask(state, TaskInventory, "")
				state.Tasks[len(state.Tasks)-1].Status = "running"
				restored = appendTask(state, TaskRestore, "")
				state.Tasks[len(state.Tasks)-1].Status = "running"
				state.Recovery = &recoveryRecord{TaskID: restored.ID, Phase: "committed"}
				cancelled = appendTask(state, TaskInventory, "")
				return nil
			}))
			m.projectTasks()
			var reject, release []string
			switch dialect {
			case "sqlite":
				reject = []string{`CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks BEGIN SELECT RAISE(ABORT, 'projection refused'); END`}
				release = []string{"DROP TRIGGER IF EXISTS backup_projection_reject"}
			case "mysql":
				reject = []string{`CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'projection refused'`}
				release = []string{"DROP TRIGGER IF EXISTS backup_projection_reject"}
			case "postgres":
				reject = []string{`CREATE FUNCTION backup_projection_reject() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'projection refused'; END $$`, `CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks FOR EACH ROW EXECUTE FUNCTION backup_projection_reject()`}
				release = []string{"DROP TRIGGER IF EXISTS backup_projection_reject ON system_tasks", "DROP FUNCTION IF EXISTS backup_projection_reject()"}
			}
			t.Cleanup(func() {
				for _, command := range release {
					assert.NoError(t, db.Exec(command).Error)
				}
			})
			for _, command := range reject {
				require.NoError(t, db.Exec(command).Error)
			}
			require.NoError(t, m.finishTask(completed, nil))
			require.NoError(t, m.finishRestore(restored.ID, nil))
			config, err := fixtureConfig(m)
			require.NoError(t, err)
			_, err = m.SaveConfig(ConfigInput{Config: config})
			require.NoError(t, err)
			restarted, err := m.Enqueue(t.Context(), TaskInventory, "")
			require.NoError(t, err)
			require.NoError(t, m.Recover(t.Context()))
			ids := []string{completed.ID, restored.ID, cancelled.ID, restarted.ID}
			t.Cleanup(func() { assert.NoError(t, db.Where("task_id IN ?", ids).Delete(&model.SystemTask{}).Error) })
			for _, id := range ids {
				task, err := m.Task(id)
				require.NoError(t, err)
				assert.True(t, task.terminal())
			}
			count, err := m.ClearTaskLogs(ids)
			require.NoError(t, err)
			require.Zero(t, count, "failed main-database projection must protect the authoritative terminal receipt")
			deadline := m.runNext(t.Context())
			assert.False(t, deadline.IsZero())
			assert.Equal(t, deadline, m.runNext(t.Context()), "projection retries must not continuously poll an unavailable database")
			dir := m.store.Dir
			require.NoError(t, m.Close())
			m, err = NewManager(dir, engine, &backupTestLifecycle{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, m.Close()) })
			for _, command := range release {
				require.NoError(t, db.Exec(command).Error)
			}
			m.runNext(t.Context()) // Only the main-database projection is retried.
			for i, id := range ids {
				projected, err := model.GetSystemTaskByTaskID(id)
				require.NoError(t, err)
				require.NotNil(t, projected)
				want := model.SystemTaskStatusSucceeded
				if i >= 2 {
					want = model.SystemTaskStatusFailed
				}
				assert.Equal(t, want, projected.Status)
			}
			count, err = m.ClearTaskLogs(ids)
			require.NoError(t, err)
			assert.Equal(t, len(ids), count)
			assert.True(t, m.runNext(t.Context()).IsZero())
			assert.Zero(t, engine.exports)
			assert.Zero(t, engine.restores)
			assert.Zero(t, remote.calls)
		})
	}
}

func TestProjectionAcknowledgmentPreservesChangedOrUncommittedReceipts(t *testing.T) {
	for _, failure := range []string{"newer receipt in the same second", "control acknowledgment rejected"} {
		t.Run(failure, func(t *testing.T) {
			backupProjectionFixture(t)
			m, _, _ := newBackupManagerFixture(t)
			task, err := m.Enqueue(t.Context(), TaskInventory, "")
			require.NoError(t, err)
			db := model.DB
			var stale Task
			require.NoError(t, db.Callback().Create().After("gorm:create").Register("test:change_projection_receipt", func(tx *gorm.DB) {
				projection, ok := tx.Statement.Dest.(*model.SystemTask)
				if !ok || projection.TaskID != task.ID {
					return
				}
				if failure == "control acknowledgment rejected" {
					require.NoError(t, m.store.db.Exec(`CREATE TRIGGER refuse_projection_ack BEFORE UPDATE ON control_documents
						BEGIN SELECT RAISE(ABORT, 'projection acknowledgment refused'); END`).Error)
					return
				}
				require.NoError(t, m.store.update(func(state *controlState) error {
					for i := range state.Tasks {
						if state.Tasks[i].ID == task.ID {
							stale = state.Tasks[i]
							// Deliberately keep UpdatedAt unchanged: seconds do not
							// distinguish the two authoritative task outcomes.
							state.Tasks[i].Status = "failed"
							state.Tasks[i].Error = "A newer terminal receipt"
						}
					}
					return nil
				}))
			}))
			t.Cleanup(func() { assert.NoError(t, db.Callback().Create().Remove("test:change_projection_receipt")) })
			require.NoError(t, m.finishTask(task, nil))
			require.NoError(t, db.Callback().Create().Remove("test:change_projection_receipt"))
			if failure == "control acknowledgment rejected" {
				require.NoError(t, m.store.db.Exec("DROP TRIGGER refuse_projection_ack").Error)
			}
			count, err := m.ClearTaskLogs([]string{task.ID})
			require.NoError(t, err)
			assert.Zero(t, count)
			m.projectTasks()
			projected, err := model.GetSystemTaskByTaskID(task.ID)
			require.NoError(t, err)
			require.NotNil(t, projected)
			if failure == "newer receipt in the same second" {
				assert.Equal(t, model.SystemTaskStatusFailed, projected.Status)
				assert.Equal(t, "A newer terminal receipt", projected.Error)
			} else {
				assert.Equal(t, model.SystemTaskStatusSucceeded, projected.Status)
			}
			count, err = m.ClearTaskLogs([]string{task.ID})
			require.NoError(t, err)
			assert.Equal(t, 1, count)
			if failure == "newer receipt in the same second" {
				m.projectTasks(stale)
				projected, err = model.GetSystemTaskByTaskID(task.ID)
				require.NoError(t, err)
				require.NotNil(t, projected)
				assert.Equal(t, model.SystemTaskStatusFailed, projected.Status, "a delayed older receipt cannot replace the result after cleanup")
			}
			var rows int64
			require.NoError(t, db.Model(&model.SystemTask{}).Where("task_id = ?", task.ID).Count(&rows).Error)
			assert.EqualValues(t, 1, rows, "a repeated projection must update the same system task")
		})
	}
}

func TestUnrelatedProjectionCannotPostponePendingReceiptRetry(t *testing.T) {
	backupProjectionFixture(t)
	m, engine, remote := newBackupManagerFixture(t)
	older := Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded", ProjectionPending: true}
	notification := Task{ID: uuid.NewString(), Type: TaskInventory, Status: "running"}
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		state.Tasks = []Task{older, notification}
		return nil
	}))
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks
		BEGIN SELECT RAISE(ABORT, 'projection refused'); END`).Error)
	expired := time.Now().Add(-time.Minute)
	m.projectionRetryAt = expired
	m.projectTasks(notification)
	assert.Equal(t, expired, m.projectionRetryAt, "ordinary progress must not postpone an expired retry for another task")
	m.runNext(t.Context())
	retried := m.projectionRetryAt
	assert.True(t, retried.After(expired), "an actual failed retry must schedule the next bounded attempt")
	m.projectTasks(notification)
	assert.Equal(t, retried, m.projectionRetryAt)
	assert.Equal(t, retried, m.runNext(t.Context()))
	require.NoError(t, model.DB.Exec("DROP TRIGGER backup_projection_reject").Error)
	m.projectionRetryAt = expired
	m.runNext(t.Context())
	projected, err := model.GetSystemTaskByTaskID(older.ID)
	require.NoError(t, err)
	require.NotNil(t, projected)
	assert.Equal(t, model.SystemTaskStatusSucceeded, projected.Status)
	assert.Zero(t, engine.exports)
	assert.Zero(t, engine.restores)
	assert.Zero(t, remote.calls)
}

func TestMainDatabaseRestoreRebuildsAllRetainedTaskProjections(t *testing.T) {
	db, engine := engineFixture(t, "sqlite")
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &engineBalance{}))
	require.NoError(t, db.Create(&engineBalance{ID: 1, Value: 10}).Error)
	// The old snapshot contains no task history and rejects future projections.
	// The actual replacement therefore loses every previously acknowledged row.
	require.NoError(t, db.Exec(`CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks
		BEGIN SELECT RAISE(ABORT, 'projection refused'); END`).Error)
	path := filepath.Join(t.TempDir(), "before-history.archive")
	archive, err := engine.Export(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, db.Exec("DROP TRIGGER backup_projection_reject").Error)
	require.NoError(t, db.Model(&engineBalance{}).Where("id = ?", 1).Update("value", 20).Error)
	info, err := engine.Probe(t.Context())
	require.NoError(t, err)
	m, _, remote := newBackupManagerFixture(t)
	m.engine = engine
	m.lifecycle.(*backupTestLifecycle).useGate = true
	manifest := Manifest{ID: uuid.NewString(), DeploymentID: remote.namespace, Engine: info.Engine,
		DatabaseName: info.Name, DatabaseVersion: info.Version, ToolVersion: archive.ToolVersion,
		ArchiveVersion: ArchiveVersion, ArchiveFormat: archive.Format, SnapshotAt: archive.SnapshotAt,
		Size: archive.Size, SHA256: archive.SHA256, VerifiedAt: time.Now().Unix()}
	remote.objects[manifest.ID] = manifest
	remote.content[manifest.ID], err = os.ReadFile(path)
	require.NoError(t, err)
	history := make([]Task, 120)
	ids := make([]string, len(history))
	for i := range history {
		history[i] = Task{ID: uuid.NewString(), Type: TaskInventory, Status: "succeeded", Phase: "completed", Progress: 100}
		ids[i] = history[i].ID
	}
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		state.Tasks = history
		return nil
	}))
	m.projectTasks(history...)
	var count int64
	require.NoError(t, db.Model(&model.SystemTask{}).Where("task_id IN ?", ids).Count(&count).Error)
	require.EqualValues(t, len(ids), count)
	preflightTask, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(t.Context())
	preflight, err := m.Preflight(preflightTask.ID)
	require.NoError(t, err)
	restore, _, err := m.BeginRestore(t.Context(), preflight.ID, "projection-history-proof")
	require.NoError(t, err)
	m.runNext(t.Context())
	receipt, err := m.Task(restore.ID)
	require.NoError(t, err)
	require.Equal(t, "succeeded", receipt.Status, receipt.Error)
	assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase, "display failure cannot keep a safely committed database offline")
	var balance engineBalance
	require.NoError(t, model.DB.First(&balance, 1).Error)
	assert.EqualValues(t, 10, balance.Value)
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("task_id IN ?", ids).Count(&count).Error)
	assert.Zero(t, count)
	cleared, err := m.ClearTaskLogs(ids)
	require.NoError(t, err)
	assert.Zero(t, cleared, "all retained receipts, including those older than 100 tasks, remain protected after overwrite")
	state, err := m.store.read()
	require.NoError(t, err)
	for _, task := range state.Tasks {
		assert.True(t, task.ProjectionPending, task.ID)
	}
	require.NoError(t, model.DB.Exec("DROP TRIGGER backup_projection_reject").Error)
	m.projectionRetryAt = time.Time{}
	m.runNext(t.Context())
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("task_id IN ?", ids).Count(&count).Error)
	assert.EqualValues(t, len(ids), count)
	cleared, err = m.ClearTaskLogs(ids)
	require.NoError(t, err)
	assert.Equal(t, len(ids), cleared)
}

func TestLegacyCommittedRestoreRebuildsAllRetainedTaskProjections(t *testing.T) {
	for _, phase := range []string{"committed", "rollback_committed"} {
		t.Run(phase, func(t *testing.T) {
			backupProjectionFixture(t)
			m, engine, remote := newBackupManagerFixture(t)
			m.lifecycle.(*backupTestLifecycle).useGate = true
			ids := make([]string, 120)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				for i := range ids {
					ids[i] = uuid.NewString()
					state.Tasks = append(state.Tasks, Task{ID: ids[i], Type: TaskInventory, Status: "succeeded"})
				}
				restored := appendTask(state, TaskRestore, "")
				state.Recovery = &recoveryRecord{TaskID: restored.ID, Phase: phase}
				return nil
			}))
			require.NoError(t, model.DB.Exec(`CREATE TRIGGER backup_projection_reject BEFORE INSERT ON system_tasks
				BEGIN SELECT RAISE(ABORT, 'projection refused'); END`).Error)
			require.NoError(t, m.store.db.Exec(`CREATE TRIGGER refuse_restore_completion BEFORE UPDATE ON control_documents
				WHEN json_extract(NEW.value, '$.recovery.phase') IN ('completed', 'failed')
				BEGIN SELECT RAISE(ABORT, 'restore completion refused'); END`).Error)
			require.NoError(t, common.BusinessWork.HoldOnStartup(1))
			require.Error(t, m.Recover(t.Context()))
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, phase, state.Recovery.Phase)
			for _, task := range state.Tasks[:len(ids)] {
				assert.True(t, task.ProjectionPending, "invalidation must commit before the recovery marker can be finalized")
			}
			dir := m.store.Dir
			require.NoError(t, m.store.Close())
			m.store, err = OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, m.store.db.Exec("DROP TRIGGER refuse_restore_completion").Error)
			require.NoError(t, common.BusinessWork.HoldOnStartup(2))
			require.NoError(t, m.Recover(t.Context()))
			m.projectTasks()
			assert.Equal(t, common.MaintenanceOpen, common.BusinessWork.Status().Phase)
			cleared, err := m.ClearTaskLogs(ids)
			require.NoError(t, err)
			assert.Zero(t, cleared)
			require.NoError(t, model.DB.Exec("DROP TRIGGER backup_projection_reject").Error)
			m.projectTasks()
			var count int64
			require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("task_id IN ?", ids).Count(&count).Error)
			assert.EqualValues(t, len(ids), count)
			cleared, err = m.ClearTaskLogs(ids)
			require.NoError(t, err)
			assert.Equal(t, len(ids), cleared)
			assert.Zero(t, engine.exports)
			assert.Zero(t, engine.restores, "committed recovery must never repeat an overwrite for projection repair")
			assert.Zero(t, remote.calls)
		})
	}
}

func TestDailyLedgerUsesSavedTimezoneAndSurvivesMainHistoryAbsence(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	require.NoError(t, err)
	when := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	require.NoError(t, store.update(func(state *controlState) error {
		state.Config.Timezone = "Asia/Shanghai"
		state.Config.SecretAccessKey = "never-export-this-r2-secret"
		state.SuccessfulUploads["first"] = when.Add(-time.Second).Unix()
		state.SuccessfulUploads["second"] = when.Unix()
		state.Tasks = nil
		return nil
	}))
	state, err := store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, when))
	public, err := common.Marshal(state.Config)
	require.NoError(t, err)
	assert.NotContains(t, string(public), "never-export")
	dir := store.Dir
	require.NoError(t, store.Close())
	disk, err := os.ReadFile(filepath.Join(dir, "control", "state.sqlite"))
	require.NoError(t, err)
	assert.NotContains(t, string(disk), "never-export-this-r2-secret")
	store, err = OpenStore(dir)
	require.NoError(t, err)
	defer store.Close()
	state, err = store.read()
	require.NoError(t, err)
	assert.Equal(t, "never-export-this-r2-secret", state.Config.SecretAccessKey)
	assert.Equal(t, 1, dailyUsed(state, when))
	assert.Empty(t, state.Tasks)
}

func TestLostUploadResponseReconcilesOnceAcrossDays(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	manifest := addCloudFixture(remote, "lost response", time.Now().Unix()-86400)
	manifest.VerifiedAt = 0
	remote.objects[manifest.ID] = manifest
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Uploads[manifest.ID] = uploadIntent{Manifest: manifest, Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID}
		return nil
	}))
	var task Task
	require.NoError(t, m.store.update(func(state *controlState) error {
		task = appendTask(state, TaskInventory, "")
		return nil
	}))
	var err error
	m.runNext(context.Background())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	assert.Empty(t, state.Uploads)
	_, err = m.Enqueue(context.Background(), TaskInventory, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	state, err = m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	assert.Zero(t, remote.uploads)
}

func TestManualBackupDoesNotShiftScheduleAndRepeatedClicksDeduplicate(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			next := time.Now().Add(time.Hour).Unix()
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = enabled
				state.Config.ScheduleEnabled = true
				state.NextBackupAt = next
				return nil
			}))
			first, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			second, err := m.Enqueue(context.Background(), TaskBackup, "")
			require.NoError(t, err)
			assert.Equal(t, first.ID, second.ID)
			m.runNext(context.Background())
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, next, state.NextBackupAt)
			assert.Equal(t, enabled, state.Config.Enabled)
			assert.Equal(t, 1, remote.uploads)
		})
	}
}

func TestManualRestoreDisabledRequiresSeparateConfirmation(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-48*time.Hour).Unix())
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		state.Config.CapacityBytes, state.Config.DailyLimit = 0, 0
		state.Config.ScheduleEnabled = true
		days := 1
		state.Config.RetentionDays = &days
		state.NextBackupAt = 1
		state.SuccessfulUploads[manifest.ID] = time.Now().Unix()
		return nil
	}))
	before, err := m.store.read()
	require.NoError(t, err)
	_, err = m.Enqueue(context.Background(), TaskRestore, manifest.ID)
	require.EqualError(t, err, "Unknown database backup operation", "a restore cannot skip the separate confirmation entry point")
	preflightTask, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(context.Background())
	finished, err := m.Task(preflightTask.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, "awaiting_confirmation", finished.Phase)
	preflight, err := m.Preflight(preflightTask.ID)
	require.NoError(t, err)
	assert.Equal(t, manifest.ID, preflight.BackupID)
	assert.Equal(t, manifest.SnapshotAt, preflight.Manifest.SnapshotAt)
	assert.Equal(t, "test-main", preflight.TargetName)
	assert.Equal(t, strings.Repeat("a", 64), preflight.TargetFingerprint)
	assert.Equal(t, 1, remote.downloads)
	assert.Equal(t, 1, engine.validations)
	assert.Zero(t, engine.exports)
	assert.Zero(t, engine.restores)
	lifecycle := m.lifecycle.(*backupTestLifecycle)
	assert.Zero(t, lifecycle.frozen)
	requests := remote.calls
	m.runNext(context.Background())
	assert.Equal(t, requests, remote.calls)
	_, _, err = m.BeginRestore(context.Background(), preflight.ID, "")
	require.EqualError(t, err, "A database restore authorization is required")
	assert.Zero(t, lifecycle.frozen)
	// BeginRestore receives an authorization receipt already verified by the
	// session-bound step-up service; HTTP proof verification is tested there.
	task, token, err := m.BeginRestore(context.Background(), preflight.ID, "verified-single-use-receipt")
	require.NoError(t, err)
	assert.Equal(t, "pending", task.Status)
	assert.Zero(t, lifecycle.frozen)
	m.runNext(context.Background())
	result, err := m.RestoreStatus(task.ID, token)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", result.Status, result.Error)
	assert.Equal(t, 1, engine.restores)
	assert.Equal(t, 1, engine.exports, "only the confirmed restore creates a rollback point")
	assert.Equal(t, 1, lifecycle.frozen)
	assert.Equal(t, 1, lifecycle.reloaded)
	assert.Equal(t, 1, lifecycle.resumed)
	assert.Equal(t, requests, remote.calls, "confirmed restore uses the preflight material without starting background R2 work")
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, before.Config, state.Config)
	assert.Equal(t, before.NextBackupAt, state.NextBackupAt)
	assert.Equal(t, before.SuccessfulUploads, state.SuccessfulUploads)
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, m.Recover(context.Background()))
	m.runNext(context.Background())
	_, _, err = m.BeginRestore(context.Background(), preflight.ID, "verified-single-use-receipt")
	require.EqualError(t, err, "This restore authorization has already been used")
	assert.Equal(t, requests, remote.calls)
	assert.Equal(t, 1, engine.restores)
}

func TestManualRestoreDisabledRejectsExpiredOrChangedPreflight(t *testing.T) {
	for _, change := range []string{"expired", "target changed", "configuration changed"} {
		t.Run(change, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-time.Hour).Unix())
			require.NoError(t, m.store.update(func(state *controlState) error { state.Config.Enabled = false; return nil }))
			task, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(context.Background())
			_, err = m.Preflight(task.ID)
			require.NoError(t, err)
			requests := remote.calls
			expected := "Restore preflight expired; run it again"
			switch change {
			case "expired":
				require.NoError(t, m.store.update(func(state *controlState) error {
					preflight := state.Preflights[task.ID]
					preflight.ExpiresAt = 1
					state.Preflights[task.ID] = preflight
					return nil
				}))
			case "target changed":
				engine.fingerprint = strings.Repeat("b", 64)
				expected = "The target database changed after restore preflight"
			case "configuration changed":
				config, err := fixtureConfig(m)
				require.NoError(t, err)
				config.Prefix = "new-api/changed"
				_, err = m.SaveConfig(ConfigInput{Config: config})
				require.NoError(t, err)
			}
			_, _, err = m.BeginRestore(context.Background(), task.ID, "verified-receipt")
			require.EqualError(t, err, expected)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Nil(t, state.Recovery)
			assert.Empty(t, state.ConsumedProofs)
			m.runNext(context.Background())
			assert.Equal(t, requests, remote.calls)
			assert.Zero(t, engine.exports)
			assert.Zero(t, engine.restores)
			assert.Zero(t, m.lifecycle.(*backupTestLifecycle).frozen)
		})
	}
}

func TestManualRestoreDisabledRechecksQueuedAuthorizationAndDoesNotRestart(t *testing.T) {
	for _, change := range []string{"expired", "target changed", "configuration locked", "executor restarted"} {
		t.Run(change, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-time.Hour).Unix())
			require.NoError(t, m.store.update(func(state *controlState) error { state.Config.Enabled = false; return nil }))
			preflightTask, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(context.Background())
			task, _, err := m.BeginRestore(context.Background(), preflightTask.ID, "verified-receipt")
			require.NoError(t, err)
			requests := remote.calls
			switch change {
			case "expired":
				require.NoError(t, m.store.update(func(state *controlState) error { state.Recovery.Preflight.ExpiresAt = 1; return nil }))
			case "target changed":
				engine.fingerprint = strings.Repeat("b", 64)
			case "configuration locked":
				original, err := fixtureConfig(m)
				require.NoError(t, err)
				next := original
				next.Prefix = "new-api/changed"
				_, err = m.SaveConfig(ConfigInput{Config: next})
				require.EqualError(t, err, "Backup settings cannot change during database restoration")
				current, err := fixtureConfig(m)
				require.NoError(t, err)
				assert.Equal(t, original, current)
			case "executor restarted":
				dir := m.store.Dir
				require.NoError(t, m.store.Close())
				m.store, err = OpenStore(dir)
				require.NoError(t, err)
				require.NoError(t, m.Recover(context.Background()))
			}
			m.runNext(context.Background())
			result, err := m.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, requests, remote.calls)
			if change == "configuration locked" {
				assert.Equal(t, "succeeded", result.Status, result.Error)
				assert.Equal(t, 1, engine.restores, "the original confirmed target remains authorized")
			} else {
				assert.Equal(t, "failed", result.Status)
				assert.Zero(t, engine.restores)
				assert.Zero(t, engine.exports)
				assert.Zero(t, m.lifecycle.(*backupTestLifecycle).frozen)
			}
			_, _, err = m.BeginRestore(context.Background(), preflightTask.ID, "verified-receipt")
			require.EqualError(t, err, "This restore authorization has already been used")
		})
	}
}

func TestRestoreFailureRollsBackBeforeReleasingAndProofCannotReplay(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			require.NoError(t, m.store.update(func(state *controlState) error { state.Config.Enabled = enabled; return nil }))
			manifest := addCloudFixture(remote, "snapshot", time.Now().Unix()-100)
			preflightTask, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(context.Background())
			preflight, err := m.Preflight(preflightTask.ID)
			require.NoError(t, err)
			engine.restoreError = true
			task, token, err := m.BeginRestore(context.Background(), preflight.ID, "one-use-proof")
			require.NoError(t, err)
			_, _, err = m.BeginRestore(context.Background(), preflight.ID, "one-use-proof")
			require.Error(t, err)
			_, err = m.RestoreStatus(task.ID, "wrong-token")
			require.Error(t, err)
			m.runNext(context.Background())
			result, err := m.RestoreStatus(task.ID, token)
			require.NoError(t, err)
			assert.Equal(t, "failed", result.Status)
			assert.Equal(t, 2, engine.restores)
			lifecycle := m.lifecycle.(*backupTestLifecycle)
			assert.Equal(t, 1, lifecycle.frozen)
			assert.Equal(t, 1, lifecycle.reloaded)
			assert.Equal(t, 1, lifecycle.resumed)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, "failed", state.Recovery.Phase)
			assert.Equal(t, task.ID, state.ConsumedProofs[tokenHash("one-use-proof")])
		})
	}
}

func TestRestorePluginReloadFailureWaitsForSafeRollback(t *testing.T) {
	for _, reloadFailures := range []int{1, 2} {
		t.Run(strconv.Itoa(reloadFailures), func(t *testing.T) {
			manager, engine, remote := newBackupManagerFixture(t)
			lifecycle := manager.lifecycle.(*backupTestLifecycle)
			lifecycle.reloadFailures = reloadFailures
			require.NoError(t, manager.store.update(func(state *controlState) error {
				state.Config.Enabled = false
				return nil
			}))
			manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-time.Hour).Unix())
			preflight, err := manager.Enqueue(t.Context(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			manager.runNext(t.Context())
			task, _, err := manager.BeginRestore(t.Context(), preflight.ID, "plugin-reload-proof")
			require.NoError(t, err)
			manager.runNext(t.Context())
			assert.Equal(t, 2, engine.restores, "a plugin reload failure restores the verified rollback point")
			state, err := manager.store.read()
			require.NoError(t, err)
			require.NotNil(t, state.Recovery)
			if reloadFailures == 2 {
				assert.Zero(t, lifecycle.resumed, "a failed rollback reload cannot release the nodes")
				assert.Equal(t, "rolling_back", state.Recovery.Phase)
				require.NoError(t, verifyLocal(t.Context(), state.Recovery.RollbackPath, state.Recovery.Rollback))
				status, err := manager.Task(task.ID)
				require.NoError(t, err)
				assert.Equal(t, "running", status.Status)
				assert.Equal(t, "rolling_back", status.Phase)
				requests := remote.calls
				lifecycle.reloadFailures = 0
				manager.runNext(t.Context())
				assert.Equal(t, requests, remote.calls, "local compensation does not need R2")
			}
			status, err := manager.Task(task.ID)
			require.NoError(t, err)
			assert.Equal(t, "failed", status.Status)
			assert.Equal(t, "Failed to load plugins", status.Error)
			assert.Equal(t, "The previous database was recovered", status.Result)
			assert.Equal(t, 1, lifecycle.resumed, "service is released only after the rollback reload succeeds")
			state, err = manager.store.read()
			require.NoError(t, err)
			assert.Equal(t, "failed", state.Recovery.Phase)
			assert.Len(t, state.ConsumedProofs, 1)
		})
	}
}

func TestCleanupRecordsPartialDeletionAndRetriesOnlyOwnedManifest(t *testing.T) {
	for _, failure := range []string{"manifest deletion", "lost manifest delete response", "inventory refresh"} {
		t.Run(failure, func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			old := addCloudFixture(remote, "old", time.Now().Unix()-8*86400)
			switch failure {
			case "manifest deletion":
				remote.manifestDeleteError = true
			case "lost manifest delete response":
				remote.manifestDeleteError = true
				remote.afterDelete = func() { delete(remote.objects, old.ID) }
			case "inventory refresh":
				remote.afterDelete = func() { remote.listError = true }
			}
			require.NoError(t, m.store.update(func(state *controlState) error {
				days := 7
				state.Config.RetentionDays = &days
				return nil
			}))
			_, err := m.Enqueue(context.Background(), TaskCleanup, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Equal(t, 1, state.Cleanup.DeletedCount)
			assert.Equal(t, old.Size, state.Cleanup.FreedBytes)
			assert.Zero(t, state.UsedBytes)
			assert.NotEmpty(t, state.Cleanup.Error)
			if failure == "manifest deletion" {
				assert.Contains(t, state.PendingManifestDeletes, old.ID)
			}
			require.NotNil(t, state.Local, state.Cleanup.Error)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old))
			remote.manifestDeleteError, remote.listError, remote.afterDelete = false, false, nil
			require.NoError(t, m.store.update(func(state *controlState) error {
				appendTask(state, TaskInventory, "")
				return nil
			}))
			m.runNext(context.Background())
			state, err = m.store.read()
			require.NoError(t, err)
			assert.Empty(t, state.PendingManifestDeletes)
			assert.NotContains(t, remote.objects, old.ID)
			assert.Equal(t, []string{old.ID}, remote.removed)
		})
	}
}

func TestDeletionReceiptFailureInvalidatesUsageUntilRestartInventory(t *testing.T) {
	m, _, cloud := newBackupManagerFixture(t)
	item := addCloudFixture(cloud, "old", time.Now().Unix()-100)
	cfg, err := fixtureConfig(m)
	require.NoError(t, err)
	task, err := m.Enqueue(t.Context(), TaskInventory, "")
	require.NoError(t, err)
	inv, err := m.inventory(t.Context(), cloud, task.ID, cfg)
	require.NoError(t, err)
	cloud.afterDelete = func() {
		require.NoError(t, m.store.db.Exec("CREATE TRIGGER refuse_delete_receipt BEFORE UPDATE ON control_documents BEGIN SELECT RAISE(ABORT, 'disk full'); END").Error)
	}
	deleted, err := m.deleteBackup(t.Context(), cloud, inv.Backups[0], inv, cfg, false)
	require.Error(t, err)
	require.True(t, deleted.ArchiveDeleted && deleted.ManifestDeleted)
	require.NoError(t, m.store.db.Exec("DROP TRIGGER refuse_delete_receipt").Error)
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	state, err := m.store.read()
	require.NoError(t, err)
	assert.False(t, state.CapacityKnown)
	assert.Contains(t, state.PendingManifestDeletes, item.ID)
	require.NoError(t, m.Recover(t.Context()))
	m.runNext(t.Context())
	state, err = m.store.read()
	require.NoError(t, err)
	assert.True(t, state.CapacityKnown)
	assert.Zero(t, state.UsedBytes)
	assert.Empty(t, state.PendingManifestDeletes)
	assert.Equal(t, []string{item.ID}, cloud.removed)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, item))
}

func TestDisabledDuringLastCopyDownloadStopsDeletion(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	old := addCloudFixture(remote, "old", time.Now().Unix()-8*86400)
	require.NoError(t, m.store.update(func(state *controlState) error {
		days := 7
		state.Config.RetentionDays = &days
		return nil
	}))
	remote.afterDownload = func() {
		config, err := fixtureConfig(m)
		require.NoError(t, err)
		config.Enabled = false
		_, err = m.SaveConfig(ConfigInput{Config: config})
		require.NoError(t, err)
	}
	_, err := m.Enqueue(context.Background(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Contains(t, remote.content, old.ID)
	assert.Empty(t, remote.removed)
	assert.Zero(t, state.Cleanup.NextRunAt)
	calls := remote.calls
	m.runNext(context.Background())
	assert.Equal(t, calls, remote.calls)
}

func TestUploadListingFailureBacksOffWithoutBlockingRetention(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	old := addCloudFixture(remote, "old", time.Now().Unix()-8*86400)
	require.NoError(t, m.store.update(func(state *controlState) error {
		days := 7
		state.Config.RetentionDays = &days
		state.Uploads["missing"] = uploadIntent{Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Attempts: 1}
		return nil
	}))
	remote.listError = true
	require.NoError(t, m.store.update(func(state *controlState) error {
		appendTask(state, TaskInventory, "")
		return nil
	}))
	m.runNext(context.Background())
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Greater(t, nextWork(state, time.Now()).Unix(), time.Now().Unix())
	assert.Equal(t, 1, state.Uploads["missing"].Attempts)
	remote.listError = false
	_, err = m.Enqueue(context.Background(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	assert.Equal(t, []string{old.ID}, remote.removed)
}

func TestCorruptCloudObjectStaysUnavailableAfterRefresh(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Config.Enabled = enabled
				state.BucketUsageKnown = true
				return nil
			}))
			manifest := addCloudFixture(remote, "good", time.Now().Unix()-100)
			remote.content[manifest.ID] = []byte("evil")
			remote.manifestWriteError = true
			task, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(context.Background())
			state, err := m.store.read()
			require.NoError(t, err)
			task, err = m.Task(task.ID)
			require.NoError(t, err)
			assert.Contains(t, task.Error, ErrBackupChecksum.Error())
			assert.Contains(t, task.Error, "Injected manifest write failure")
			assert.False(t, state.BucketUsageKnown, "rewriting invalid metadata makes the previous measurement stale")
			assert.Zero(t, remote.bucketCalls, "restore preflight must not acquire a whole-bucket scan delay")
			_, err = m.Enqueue(context.Background(), TaskInventory, "")
			require.NoError(t, err)
			m.runNext(context.Background())
			state, err = m.store.read()
			require.NoError(t, err)
			require.Len(t, state.Backups, 1)
			assert.False(t, state.Backups[0].Restorable)
			assert.Equal(t, manifest.Size, state.UsedBytes)
		})
	}
	t.Run("local marker cannot be saved", func(t *testing.T) {
		m, _, remote := newBackupManagerFixture(t)
		manifest := addCloudFixture(remote, "good", time.Now().Unix()-100)
		remote.content[manifest.ID] = []byte("bad!")
		require.NoError(t, m.store.db.Exec(`CREATE TRIGGER refuse_corrupt_marker BEFORE UPDATE ON control_documents
			WHEN EXISTS (SELECT 1 FROM json_each(NEW.value, '$.invalid_backups'))
			BEGIN SELECT RAISE(ABORT, 'Injected control marker write failure'); END`).Error)
		task, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
		require.NoError(t, err)
		m.runNext(t.Context())
		task, err = m.Task(task.ID)
		require.NoError(t, err)
		assert.Contains(t, task.Error, ErrBackupChecksum.Error())
		assert.Contains(t, task.Error, "Injected control marker write failure")
		assert.Zero(t, remote.objects[manifest.ID].VerifiedAt)
	})
	t.Run("configuration changes before corrupt download returns", func(t *testing.T) {
		m, _, remote := newBackupManagerFixture(t)
		manifest := addCloudFixture(remote, "good", time.Now().Unix()-100)
		remote.content[manifest.ID] = []byte("bad!")
		remote.afterDownload = func() {
			config, err := fixtureConfig(m)
			require.NoError(t, err)
			config.Prefix = "new-api/changed"
			_, err = m.SaveConfig(ConfigInput{Config: config})
			require.NoError(t, err)
		}
		task, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
		require.NoError(t, err)
		m.runNext(t.Context())
		task, err = m.Task(task.ID)
		require.NoError(t, err)
		assert.Contains(t, task.Error, ErrBackupChecksum.Error())
		assert.Equal(t, manifest.VerifiedAt, remote.objects[manifest.ID].VerifiedAt)
		state, err := m.store.read()
		require.NoError(t, err)
		assert.Empty(t, state.InvalidBackups)
		assert.Empty(t, state.Backups)
	})

}

func TestRestoreOnlineFailureReleasesRecordAndCommittedRestartKeepsSuccess(t *testing.T) {
	for _, phase := range []string{"queued", "committed", "rollback_committed"} {
		t.Run(phase, func(t *testing.T) {
			m, engine, remote := newBackupManagerFixture(t)
			manifest := addCloudFixture(remote, "snapshot", time.Now().Unix()-100)
			preflightTask, err := m.Enqueue(context.Background(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(context.Background())
			task, _, err := m.BeginRestore(context.Background(), preflightTask.ID, "proof")
			require.NoError(t, err)
			state, err := m.store.read()
			require.NoError(t, err)
			if phase == "queued" {
				require.NoError(t, os.Remove(state.Recovery.Preflight.FilePath))
				m.runNext(context.Background())
				state, err = m.store.read()
				require.NoError(t, err)
				assert.Equal(t, "failed", state.Recovery.Phase)
				assert.Zero(t, m.lifecycle.(*backupTestLifecycle).frozen)
				_, err = m.SaveConfig(ConfigInput{Config: state.Config})
				require.NoError(t, err)
			} else {
				require.NoError(t, m.store.update(func(state *controlState) error {
					state.Recovery.Phase = phase
					return nil
				}))
				require.NoError(t, m.Recover(context.Background()))
				result, err := m.Task(task.ID)
				require.NoError(t, err)
				if phase == "rollback_committed" {
					assert.Equal(t, "failed", result.Status)
					assert.Equal(t, "The previous database was recovered", result.Result)
					assert.Equal(t, "The database restore was interrupted", result.Error)
				} else {
					assert.Equal(t, "succeeded", result.Status)
					assert.Equal(t, "completed", result.Phase)
				}
				assert.Zero(t, engine.restores)
			}
		})
	}
}

func TestRestoreReleaseRetriesKeepOutcomeAndNeverRepeatReplacement(t *testing.T) {
	for _, tc := range []struct {
		phase, outcome, failure string
		replacements            int
	}{
		{"aborting", "failed", "Injected drain failure", 0},
		{"committed", "succeeded", "", 1},
		{"rollback_committed", "failed", "Injected restore failure", 2},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			m, engine, cloud := newBackupManagerFixture(t)
			lifecycle := m.lifecycle.(*backupTestLifecycle)
			lifecycle.drainFailure, lifecycle.resumeFailure = tc.phase == "aborting", true
			engine.restoreError = tc.phase == "rollback_committed"
			require.NoError(t, m.store.update(func(s *controlState) error { s.Config.Enabled = false; return nil }))
			manifest := addCloudFixture(cloud, "snapshot", time.Now().Unix()-100)
			preflight, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
			require.NoError(t, err)
			m.runNext(t.Context())
			task, token, err := m.BeginRestore(t.Context(), preflight.ID, "release-proof")
			require.NoError(t, err)
			requests := cloud.calls
			m.runNext(t.Context())
			dir := m.store.Dir
			for range 2 {
				status, err := m.RestoreStatus(task.ID, token)
				require.NoError(t, err)
				assert.Equal(t, "running", status.Status)
				assert.Equal(t, tc.phase, status.Phase)
				assert.Equal(t, tc.replacements, engine.restores)
				require.NoError(t, m.store.Close())
				m.store, err = OpenStore(dir)
				require.NoError(t, err)
				require.NoError(t, m.Recover(t.Context()))
			}
			lifecycle.resumeFailure = false
			m.runNext(t.Context())
			status, err := m.RestoreStatus(task.ID, token)
			require.NoError(t, err)
			assert.Equal(t, tc.outcome, status.Status)
			assert.Equal(t, tc.failure, status.Error)
			assert.Equal(t, tc.replacements, engine.restores)
			assert.Equal(t, requests, cloud.calls)
			if tc.phase == "rollback_committed" {
				assert.Equal(t, "The previous database was recovered", status.Result)
			}
		})
	}
}

func TestResumeRetryPreservesNewlyQueuedManualTasks(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.Enabled = false
		task := appendTask(state, TaskRestore, "")
		state.Tasks[len(state.Tasks)-1].Status = "running"
		state.Recovery = &recoveryRecord{TaskID: task.ID, Phase: "committed"}
		return nil
	}))
	inventory, err := m.Enqueue(context.Background(), TaskInventory, "")
	require.NoError(t, err)
	m.runNext(context.Background())
	queued, err := m.Task(inventory.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", queued.Status)
	m.runNext(context.Background())
	finished, err := m.Task(inventory.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, 1, remote.bucketCalls)
	assert.Zero(t, engine.restores)
}

func TestPendingUploadReconciliationSharesDailyQuota(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	require.NoError(t, m.store.update(func(state *controlState) error {
		state.Config.DailyLimit = 1
		for _, value := range []string{"one", "two"} {
			manifest := addCloudFixture(remote, value, time.Now().Unix()-100)
			delete(remote.objects, manifest.ID)
			delete(remote.content, manifest.ID)
			manifest.VerifiedAt, manifest.UploadedAt = 0, 0
			path := filepath.Join(m.store.Dir, "work", manifest.ID+".archive")
			require.NoError(t, os.WriteFile(path, []byte(value), 0600))
			state.Uploads[manifest.ID] = uploadIntent{Manifest: manifest, Bucket: state.Config.Bucket, Prefix: state.Config.Prefix, AccountID: state.Config.AccountID, Path: path, Attempts: 1}
		}
		return nil
	}))
	require.NoError(t, m.store.update(func(state *controlState) error {
		appendTask(state, TaskInventory, "")
		return nil
	}))
	m.runNext(context.Background())
	state, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, remote.uploads)
	assert.Equal(t, 1, dailyUsed(state, time.Now()))
	require.Len(t, state.Uploads, 1)
	for _, intent := range state.Uploads {
		assert.Greater(t, intent.RetryAt, time.Now().Unix())
	}
}

func TestRetryRechecksLateCompletionAndPreservesUnreadableStaging(t *testing.T) {
	for _, change := range []string{"completion", "unreadable"} {
		t.Run(change, func(t *testing.T) {
			m, _, cloud := newBackupManagerFixture(t)
			item := addCloudFixture(cloud, "pending", time.Now().Unix())
			delete(cloud.content, item.ID)
			item.UploadedAt, item.VerifiedAt = 0, 0
			cloud.objects[item.ID] = item
			path := filepath.Join(m.store.Dir, "work", item.ID+".archive")
			require.NoError(t, os.WriteFile(path, []byte("pending"), 0600))
			require.NoError(t, m.store.update(func(s *controlState) error {
				s.Uploads[item.ID] = uploadIntent{Manifest: item, AccountID: s.Config.AccountID, Bucket: s.Config.Bucket, Prefix: s.Config.Prefix, Path: path, Attempts: 1, ReservedAt: time.Now().Unix()}
				cloud.multipart = []multipartObject{{ID: "owned", Key: s.Config.Prefix + "/archives/" + item.ID + ".archive", Size: 1}}
				return nil
			}))
			if change == "completion" {
				cloud.afterList = func() {
					cloud.afterList = nil
					cloud.content[item.ID] = []byte("pending")
				}
			} else {
				require.NoError(t, os.Rename(path, path+".saved"))
				require.NoError(t, os.Mkdir(path, 0700))
			}
			m.runNext(t.Context())
			s, err := m.store.read()
			require.NoError(t, err)
			assert.Zero(t, cloud.uploads)
			if change == "unreadable" {
				require.Contains(t, s.Uploads, item.ID)
				assert.Equal(t, 1, s.reservedUploads("", time.Now()))
				assert.Empty(t, cloud.aborted)
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Rename(path+".saved", path))
				require.NoError(t, m.store.update(func(s *controlState) error {
					s.UploadCheckAfter = 0
					return nil
				}))
				m.runNext(t.Context())
				s, err = m.store.read()
				require.NoError(t, err)
				assert.Equal(t, 1, cloud.uploads)
			}
			assert.Empty(t, s.Uploads)
			require.NotNil(t, s.Local)
			require.NoError(t, verifyLocal(t.Context(), s.Local.Path, item))
			assert.Equal(t, 1, dailyUsed(s, time.Now()))
		})
	}
}

func TestLastCloudCopyCannotBeDeletedAgainstASymlink(t *testing.T) {
	m, _, cloud := newBackupManagerFixture(t)
	item := addCloudFixture(cloud, "old", time.Now().Add(-48*time.Hour).Unix())
	path := filepath.Join(m.store.Dir, "work", item.ID+".archive")
	require.NoError(t, os.WriteFile(path, cloud.content[item.ID], 0600))
	retainFixture(t, m, path, item)
	s, err := m.store.read()
	require.NoError(t, err)
	require.NoError(t, os.Rename(s.Local.Path, path))
	require.NoError(t, os.Symlink(path, s.Local.Path))
	require.NoError(t, m.store.update(func(s *controlState) error {
		days := 1
		s.Config.RetentionDays, s.Cleanup.NextRunAt = &days, 1
		return nil
	}))
	m.runNext(t.Context())
	assert.Empty(t, cloud.removed)
	assert.Contains(t, cloud.content, item.ID)
}

func TestMissingUploadReleasesOnlyOwnedPartsAndTemporaryArchive(t *testing.T) {
	for _, test := range []struct {
		name       string
		attempts   int
		localBytes string
		abortError bool
	}{
		{name: "exhausted retry", attempts: 3, localBytes: "new"},
		{name: "missing local archive", attempts: 1},
		{name: "corrupt local archive", attempts: 1, localBytes: "bad"},
		{name: "failed abort retains ownership", attempts: 1, abortError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, _, remote := newBackupManagerFixture(t)
			old := addCloudFixture(remote, "old", time.Now().Unix()-100)
			path := filepath.Join(m.store.Dir, "work", "old.archive")
			require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
			retainFixture(t, m, path, old)
			failed := addCloudFixture(remote, "new", time.Now().Unix())
			delete(remote.objects, failed.ID)
			delete(remote.content, failed.ID)
			failed.VerifiedAt, failed.UploadedAt = 0, 0
			path = filepath.Join(m.store.Dir, "work", failed.ID+".archive")
			if test.localBytes != "" {
				require.NoError(t, os.WriteFile(path, []byte(test.localBytes), 0600))
			}
			config, err := fixtureConfig(m)
			require.NoError(t, err)
			owned := multipartObject{ID: "owned-upload", Key: config.Prefix + "/archives/" + failed.ID + ".archive", Size: 2}
			unowned := multipartObject{ID: "unowned-upload", Key: config.Prefix + "/archives/" + uuid.NewString() + ".archive", Size: 4}
			remote.multipart, remote.abortError = []multipartObject{owned, unowned}, test.abortError
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Uploads[failed.ID] = uploadIntent{Manifest: failed, Bucket: config.Bucket, Prefix: config.Prefix, AccountID: config.AccountID, Path: path, Attempts: test.attempts}
				return nil
			}))
			m.runNext(context.Background())
			state, err := m.store.read()
			require.NoError(t, err)
			if test.abortError {
				assert.Contains(t, state.Uploads, failed.ID)
				assert.Greater(t, nextWork(state, time.Now()).Unix(), time.Now().Unix())
				assert.Empty(t, remote.aborted)
				requests := remote.calls
				m.runNext(context.Background())
				assert.Equal(t, requests, remote.calls, "a failed abort uses finite backoff")
				remote.abortError = false
				require.NoError(t, m.store.update(func(state *controlState) error {
					state.UploadCheckAfter = 0
					intent := state.Uploads[failed.ID]
					intent.RetryAt = 1
					state.Uploads[failed.ID] = intent
					return nil
				}))
				m.runNext(context.Background())
				state, err = m.store.read()
				require.NoError(t, err)
			}
			assert.Empty(t, state.Uploads)
			assert.Equal(t, []string{owned.ID}, remote.aborted)
			assert.Equal(t, []multipartObject{unowned}, remote.multipart)
			assert.Equal(t, old.Size+unowned.Size, state.UsedBytes)
			assert.Empty(t, state.SuccessfulUploads)
			_, err = os.Stat(path)
			assert.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, old))
		})
	}
}

func TestManagedInventoryRequiresCompleteObjectAndPartPages(t *testing.T) {
	prefix := "new-api/test/archives/"
	key := prefix + uuid.NewString() + ".archive"
	for _, tc := range []struct {
		name, objects, uploads, parts string
	}{
		{name: "missing size", objects: "<Contents><Key>" + key + "</Key></Contents>"},
		{name: "incomplete object listing", objects: "<IsTruncated>true</IsTruncated>"},
		{name: "object outside selected prefix", objects: "<Contents><Key>another-deployment/archive</Key><Size>1</Size></Contents>"},
		{name: "missing multipart size", uploads: "<Upload><Key>" + key + "</Key><UploadId>pending</UploadId></Upload>", parts: "<Part><PartNumber>1</PartNumber></Part>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				assert.Equal(t, http.MethodGet, req.Method)
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case req.URL.Query().Get("list-type") == "2":
					_, _ = io.WriteString(w, "<ListBucketResult>"+tc.objects+"</ListBucketResult>")
				case req.URL.Query().Has("uploads"):
					_, _ = io.WriteString(w, "<ListMultipartUploadsResult>"+tc.uploads+"</ListMultipartUploadsResult>")
				case req.URL.Query().Has("uploadId"):
					_, _ = io.WriteString(w, "<ListPartsResult>"+tc.parts+"</ListPartsResult>")
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
				}
			}))
			t.Cleanup(server.Close)
			storage, err := newR2(Config{AccountID: strings.Repeat("a", 32), Bucket: "test-bucket", Prefix: "new-api/test", AccessKeyID: "test-access", SecretAccessKey: "test-secret"}, uuid.NewString(), nil)
			require.NoError(t, err)
			r := storage.(*r2Remote)
			options := r.client.Options()
			options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
			r.client = s3.New(options)
			_, err = r.List(t.Context())
			require.Error(t, err, "an incomplete measurement cannot authorize any capacity rotation")
		})
	}
}

func TestDisablingScheduleCancelsAlreadyQueuedAutomaticBackup(t *testing.T) {
	m, engine, remote := newBackupManagerFixture(t)
	var queued Task
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.ScheduleEnabled = true
		queued = appendTask(s, TaskBackup, "")
		s.NextBackupAt = time.Now().Add(time.Hour).Unix()
		return nil
	}))
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	config.ScheduleEnabled = false
	_, err = m.SaveConfig(ConfigInput{Config: config})
	require.NoError(t, err)
	m.runNext(t.Context())
	previous, err := m.Task(queued.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", previous.Status)
	assert.Zero(t, engine.exports)
	assert.Zero(t, remote.calls)
}

func TestRepairFromPreviousDestinationCannotReplaceRetainedCopy(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	original := addCloudFixture(r, "retained", time.Now().Add(-time.Hour).Unix())
	path := filepath.Join(m.store.Dir, "work", original.ID+".archive")
	require.NoError(t, os.WriteFile(path, r.content[original.ID], 0600))
	retainFixture(t, m, path, original)
	addCloudFixture(r, "old destination download", time.Now().Unix())
	r.afterDownload = func() {
		config, err := fixtureConfig(m)
		require.NoError(t, err)
		config.Prefix = "new-api/changed-destination"
		_, err = m.SaveConfig(ConfigInput{Config: config})
		require.NoError(t, err)
	}
	task, err := m.Enqueue(t.Context(), TaskLocalRepair, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	s, err := m.store.read()
	require.NoError(t, err)
	require.NotNil(t, s.Local)
	assert.Equal(t, original.ID, s.Local.ID)
	require.NoError(t, verifyLocal(t.Context(), s.Local.Path, original))
}

func TestQuotaUsesCalendarDateWhenDSTSkipsMidnight(t *testing.T) {
	zone, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	day := time.Date(2024, time.September, 8, 12, 0, 0, 0, zone)
	for _, tc := range []struct{ day, hour, expected int }{{7, 23, 0}, {8, 1, 1}, {8, 23, 1}} {
		ts := time.Date(2024, time.September, tc.day, tc.hour, 30, 0, 0, zone).Unix()
		s := controlState{Config: Config{Timezone: "America/Santiago"}, SuccessfulUploads: map[string]int64{"receipt": ts}}
		assert.Equal(t, tc.expected, dailyUsed(s, day), "local date/hour %d/%d", tc.day, tc.hour)
	}
}

func TestUnownedCapacityDoesNotCostAnotherRestorableBackup(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	old := addCloudFixture(r, "ok", time.Now().Add(-time.Hour).Unix())
	// Its manifest still advertises recoverable bytes, but its archive is empty.
	empty := addCloudFixture(r, "damaged", time.Now().Unix())
	r.content[empty.ID] = []byte{}
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	config.CapacityBytes = 10
	_, err = m.SaveConfig(ConfigInput{Config: config})
	require.NoError(t, err)
	r.multipart = []multipartObject{{Key: config.Prefix + "/archives/unconfirmed.archive", ID: "unconfirmed", Size: 8}}
	task, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	assert.Contains(t, r.content, old.ID)
	assert.Empty(t, r.removed)
	assert.Empty(t, r.aborted)
	assert.Zero(t, r.uploads)
}

func TestRotationKeepsArchiveThatAppearsAfterReceiptCheck(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	now := time.Now()
	recoverable := addCloudFixture(r, "ok", now.Add(-2*time.Hour).Unix())
	pending := addCloudFixture(r, "unsettled", now.Add(-time.Hour).Unix())
	pending.UploadedAt, pending.VerifiedAt = 0, 0
	r.objects[pending.ID] = pending
	content := r.content[pending.ID]
	delete(r.content, pending.ID)
	r.afterList = func() {
		// The multipart completion becomes visible after reconciliation listed the prefix.
		r.afterList = nil
		r.content[pending.ID] = content
	}
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.CapacityBytes = recoverable.Size + pending.Size
		s.Uploads[pending.ID] = uploadIntent{Manifest: pending, Prefix: s.Config.Prefix, Bucket: s.Config.Bucket, AccountID: s.Config.AccountID, Attempts: 1, RetryAt: now.Add(time.Hour).Unix()}
		return nil
	}))
	task, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	assert.Contains(t, r.content, recoverable.ID)
	assert.Contains(t, r.content, pending.ID)
	assert.Empty(t, r.removed)
	assert.Zero(t, r.uploads)
}

func TestRotationStopsWhenDestinationNamespaceChanges(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	now := time.Now().Unix()
	old := addCloudFixture(r, "a", now-30)
	addCloudFixture(r, "bb", now-20)
	addCloudFixture(r, "cc", now-10)
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.CapacityBytes = 5
		return nil
	}))
	var replacement Manifest
	r.afterDelete = func() {
		r.afterDelete = nil
		r.namespace = uuid.NewString()
		clear(r.objects)
		clear(r.content)
		replacement = addCloudFixture(r, "new owner", now)
	}
	task, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	assert.Equal(t, []string{old.ID}, r.removed)
	assert.Contains(t, r.content, replacement.ID)
	assert.Zero(t, r.uploads)
}

func TestUploadReceiptsSettledBeforeAnotherRetryUsesLastSlot(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	existing := addCloudFixture(r, "verified after lost response", time.Now().Unix())
	missing := addCloudFixture(r, "waiting to retry", time.Now().Unix())
	path := filepath.Join(m.store.Dir, "work", missing.ID+".archive")
	require.NoError(t, os.WriteFile(path, r.content[missing.ID], 0600))
	delete(r.content, missing.ID)
	delete(r.objects, missing.ID)
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.DailyLimit = 1
		for _, manifest := range []Manifest{existing, missing} {
			manifest.VerifiedAt, manifest.UploadedAt = 0, 0
			s.Uploads[manifest.ID] = uploadIntent{Manifest: manifest, Path: path, Bucket: s.Config.Bucket, Prefix: s.Config.Prefix, AccountID: s.Config.AccountID, Attempts: 1}
		}
		return nil
	}))
	m.runNext(t.Context())
	s, err := m.store.read()
	require.NoError(t, err)
	assert.Contains(t, s.SuccessfulUploads, existing.ID)
	assert.NotContains(t, s.SuccessfulUploads, missing.ID)
	assert.Zero(t, r.uploads)
	assert.Greater(t, s.Uploads[missing.ID].RetryAt, time.Now().Unix())
}

func TestElapsedScheduleCoalescesMissedSlotsAndPersistsDeadline(t *testing.T) {
	backupProjectionFixture(t)
	m, _, r := newBackupManagerFixture(t)
	start := time.Now().Unix()
	slot := start - 305
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.ScheduleEnabled, s.Config.IntervalSeconds, s.NextBackupAt = true, 60, slot
		return nil
	}))
	m.runNext(t.Context())
	deadline := m.runNext(t.Context())
	assert.Equal(t, slot+360, deadline.Unix())
	assert.Equal(t, 1, r.uploads)
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	var err error
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, m.Recover(t.Context()))
	m.runNext(t.Context()) // startup cloud inventory
	assert.Equal(t, deadline, m.runNext(t.Context()))
	assert.Equal(t, 1, r.uploads)
}

func TestQuotaRetryStartsWhenCivilDateAdvances(t *testing.T) {
	zone, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	for _, tc := range []struct{ day, hour, nextDay, nextHour int }{{7, 23, 8, 1}, {8, 1, 9, 0}} {
		local := time.Date(2024, time.September, tc.day, tc.hour, 30, 0, 0, zone)
		assert.Equal(t, time.Date(2024, time.September, tc.nextDay, tc.nextHour, 0, 0, 0, zone), nextQuotaDay(local))
	}
}

func TestSaveConfigReturnsOnlySecretPresenceAndPreservesExistingCredential(t *testing.T) {
	m, _, _ := newBackupManagerFixture(t)
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	config.Enabled = false
	first, err := m.SaveConfig(ConfigInput{Config: config, Secret: "new-test-secret"})
	require.NoError(t, err)
	assert.True(t, first.SecretConfigured)
	assert.Empty(t, first.SecretAccessKey)
	first.DailyLimit++
	second, err := m.SaveConfig(ConfigInput{Config: first})
	require.NoError(t, err)
	assert.True(t, second.SecretConfigured)
	assert.Empty(t, second.SecretAccessKey)
	stored, err := fixtureConfig(m)
	require.NoError(t, err)
	assert.Equal(t, "new-test-secret", stored.SecretAccessKey)
}

func TestLocalCleanupRequiresOwnershipAndKeepsDetachedPromotion(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	control := m.store.Dir
	work, latest := filepath.Join(control, "work"), filepath.Join(control, "latest")
	first := addCloudFixture(remote, "previous", time.Now().Unix()-200)
	staging := filepath.Join(work, first.ID+".archive")
	require.NoError(t, os.WriteFile(staging, remote.content[first.ID], 0600))
	retainFixture(t, m, staging, first)

	// Rename succeeded, but the independent control transaction was rejected.
	second := addCloudFixture(remote, "new copy", time.Now().Unix()-100)
	staging = filepath.Join(work, second.ID+".archive")
	require.NoError(t, os.WriteFile(staging, remote.content[second.ID], 0600))
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Uploads[second.ID] = uploadIntent{Manifest: second, Bucket: config.Bucket, Prefix: config.Prefix, AccountID: config.AccountID, Path: staging}
		return nil
	}))
	require.NoError(t, m.store.db.Exec("CREATE TRIGGER reject_promotion BEFORE UPDATE ON control_documents BEGIN SELECT RAISE(ABORT, 'disk failure'); END").Error)
	require.Error(t, m.promoteLocal(t.Context(), staging, second, config))
	require.NoError(t, m.store.db.Exec("DROP TRIGGER reject_promotion").Error)
	promoted := filepath.Join(latest, second.ID+".archive")
	require.NoError(t, verifyLocal(t.Context(), promoted, second))
	original := config
	config.Prefix += "/next"
	config.Enabled = false
	config, err = m.SaveConfig(ConfigInput{Config: config})
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(work, "external"), 0700))
	other := []string{filepath.Join(work, "external", "keep"), filepath.Join(work, "unrelated.archive"), filepath.Join(latest, uuid.NewString()+".archive")}
	for _, path := range other {
		require.NoError(t, os.WriteFile(path, []byte("other"), 0600))
	}
	link := filepath.Join(work, uuid.NewString()+".restore")
	require.NoError(t, os.Symlink(filepath.Join(work, "missing"), link))
	t.Setenv("SQL_DSN", "test:unused@tcp(127.0.0.1:3306)/test")
	credentials, cleanup, err := mysqlClientFile(work, DatabaseInfo{Name: "test"})
	require.NoError(t, err)
	defer cleanup()
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(control)
	require.NoError(t, err)
	require.NoError(t, m.Recover(t.Context()))
	for _, path := range other {
		assert.FileExists(t, path)
	}
	_, err = os.Readlink(link)
	assert.NoError(t, err)
	assert.NoFileExists(t, credentials)
	require.NoError(t, verifyLocal(t.Context(), promoted, second))
	require.NoError(t, verifyLocal(t.Context(), filepath.Join(latest, first.ID+".archive"), first))
	original.Revision = config.Revision
	_, err = m.SaveConfig(ConfigInput{Config: original})
	require.NoError(t, err)
	m.runNext(t.Context())
	s, err := m.store.read()
	require.NoError(t, err)
	require.NotNil(t, s.Local)
	assert.Equal(t, second.ID, s.Local.ID)
	assert.Empty(t, s.Uploads)
	assert.Zero(t, remote.downloads)
	assert.Zero(t, remote.uploads)
	assert.NoFileExists(t, filepath.Join(latest, first.ID+".archive"))
}

func TestLocalUpdateFailureKeepsPriorCopyAndReconcilesAfterReopen(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	old := addCloudFixture(r, "previous", time.Now().Add(-time.Hour).Unix())
	path := filepath.Join(m.store.Dir, "work", old.ID+".archive")
	require.NoError(t, os.WriteFile(path, r.content[old.ID], 0600))
	retainFixture(t, m, path, old)
	var blockedPath string
	r.afterUpload = func(manifest Manifest) {
		blockedPath = filepath.Join(m.store.Dir, "latest", manifest.ID+".archive")
		require.NoError(t, os.Mkdir(blockedPath, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(blockedPath, "busy"), []byte("fixture"), 0600))
	}
	task, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", finished.Status)
	s, err := m.store.read()
	require.NoError(t, err)
	assert.NotEmpty(t, s.LocalError)
	require.NotNil(t, s.Local)
	assert.Equal(t, old.ID, s.Local.ID)
	require.NoError(t, verifyLocal(t.Context(), s.Local.Path, old))
	require.Len(t, s.Uploads, 1)
	require.Len(t, s.SuccessfulUploads, 1)
	require.NoError(t, os.RemoveAll(blockedPath))
	r.afterUpload = nil
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, m.Recover(t.Context()))
	m.runNext(t.Context())
	s, err = m.store.read()
	require.NoError(t, err)
	assert.Empty(t, s.LocalError)
	require.NotNil(t, s.Local)
	assert.NotEqual(t, old.ID, s.Local.ID)
	require.NoError(t, verifyLocal(t.Context(), s.Local.Path, s.Local.Manifest))
	assert.Empty(t, s.Uploads)
	assert.Equal(t, 1, r.uploads)
	assert.Contains(t, s.SuccessfulUploads, s.Local.ID)
	entries, err := os.ReadDir(filepath.Join(dir, "latest"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, s.Local.ID+".archive", entries[0].Name())
}

func TestIdleDisabledWorkerExpiresPreflightLocally(t *testing.T) {
	backupProjectionFixture(t)
	m, _, r := newBackupManagerFixture(t)
	manifest := addCloudFixture(r, "test snapshot", time.Now().Unix())
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.Enabled = false
		return nil
	}))
	task, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(t.Context())
	s, err := m.store.read()
	require.NoError(t, err)
	preflight := s.Preflights[task.ID]
	require.FileExists(t, preflight.FilePath)
	requests := r.calls
	assert.Equal(t, preflight.ExpiresAt, m.runNext(t.Context()).Unix())
	require.NoError(t, m.store.update(func(s *controlState) error {
		preflight.ExpiresAt = time.Now().Add(-time.Minute).Unix()
		s.Preflights[task.ID] = preflight
		return nil
	}))
	m.runNext(t.Context())
	s, err = m.store.read()
	require.NoError(t, err)
	assert.NotContains(t, s.Preflights, task.ID)
	assert.NoFileExists(t, preflight.FilePath)
	assert.Equal(t, requests, r.calls)
	assert.True(t, m.runNext(t.Context()).IsZero())
}

func TestFailedReconciliationKeepsOtherUploadStagingAndBudget(t *testing.T) {
	backupProjectionFixture(t)
	m, _, r := newBackupManagerFixture(t)
	cloud := addCloudFixture(r, "response lost", time.Now().Unix())
	waiting := addCloudFixture(r, "waiting", time.Now().Unix())
	path := filepath.Join(m.store.Dir, "work", waiting.ID+".archive")
	require.NoError(t, os.WriteFile(path, r.content[waiting.ID], 0600))
	delete(r.content, waiting.ID)
	delete(r.objects, waiting.ID)
	require.NoError(t, m.store.update(func(s *controlState) error {
		for _, item := range []Manifest{cloud, waiting} {
			item.VerifiedAt, item.UploadedAt = 0, 0
			staging := ""
			if item.ID == waiting.ID {
				staging = path
			}
			s.Uploads[item.ID] = uploadIntent{Manifest: item, Path: staging, Bucket: s.Config.Bucket, Prefix: s.Config.Prefix, AccountID: s.Config.AccountID, Attempts: 1}
		}
		return nil
	}))
	r.manifestWriteError = true
	for range 3 {
		// A scheduled inventory must reconcile an existing response before sending
		// any other PUT. Simulate subsequent explicit wakes without sleeping.
		require.NoError(t, m.store.update(func(s *controlState) error {
			appendTask(s, TaskInventory, "")
			for id, u := range s.Uploads {
				u.RetryAt = 1
				s.Uploads[id] = u
			}
			return nil
		}))
		m.runNext(t.Context())
	}
	s, err := m.store.read()
	require.NoError(t, err)
	assert.Contains(t, s.SuccessfulUploads, cloud.ID)
	assert.Equal(t, 1, s.Uploads[waiting.ID].Attempts)
	require.FileExists(t, path)
	assert.Zero(t, r.uploads)
	assert.True(t, m.runNext(t.Context()).IsZero(), "an unavailable endpoint has finite unattended retries")
	r.manifestWriteError = false
	_, err = m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	assert.Contains(t, r.content, waiting.ID)
}

func TestRetentionSchedulesOrphanAndPreservesCleanupDeadline(t *testing.T) {
	backupProjectionFixture(t)
	m, _, r := newBackupManagerFixture(t)
	days := 1
	now := time.Now().Unix()
	orphan := addCloudFixture(r, "manifest only", now-100)
	delete(r.content, orphan.ID)
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Config.RetentionDays = &days
		return nil
	}))
	_, err := m.Enqueue(t.Context(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	assert.Equal(t, orphan.SnapshotAt+86400, m.runNext(t.Context()).Unix())
	orphan.SnapshotAt = now - 86401
	r.objects[orphan.ID] = orphan
	_, err = m.Enqueue(t.Context(), TaskInventory, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	m.runNext(t.Context()) // the due orphan must be cleaned without a new backup
	assert.NotContains(t, r.objects, orphan.ID)
	assert.True(t, m.runNext(t.Context()).IsZero())
}

func TestConfigEditWhileTaskRunningQueuesNewRevision(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	first, err := m.Enqueue(t.Context(), TaskInventory, "")
	require.NoError(t, err)
	var second Task
	r.afterList = func() {
		r.afterList = nil
		cfg, err := fixtureConfig(m)
		require.NoError(t, err)
		cfg.CapacityBytes++
		_, err = m.SaveConfig(ConfigInput{Config: cfg})
		require.NoError(t, err)
		second, err = m.Enqueue(t.Context(), TaskInventory, "")
		require.NoError(t, err)
	}
	m.runNext(t.Context())
	require.NotEqual(t, first.ID, second.ID)
	m.runNext(t.Context())
	completed, err := m.Task(second.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", completed.Status)
}

func TestConnectionProbesOnlyValidateTheirOwnFieldsAndRevision(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	cfg, err := fixtureConfig(m)
	require.NoError(t, err)
	if strconv.IntSize == 64 {
		unsafeLimit := int64(1 << 53)
		invalid := cfg
		invalid.DailyLimit = int(unsafeLimit)
		_, err := m.SaveConfig(ConfigInput{Config: invalid})
		require.EqualError(t, err, "Backup capacity and daily limit must be positive integers")
	}
	input := ConfigInput{Config: Config{AccountID: cfg.AccountID, Revision: cfg.Revision, Prefix: "/invalid", Timezone: "invalid", IntervalSeconds: -1}}
	_, _, err = m.ListBuckets(t.Context(), input)
	require.NoError(t, err)
	input.Bucket = cfg.Bucket
	require.EqualError(t, m.TestConnection(t.Context(), input), "A non-empty dedicated backup prefix is required")
	input.Prefix = cfg.Prefix
	require.NoError(t, m.TestConnection(t.Context(), input))
	_, err = m.SaveConfig(ConfigInput{Config: cfg, Secret: "rotated-secret"})
	require.NoError(t, err)
	requests := r.calls
	_, _, err = m.ListBuckets(t.Context(), input)
	require.EqualError(t, err, "Backup configuration changed; refresh before saving")
	require.EqualError(t, m.TestConnection(t.Context(), input), "Backup configuration changed; refresh before saving")
	assert.Equal(t, requests, r.calls)
	input.Revision = 0 // historical clients did not send a revision
	require.NoError(t, m.TestConnection(t.Context(), input))
}

func TestDeletionReceiptCannotOverwriteReopenedDestination(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	cfg, err := fixtureConfig(m)
	require.NoError(t, err)
	old := addCloudFixture(r, "old", time.Now().Unix()-86400)
	newer := addCloudFixture(r, "current", time.Now().Unix())
	inv, err := r.List(t.Context())
	require.NoError(t, err)
	r.afterDelete = func() {
		other := cfg
		other.Prefix += "/other"
		other, err = m.SaveConfig(ConfigInput{Config: other})
		require.NoError(t, err)
		cfg.Revision = other.Revision
		_, err := m.SaveConfig(ConfigInput{Config: cfg})
		require.NoError(t, err)
		require.NoError(t, m.store.update(func(s *controlState) error {
			s.Backups = []Backup{{Manifest: newer, ActualSize: newer.Size, Restorable: true}}
			s.UsedBytes, s.CapacityKnown = newer.Size, true
			return nil
		}))
	}
	res, err := m.deleteBackup(t.Context(), r, inv.Backups[1], inv, cfg, false)
	require.NoError(t, err)
	assert.True(t, res.ArchiveDeleted)
	assert.Equal(t, []string{old.ID}, r.removed)
	s, err := m.store.read()
	require.NoError(t, err)
	assert.Equal(t, newer.Size, s.UsedBytes)
}

func TestRetentionKeepsExpiredUnsettledUploadUntilReceipt(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	old := addCloudFixture(r, "uploaded with a lost reply", time.Now().Add(-48*time.Hour).Unix())
	old.UploadedAt, old.VerifiedAt = 0, 0
	r.objects[old.ID] = old
	require.NoError(t, m.store.update(func(s *controlState) error {
		days := 1
		s.Config.RetentionDays = &days
		s.Uploads[old.ID] = uploadIntent{Manifest: old, Prefix: s.Config.Prefix, Bucket: s.Config.Bucket, AccountID: s.Config.AccountID, Attempts: 1}
		appendTask(s, TaskCleanup, "")
		return nil
	}))
	m.runNext(t.Context())
	require.Contains(t, r.content, old.ID)
	m.runNext(t.Context()) // reconcile the completed upload
	m.runNext(t.Context()) // retention may now remove the archive
	assert.NotContains(t, r.content, old.ID)
	s, err := m.store.read()
	require.NoError(t, err)
	assert.Contains(t, s.SuccessfulUploads, old.ID)
	require.NotNil(t, s.Local)
	assert.Equal(t, old.ID, s.Local.ID)
	require.NoError(t, verifyLocal(t.Context(), s.Local.Path, old))
}

func TestRetentionUsesLatestInventoryBeforeEachDeletion(t *testing.T) {
	m, _, r := newBackupManagerFixture(t)
	now := time.Now()
	oldest := addCloudFixture(r, "oldest", now.Add(-72*time.Hour).Unix())
	changed := addCloudFixture(r, "no longer owned", now.Add(-48*time.Hour).Unix())
	addCloudFixture(r, "current", now.Unix())
	r.afterDelete = func() {
		r.afterDelete = nil
		// The next listing can no longer confirm the second archive's ownership.
		r.objects[changed.ID] = Manifest{ID: changed.ID, Size: changed.Size}
	}
	require.NoError(t, m.store.update(func(s *controlState) error {
		days := 1
		s.Config.RetentionDays = &days
		return nil
	}))
	task, err := m.Enqueue(t.Context(), TaskCleanup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	finished, err := m.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", finished.Status, finished.Error)
	assert.Equal(t, []string{oldest.ID}, r.removed)
	assert.Contains(t, r.content, changed.ID)
	require.NotNil(t, finished.Cleanup)
	assert.Equal(t, oldest.Size, finished.Cleanup.FreedBytes)
}

func TestLostReplyAcrossDestinationsReservesOneSlotUntilOriginalIsChecked(t *testing.T) {
	for _, firstPresent := range []bool{true, false} {
		t.Run(strconv.FormatBool(firstPresent), func(t *testing.T) {
			m, engine, first := newBackupManagerFixture(t)
			cfg, err := fixtureConfig(m)
			require.NoError(t, err)
			cfg.Enabled, cfg.DailyLimit = false, 1
			cfg, err = m.SaveConfig(ConfigInput{Config: cfg})
			require.NoError(t, err)
			first.uploadResponseLost, first.uploadError = firstPresent, !firstPresent
			firstTask, err := m.Enqueue(t.Context(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			result, err := m.Task(firstTask.ID)
			require.NoError(t, err)
			require.Equal(t, "failed", result.Status)
			s, err := m.store.read()
			require.NoError(t, err)
			require.Len(t, s.Uploads, 1)
			pending := slices.Collect(maps.Values(s.Uploads))[0]
			second := &backupTestRemote{namespace: first.namespace, content: map[string][]byte{}, objects: map[string]Manifest{}}
			m.remoteFactory = func(c Config, _ string, guard func() error) (remote, error) {
				if c.Bucket == "second-bucket" {
					second.guard = guard
					return second, nil
				}
				first.guard = guard
				return first, nil
			}
			cfg.Bucket = "second-bucket"
			cfg, err = m.SaveConfig(ConfigInput{Config: cfg})
			require.NoError(t, err)
			calls := first.calls
			dir := m.store.Dir
			require.NoError(t, m.store.Close())
			m.store, err = OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, m.Recover(t.Context()))
			require.FileExists(t, pending.Path)
			queued, err := m.Enqueue(t.Context(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			result, err = m.Task(queued.ID)
			require.NoError(t, err)
			assert.Contains(t, result.Error, "reserved for unverified backups")
			assert.Equal(t, calls, first.calls)
			assert.Zero(t, second.calls)
			assert.Equal(t, 1, engine.exports)
			status, err := m.Status(t.Context())
			require.NoError(t, err)
			assert.Zero(t, status.DailyUsed)
			assert.Equal(t, 1, status.DailyReserved)
			first.uploadResponseLost, first.uploadError = false, false
			cfg.Bucket = "test-bucket"
			_, err = m.SaveConfig(ConfigInput{Config: cfg})
			require.NoError(t, err)
			m.runNext(t.Context())
			assert.Equal(t, calls, first.calls, "disabled recovery performs no background R2 request")
			queued, err = m.Enqueue(t.Context(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			result, err = m.Task(queued.ID)
			require.NoError(t, err)
			s, err = m.store.read()
			require.NoError(t, err)
			assert.Empty(t, s.Uploads)
			assert.Empty(t, s.DetachedUploads)
			assert.Len(t, s.SuccessfulUploads, 1)
			if firstPresent {
				assert.Contains(t, s.SuccessfulUploads, pending.Manifest.ID)
				assert.Contains(t, result.Error, "Daily backup upload limit reached")
				assert.Equal(t, 1, first.uploads)
			} else {
				assert.NotContains(t, s.SuccessfulUploads, pending.Manifest.ID)
				assert.Equal(t, "succeeded", result.Status, result.Error)
				assert.NotContains(t, first.content, pending.Manifest.ID, "an abandoned old PUT must never be retried")
			}
		})
	}
}

func TestReuploadSettlesSamePendingIDInTwoNamespacesOnce(t *testing.T) {
	m, _, first := newBackupManagerFixture(t)
	item := addCloudFixture(first, "existing local archive", time.Now().Add(-time.Hour).Unix())
	path := filepath.Join(m.store.Dir, "work", item.ID+".archive")
	require.NoError(t, os.WriteFile(path, first.content[item.ID], 0600))
	retainFixture(t, m, path, item)
	delete(first.objects, item.ID)
	delete(first.content, item.ID)
	second := &backupTestRemote{namespace: uuid.NewString(), objects: map[string]Manifest{}, content: map[string][]byte{}}
	m.remoteFactory = func(c Config, _ string, guard func() error) (remote, error) {
		if c.Bucket == "second-bucket" {
			second.guard = guard
			return second, nil
		}
		first.guard = guard
		return first, nil
	}
	cfg, err := fixtureConfig(m)
	require.NoError(t, err)
	cfg.Enabled, cfg.DailyLimit = false, 1
	first.uploadResponseLost = true
	for _, bucket := range []string{"test-bucket", "second-bucket", "test-bucket"} {
		cfg.Bucket = bucket
		cfg, err = m.SaveConfig(ConfigInput{Config: cfg})
		require.NoError(t, err)
		task, err := m.Enqueue(t.Context(), TaskLocalReupload, "")
		require.NoError(t, err)
		m.runNext(t.Context())
		stored, err := m.Task(task.ID)
		require.NoError(t, err)
		if first.uploadResponseLost {
			require.Equal(t, "failed", stored.Status)
			first.uploadResponseLost = false
		} else {
			require.Equal(t, "succeeded", stored.Status, stored.Error)
		}
	}
	s, err := m.store.read()
	require.NoError(t, err)
	require.Len(t, s.SuccessfulUploads, 1)
	assert.Contains(t, s.SuccessfulUploads, item.ID)
	assert.Empty(t, s.DetachedUploads)
	assert.Empty(t, s.Uploads)
	assert.Equal(t, 1, first.uploads)
	assert.Equal(t, 1, second.uploads)
	assert.Equal(t, item.SHA256, first.objects[item.ID].SHA256)
	assert.Equal(t, item.SnapshotAt, second.objects[item.ID].SnapshotAt)
}

func TestDetachedUploadQuotaExpiresAtSavedLocalDayBoundary(t *testing.T) {
	m, engine, old := newBackupManagerFixture(t)
	cfg, err := fixtureConfig(m)
	require.NoError(t, err)
	cfg.Enabled, cfg.DailyLimit = false, 1
	cfg, err = m.SaveConfig(ConfigInput{Config: cfg})
	require.NoError(t, err)
	original := addCloudFixture(old, "stored before switch", time.Now().Add(-48*time.Hour).Unix())
	original.VerifiedAt, original.UploadedAt = 0, 0
	old.objects[original.ID] = original
	newBucket := cfg
	newBucket.Bucket = "second-bucket"
	require.NoError(t, m.store.update(func(s *controlState) error {
		s.Uploads[original.ID] = uploadIntent{Manifest: original, Prefix: cfg.Prefix, Bucket: cfg.Bucket, AccountID: cfg.AccountID, Attempts: 1}
		s.selectDestination(newBucket, time.Now().Add(-48*time.Hour))
		s.Config.Bucket = newBucket.Bucket
		return nil
	}))
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	require.NoError(t, m.Recover(t.Context()))
	second := &backupTestRemote{namespace: old.namespace, objects: map[string]Manifest{}, content: map[string][]byte{}}
	m.remoteFactory = func(c Config, _ string, guard func() error) (remote, error) {
		if c.Bucket == newBucket.Bucket {
			second.guard = guard
			return second, nil
		}
		old.guard = guard
		return old, nil
	}
	queued, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	result, err := m.Task(queued.ID)
	require.NoError(t, err)
	require.Equal(t, "succeeded", result.Status, result.Error)
	assert.Zero(t, old.calls)
	require.Len(t, second.content, 1)
	_, err = m.SaveConfig(ConfigInput{Config: cfg})
	require.NoError(t, err)
	_, err = m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	s, err := m.store.read()
	require.NoError(t, err)
	require.Len(t, s.SuccessfulUploads, 1)
	require.NotContains(t, s.SuccessfulUploads, original.ID)
	require.Contains(t, s.Uploads, original.ID)
	zone, err := time.LoadLocation(cfg.Timezone)
	require.NoError(t, err)
	assert.Equal(t, nextQuotaDay(time.Now().In(zone)).Unix(), s.Uploads[original.ID].RetryAt)
	assert.Zero(t, old.objects[original.ID].VerifiedAt)
	assert.Equal(t, 1, engine.exports)
	require.NoError(t, m.store.update(func(s *controlState) error {
		for id := range s.SuccessfulUploads {
			s.SuccessfulUploads[id] = time.Now().Add(-48 * time.Hour).Unix()
		}
		return nil
	}))
	_, err = m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	s, err = m.store.read()
	require.NoError(t, err)
	assert.Equal(t, 1, dailyUsed(s, time.Now()))
	assert.Contains(t, s.SuccessfulUploads, original.ID)
	assert.Empty(t, s.Uploads)
	assert.Equal(t, 1, engine.exports)
	assert.Zero(t, old.uploads)
}

func TestDetachedQuotaUsesReconfiguredTimezoneAndOriginalReservationInstant(t *testing.T) {
	start := time.Date(2025, time.January, 1, 15, 59, 59, 0, time.UTC)
	cfg := Config{Prefix: "first", Timezone: "UTC"}
	next := Config{Prefix: "second", Timezone: "Asia/Shanghai"}
	s := controlState{Config: cfg, Uploads: map[string]uploadIntent{"id": {Manifest: Manifest{ID: "id"}, Prefix: cfg.Prefix}}}
	s.selectDestination(next, start)
	s.Config = next
	assert.Equal(t, 1, s.reservedUploads("", start))
	assert.Zero(t, s.reservedUploads("", start.Add(time.Second)))
	s.Config.Timezone = "UTC"
	assert.Equal(t, 1, s.reservedUploads("", start.Add(time.Second)))
	s.selectDestination(cfg, start.AddDate(0, 0, 1))
	s.selectDestination(next, start.AddDate(0, 0, 1))
	assert.Zero(t, s.reservedUploads("", start.AddDate(0, 0, 1)))
}

func TestLegacyDetachedQuotaReservationSurvivesRepeatedOpen(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir)
	require.NoError(t, err)
	id := uuid.NewString()
	require.NoError(t, s.update(func(state *controlState) error {
		state.DetachedUploads = []uploadIntent{{Manifest: Manifest{ID: id}, Bucket: "previous-bucket", ReceiptOnly: true}}
		return nil
	}))
	require.NoError(t, s.Close())
	s, err = OpenStore(dir)
	require.NoError(t, err)
	state, err := s.read()
	require.NoError(t, err)
	require.Len(t, state.DetachedUploads, 1)
	start := time.Unix(state.DetachedUploads[0].ReservedAt, 0)
	assert.Positive(t, start.Unix())
	assert.Equal(t, 1, state.reservedUploads("", start))
	require.NoError(t, s.Close())
	s, err = OpenStore(dir)
	require.NoError(t, err)
	defer s.Close()
	state, err = s.read()
	require.NoError(t, err)
	assert.Equal(t, start.Unix(), state.DetachedUploads[0].ReservedAt)
	assert.Zero(t, state.reservedUploads("", start.Add(48*time.Hour)))
	assert.Empty(t, state.SuccessfulUploads)
}

func TestPendingUploadKeepsItsDailySlotWhileCompletionIsStillInFlight(t *testing.T) {
	m, engine, cloud := newBackupManagerFixture(t)
	config, err := fixtureConfig(m)
	require.NoError(t, err)
	config.Enabled, config.DailyLimit = false, 1
	_, err = m.SaveConfig(ConfigInput{Config: config})
	require.NoError(t, err)
	cloud.uploadResponseLost = true
	first, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	task, err := m.Task(first.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", task.Status)
	state, err := m.store.read()
	require.NoError(t, err)
	require.Len(t, state.Uploads, 1)
	intent := slices.Collect(maps.Values(state.Uploads))[0]
	bytesInFlight := cloud.content[intent.Manifest.ID]
	delete(cloud.content, intent.Manifest.ID)
	cloud.uploadResponseLost = false
	cloud.afterList = func() {
		cloud.afterList = nil
		cloud.content[intent.Manifest.ID] = bytesInFlight
	}
	next, err := m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	task, err = m.Task(next.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", task.Status)
	assert.Contains(t, task.Error, "reserved for unverified backups")
	assert.Equal(t, 1, engine.exports)
	assert.Equal(t, 1, cloud.uploads)
	state, err = m.store.read()
	require.NoError(t, err)
	assert.Contains(t, state.Uploads, intent.Manifest.ID)
	assert.Empty(t, state.SuccessfulUploads)
	require.FileExists(t, intent.Path)
	_, err = m.Enqueue(t.Context(), TaskBackup, "")
	require.NoError(t, err)
	m.runNext(t.Context())
	state, err = m.store.read()
	require.NoError(t, err)
	require.Len(t, state.SuccessfulUploads, 1)
	assert.Contains(t, state.SuccessfulUploads, intent.Manifest.ID)
	assert.Empty(t, state.Uploads)
	assert.Equal(t, 1, cloud.uploads)
}

func TestReconciliationKeepsIntentWhenRemoteIdentityChangesBetweenTasks(t *testing.T) {
	for _, change := range []string{"namespace", "multipart under a different namespace", "manifest"} {
		t.Run(change, func(t *testing.T) {
			m, _, cloud := newBackupManagerFixture(t)
			cloud.uploadResponseLost = true
			_, err := m.Enqueue(t.Context(), TaskBackup, "")
			require.NoError(t, err)
			m.runNext(t.Context())
			state, err := m.store.read()
			require.NoError(t, err)
			require.Len(t, state.Uploads, 1)
			intent := slices.Collect(maps.Values(state.Uploads))[0]
			id := intent.Manifest.ID
			replacement := intent.Manifest
			if change == "manifest" {
				replacement.SnapshotAt--
			} else {
				cloud.namespace = uuid.NewString()
				replacement.DeploymentID = cloud.namespace
			}
			cloud.objects[id] = replacement
			part := multipartObject{Key: state.Config.Prefix + "/archives/" + id + ".archive", ID: "replacement-upload", Size: 1}
			if change == "multipart under a different namespace" {
				delete(cloud.content, id)
				cloud.multipart = []multipartObject{part}
			}
			require.NoError(t, m.store.update(func(s *controlState) error {
				intent.Attempts, intent.RetryAt = 3, 1
				s.Uploads[id] = intent
				return nil
			}))
			m.runNext(t.Context())
			state, err = m.store.read()
			require.NoError(t, err)
			assert.Contains(t, state.Uploads, id)
			assert.Empty(t, state.SuccessfulUploads)
			assert.Empty(t, cloud.aborted)
			assert.Equal(t, replacement, cloud.objects[id])
			assert.Equal(t, 1, cloud.uploads)
			require.FileExists(t, intent.Path)
		})
	}
}

func TestExistingBackupVolumeCannotInitializeEmptyControlState(t *testing.T) {
	for _, damage := range []string{"missing database", "missing row", "empty document", "missing recovery field", "orphaned rollback", "missing database and key"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			s, err := OpenStore(dir)
			require.NoError(t, err)
			require.NoError(t, s.update(func(state *controlState) error {
				state.Recovery = &recoveryRecord{TaskID: uuid.NewString(), Phase: "restoring"}
				state.SuccessfulUploads[uuid.NewString()] = time.Now().Unix()
				return nil
			}))
			key := filepath.Join(dir, "control", "credential.key")
			db := filepath.Join(dir, "control", "state.sqlite")
			proof := filepath.Join(dir, "work", "example.rollback")
			require.NoError(t, os.WriteFile(proof, []byte("rollback evidence"), 0600))
			switch damage {
			case "missing row":
				require.NoError(t, s.db.Delete(&controlDocument{}, 1).Error)
			case "empty document", "missing recovery field":
				value := "{}"
				if damage == "missing recovery field" {
					value = `{"deployment_id":"` + uuid.NewString() + `"}`
				}
				require.NoError(t, s.db.Model(&controlDocument{}).Where("id = ?", 1).Update("value", value).Error)
			}
			require.NoError(t, s.Close())
			if damage == "missing database" || damage == "orphaned rollback" {
				require.NoError(t, os.Remove(db))
			}
			if damage == "orphaned rollback" {
				require.NoError(t, os.Remove(key))
			}
			if damage == "missing database and key" {
				require.NoError(t, os.Remove(db))
				require.NoError(t, os.Remove(key))
				require.NoError(t, os.Remove(proof))
			}
			required, err := InspectRecoveryRequired(dir)
			assert.Error(t, err)
			assert.True(t, required)
			reopened, err := OpenStore(dir)
			if reopened != nil {
				require.NoError(t, reopened.Close())
			}
			require.Error(t, err)
			if damage == "missing database and key" {
				assert.NoFileExists(t, db)
				assert.NoFileExists(t, key)
				return
			}
			data, err := os.ReadFile(proof)
			require.NoError(t, err)
			assert.Equal(t, "rollback evidence", string(data))
			if damage == "missing database" || damage == "orphaned rollback" {
				assert.NoFileExists(t, db)
			}
			if damage == "orphaned rollback" {
				assert.NoFileExists(t, key)
			}
		})
	}
}

func TestDamagedControlStateCannotResetReceiptsOrEnableAnInvalidSchedule(t *testing.T) {
	for _, damage := range []string{"successful_uploads", "uploads", "consumed_proofs", "preflights", "interval", "key link", "public key"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			store, err := OpenStore(dir)
			require.NoError(t, err)
			key := filepath.Join(dir, "control", "credential.key")
			var doc controlDocument
			require.NoError(t, store.db.First(&doc, 1).Error)
			switch damage {
			case "key link":
				require.NoError(t, os.Rename(key, key+".original"))
				require.NoError(t, os.Symlink(key+".original", key))
			case "public key":
				require.NoError(t, os.Chmod(key, 0644))
			case "interval":
				require.NoError(t, store.update(func(s *controlState) error {
					s.Config.Enabled, s.Config.ScheduleEnabled = true, true
					s.Config.IntervalSeconds, s.NextBackupAt = 0, time.Now().Unix()
					return nil
				}))
			default:
				var fields map[string]any
				require.NoError(t, common.UnmarshalJsonStr(doc.Value, &fields))
				delete(fields, damage)
				data, err := common.Marshal(fields)
				require.NoError(t, err)
				require.NoError(t, store.db.Model(&controlDocument{}).Where("id = ?", 1).Update("value", string(data)).Error)
			}
			require.NoError(t, store.Close())
			required, err := InspectRecoveryRequired(dir)
			require.NoError(t, err, "an explicit inactive recovery marker still permits a healthy main database to start")
			require.False(t, required)
			reopened, err := OpenStore(dir)
			if reopened != nil {
				require.NoError(t, reopened.Close())
			}
			require.Error(t, err)
		})
	}
}

func TestR2ChangesAfterListingPreserveArchiveAndManifest(t *testing.T) {
	for _, change := range []string{"archive replaced", "manifest replaced", "orphan archive returned", "manifest write raced", "archive raced after head", "manifest raced after head", "trailing namespace", "trailing manifest", "weak archive tag", "conditional head ignored"} {
		t.Run(change, func(t *testing.T) {
			manager, _, fixture := newBackupManagerFixture(t)
			config, err := fixtureConfig(manager)
			require.NoError(t, err)
			manifest := addCloudFixture(fixture, "archive", time.Now().Unix())
			key := config.Prefix + "/archives/" + manifest.ID
			marker, err := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": fixture.namespace})
			require.NoError(t, err)
			metadata, err := common.Marshal(manifest)
			require.NoError(t, err)
			if change == "trailing manifest" {
				metadata = append(metadata, []byte("{}")...)
			}
			if change == "trailing namespace" {
				marker = append(marker, []byte("{}")...)
			}
			var mutations atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				switch {
				case strings.HasSuffix(req.URL.Path, "/namespace.json"):
					_, _ = w.Write(marker)
				case req.URL.Query().Get("list-type") == "2":
					objects := "<Contents><Key>" + key + ".json</Key><Size>500</Size><ETag>&quot;metadata&quot;</ETag></Contents>"
					if change != "orphan archive returned" {
						archiveTag := "&quot;archive&quot;"
						if change == "weak archive tag" {
							archiveTag = "W/" + archiveTag
						}
						objects = "<Contents><Key>" + key + ".archive</Key><Size>7</Size><ETag>" + archiveTag + "</ETag></Contents>" + objects
					}
					_, _ = io.WriteString(w, "<ListBucketResult>"+objects+"</ListBucketResult>")
				case req.URL.Query().Has("uploads"):
					_, _ = io.WriteString(w, "<ListMultipartUploadsResult/>")
				case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, ".json"):
					w.Header().Set("ETag", `"metadata"`)
					_, _ = w.Write(metadata)
				case req.Method == http.MethodHead:
					tag := `"archive"`
					if strings.HasSuffix(req.URL.Path, ".json") {
						tag = `"metadata"`
					}
					if change == "archive replaced" && tag == `"archive"` || change == "manifest replaced" && tag == `"metadata"` {
						tag = `"replacement"`
					}
					if change == "conditional head ignored" || change == "weak archive tag" {
						w.Header().Set("ETag", `"replacement"`)
						return
					}
					w.Header().Set("ETag", tag)
					if previous := req.Header.Get("If-Match"); previous != "" && previous != tag {
						w.WriteHeader(http.StatusPreconditionFailed)
					}
				case req.Method == http.MethodPut:
					_, _ = io.Copy(io.Discard, req.Body)
					if req.Header.Get("If-Match") == `"metadata"` {
						w.WriteHeader(http.StatusPreconditionFailed)
						_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					mutations.Add(1)
				case req.Method == http.MethodDelete:
					tag := `"archive"`
					if strings.HasSuffix(req.URL.Path, ".json") {
						tag = `"metadata"`
					}
					assert.Equal(t, tag, req.Header.Get("If-Match"), "a change after HEAD must be protected by conditional DELETE")
					if change == "archive raced after head" && tag == `"archive"` || change == "manifest raced after head" && tag == `"metadata"` {
						w.WriteHeader(http.StatusPreconditionFailed)
						_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					mutations.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, req)
				}
			}))
			t.Cleanup(server.Close)
			raw, err := newR2(config, fixture.namespace, nil)
			require.NoError(t, err)
			r := raw.(*r2Remote)
			options := r.client.Options()
			options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
			r.client = s3.New(options)
			inv, err := r.List(t.Context())
			if change == "trailing namespace" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if change == "trailing manifest" {
				require.Len(t, inv.Backups, 1)
				require.False(t, inv.Backups[0].Restorable)
				require.False(t, inv.canDelete(inv.Backups[0].Manifest))
				return
			}
			switch change {
			case "manifest write raced":
				manifest.VerifiedAt++
				err = r.PutManifest(t.Context(), manifest)
			case "orphan archive returned":
				require.Len(t, inv.OrphanManifests, 1)
				err = r.DeleteManifest(t.Context(), inv.OrphanManifests[0])
			default:
				require.Len(t, inv.Backups, 1)
				var deleted deleteResult
				deleted, err = r.Delete(t.Context(), inv.Backups[0].Manifest)
				assert.Equal(t, change == "manifest raced after head", deleted.ArchiveDeleted)
				assert.False(t, deleted.ManifestDeleted)
			}
			require.ErrorIs(t, err, errRemoteChanged)
			if change == "manifest raced after head" {
				assert.EqualValues(t, 1, mutations.Load(), "the replaced manifest must survive a partial deletion")
			} else {
				assert.Zero(t, mutations.Load())
			}
		})
	}
}

func TestLocalRepairKeepsPreviousBytesWhenAnIDIsReused(t *testing.T) {
	manager, _, cloud := newBackupManagerFixture(t)
	original := addCloudFixture(cloud, "original", time.Now().Unix())
	path := filepath.Join(manager.store.Dir, "work", original.ID+".archive")
	require.NoError(t, os.WriteFile(path, cloud.content[original.ID], 0600))
	retainFixture(t, manager, path, original)
	replacement := addCloudFixture(cloud, "replacement", original.SnapshotAt+1)
	delete(cloud.objects, replacement.ID)
	cloud.content[original.ID] = cloud.content[replacement.ID]
	delete(cloud.content, replacement.ID)
	replacement.ID = original.ID
	cloud.objects[original.ID] = replacement
	task, err := manager.Enqueue(t.Context(), TaskLocalRepair, "")
	require.NoError(t, err)
	manager.runNext(t.Context())
	task, err = manager.Task(task.ID)
	require.NoError(t, err)
	assert.Equal(t, "failed", task.Status)
	state, err := manager.store.read()
	require.NoError(t, err)
	require.NotNil(t, state.Local)
	assert.Equal(t, original.SHA256, state.Local.SHA256)
	require.NoError(t, verifyLocal(t.Context(), state.Local.Path, original))
}

func TestR2ProbeOnlyDeletesItsOwnObjectVersion(t *testing.T) {
	for _, conflict := range []string{"collision", "replaced after verification", "lost response"} {
		t.Run(conflict, func(t *testing.T) {
			var deleted atomic.Bool
			var payload []byte
			var key string
			var mu sync.Mutex
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch req.Method {
				case http.MethodPut:
					payload, _ = io.ReadAll(req.Body)
					key = strings.TrimPrefix(req.URL.Path, "/test-bucket/")
					if conflict == "collision" {
						payload = []byte("preexisting")
						w.WriteHeader(http.StatusPreconditionFailed)
						_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					if conflict == "lost response" {
						panic(http.ErrAbortHandler)
					}
					w.Header().Set("ETag", `"ours"`)
				case http.MethodGet:
					if req.URL.Query().Has("list-type") {
						_, _ = io.WriteString(w, "<ListBucketResult><Contents><Key>"+key+"</Key></Contents></ListBucketResult>")
						return
					}
					w.Header().Set("ETag", `"ours"`)
					_, _ = w.Write(payload)
				case http.MethodDelete:
					assert.Equal(t, `"ours"`, req.Header.Get("If-Match"))
					if req.Header.Get("If-Match") != "" && conflict != "lost response" {
						w.WriteHeader(http.StatusPreconditionFailed)
						_, _ = io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
						return
					}
					deleted.Store(true)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()
			m, _, _ := newBackupManagerFixture(t)
			config, err := fixtureConfig(m)
			require.NoError(t, err)
			storage, err := newR2(config, uuid.NewString(), nil)
			require.NoError(t, err)
			defer storage.Close()
			r := storage.(*r2Remote)
			options := r.client.Options()
			options.BaseEndpoint, options.HTTPClient, options.Retryer = aws.String(server.URL), server.Client(), aws.NopRetryer{}
			r.client = s3.New(options)
			require.Error(t, storage.Test(t.Context()))
			assert.Equal(t, conflict == "lost response", deleted.Load())
		})
	}
}

func TestR2ProbeCleanupSurvivesTaskCancellation(t *testing.T) {
	manager, _, _ := newBackupManagerFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var exists atomic.Bool
	var payload atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(req.Body)
			payload.Store(body)
			exists.Store(true)
			cancel() // The write committed, but the task no longer has a response.
		case http.MethodGet:
			w.Header().Set("ETag", `"probe"`)
			_, _ = w.Write(payload.Load().([]byte))
		case http.MethodDelete:
			assert.Equal(t, `"probe"`, req.Header.Get("If-Match"))
			exists.Store(false)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	manager.remoteFactory = func(config Config, namespace string, guard func() error) (remote, error) {
		storage, err := newR2(config, namespace, guard)
		if err != nil {
			return nil, err
		}
		r := storage.(*r2Remote)
		options := r.client.Options()
		options.BaseEndpoint = aws.String(server.URL)
		options.HTTPClient = &http.Client{Transport: guardedTransport{base: server.Client().Transport, guard: guard}}
		options.Retryer = aws.NopRetryer{}
		r.client = s3.New(options)
		return r, nil
	}
	config, err := fixtureConfig(manager)
	require.NoError(t, err)
	storage, err := manager.remoteFor(ctx, config)
	require.NoError(t, err)
	defer storage.Close()
	require.Error(t, storage.Test(ctx))
	assert.False(t, exists.Load(), "the committed probe needs cleanup even when its task is cancelled")
}

func TestR2OperationReleasesItsIdleConnection(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(strconv.FormatBool(failure), func(t *testing.T) {
			manager, _, _ := newBackupManagerFixture(t)
			closed := make(chan struct{}, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				if failure {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, "<Error><Code>ServiceUnavailable</Code></Error>")
					return
				}
				_, _ = io.WriteString(w, "<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>")
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					select {
					case closed <- struct{}{}:
					default:
					}
				}
			}
			server.StartTLS()
			t.Cleanup(server.Close)
			manager.remoteFactory = func(config Config, namespace string, guard func() error) (remote, error) {
				storage, err := newR2(config, namespace, guard)
				if err != nil {
					return nil, err
				}
				r := storage.(*r2Remote)
				options := r.client.Options()
				transport := server.Client().Transport.(*http.Transport).Clone()
				options.BaseEndpoint = aws.String(server.URL)
				options.HTTPClient = &http.Client{Transport: guardedTransport{base: transport, guard: guard}}
				options.Retryer = aws.NopRetryer{}
				r.client = s3.New(options)
				return r, nil
			}
			config, err := fixtureConfig(manager)
			require.NoError(t, err)
			_, _, err = manager.ListBuckets(t.Context(), ConfigInput{Config: config})
			if failure {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			select {
			case <-closed:
			case <-ctx.Done():
				t.Fatal("completed R2 operation retained its private HTTP connection")
			}
		})
	}
}

func TestRestoreRequiresSuccessfulPreflightReceipt(t *testing.T) {
	for _, status := range []string{"running", "failed"} {
		t.Run(status, func(t *testing.T) {
			m, engine, cloud := newBackupManagerFixture(t)
			item := addCloudFixture(cloud, "snapshot", time.Now().Unix()-10)
			task, err := m.Enqueue(t.Context(), TaskPreflight, item.ID)
			require.NoError(t, err)
			m.runNext(t.Context())
			require.NoError(t, m.store.update(func(state *controlState) error {
				state.Tasks[0].Status = status
				return nil
			}))
			_, err = m.Preflight(task.ID)
			assert.Error(t, err)
			_, _, err = m.BeginRestore(t.Context(), task.ID, "proof")
			assert.Error(t, err)
			state, err := m.store.read()
			require.NoError(t, err)
			assert.Nil(t, state.Recovery)
			assert.Empty(t, state.ConsumedProofs)
			assert.Zero(t, engine.restores)
		})
	}
}

func TestRestoreTaskReconciliationSurvivesRestartAndAnotherRestore(t *testing.T) {
	backupProjectionFixture(t)
	m, engine, remote := newBackupManagerFixture(t)
	manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-time.Hour).Unix())
	preflightTask, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(t.Context())
	preflight, found, err := m.RestorePreflightStatus(preflightTask.ID)
	require.NoError(t, err)
	assert.Nil(t, found, "an unconsumed preflight has no restore result")
	assert.Equal(t, preflightTask.ID, preflight.ID)
	task, _, err := m.BeginRestore(t.Context(), preflightTask.ID, "first-verified-proof")
	require.NoError(t, err)
	_, actual, err := m.RestorePreflightStatus(preflightTask.ID)
	require.NoError(t, err)
	require.NotNil(t, actual)
	assert.Equal(t, task, *actual)
	assert.Equal(t, preflightTask.ID, actual.PreflightID)
	_, found, err = m.RestorePreflightStatus(uuid.NewString())
	require.ErrorIs(t, err, errBackupTaskNotFound)
	assert.Nil(t, found, "a different preflight cannot be mistaken for this restore")
	deleted, err := m.ClearTaskLogs([]string{preflightTask.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, deleted, "the consumed preflight log no longer owns the restore")
	m.runNext(t.Context())
	_, actual, err = m.RestorePreflightStatus(preflightTask.ID)
	require.NoError(t, err)
	require.NotNil(t, actual)
	assert.Equal(t, "succeeded", actual.Status)
	dir := m.store.Dir
	require.NoError(t, m.store.Close())
	m.store, err = OpenStore(dir)
	require.NoError(t, err)
	_, actual, err = m.RestorePreflightStatus(preflightTask.ID)
	require.NoError(t, err)
	require.NotNil(t, actual)
	assert.Equal(t, task.ID, actual.ID)
	assert.Equal(t, "succeeded", actual.Status)
	nextPreflight, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(t.Context())
	nextRestore, _, err := m.BeginRestore(t.Context(), nextPreflight.ID, "second-verified-proof")
	require.NoError(t, err)
	_, actual, err = m.RestorePreflightStatus(preflightTask.ID)
	require.NoError(t, err)
	require.NotNil(t, actual)
	assert.Equal(t, task.ID, actual.ID, "a newer recovery record cannot replace this preflight's result")
	assert.Equal(t, "succeeded", actual.Status)
	assert.NotEqual(t, nextRestore.ID, actual.ID)
	assert.Equal(t, 1, engine.restores, "reconciling a lost response never replays a restore")
}

func TestRestoreTaskReconciliationReadsLegacyRecoveryRecord(t *testing.T) {
	m, _, remote := newBackupManagerFixture(t)
	manifest := addCloudFixture(remote, "snapshot", time.Now().Add(-time.Hour).Unix())
	preflight, err := m.Enqueue(t.Context(), TaskPreflight, manifest.ID)
	require.NoError(t, err)
	m.runNext(t.Context())
	task, _, err := m.BeginRestore(t.Context(), preflight.ID, "verified-proof")
	require.NoError(t, err)
	require.NoError(t, m.store.update(func(state *controlState) error {
		for i := range state.Tasks {
			state.Tasks[i].PreflightID = ""
		}
		return nil
	}))
	_, actual, err := m.RestorePreflightStatus(preflight.ID)
	require.NoError(t, err)
	require.NotNil(t, actual)
	assert.Equal(t, task.ID, actual.ID)
	_, found, err := m.RestorePreflightStatus("")
	require.ErrorIs(t, err, errBackupTaskNotFound)
	assert.Nil(t, found)
}

func TestManifestDeletionIntentCannotDeleteNewSnapshotWithSameDigest(t *testing.T) {
	for _, refreshInventory := range []bool{true, false} {
		t.Run("refresh inventory="+strconv.FormatBool(refreshInventory), func(t *testing.T) {
			manager, _, remote := newBackupManagerFixture(t)
			original := addCloudFixture(remote, "unchanged database bytes", time.Now().Add(-8*24*time.Hour).Unix())
			require.NoError(t, manager.store.update(func(state *controlState) error {
				days := 7
				state.Config.RetentionDays = &days
				return nil
			}))
			config, err := fixtureConfig(manager)
			require.NoError(t, err)
			task, err := manager.Enqueue(t.Context(), TaskInventory, "")
			require.NoError(t, err)
			inv, err := remote.List(t.Context())
			require.NoError(t, err)
			require.Len(t, inv.Backups, 1)
			remote.manifestDeleteError = true
			deleted, err := manager.deleteBackup(t.Context(), remote, inv.Backups[0], inv, config, true)
			require.Error(t, err)
			assert.True(t, deleted.ArchiveDeleted)
			assert.False(t, deleted.ManifestDeleted)
			dir := manager.store.Dir
			require.NoError(t, manager.store.Close())
			manager.store, err = OpenStore(dir)
			require.NoError(t, err)
			state, err := manager.store.read()
			require.NoError(t, err)
			assert.Equal(t, original, state.PendingManifestDeletes[original.ID])
			require.NotNil(t, state.Local)
			require.NoError(t, verifyLocal(t.Context(), state.Local.Path, original))

			// The same bytes can belong to a newer snapshot with a new retention
			// boundary. An old deletion intent must not authorize that metadata.
			replacement := original
			replacement.SnapshotAt = time.Now().Unix()
			remote.objects[original.ID] = replacement
			remote.manifestDeleteError = false
			if refreshInventory {
				inv, err = manager.inventory(t.Context(), remote, task.ID, config)
			} else {
				inv, err = remote.List(t.Context())
			}
			require.NoError(t, err)
			removed, err := manager.deletePendingManifests(t.Context(), remote, inv, config, true)
			require.NoError(t, err)
			assert.False(t, removed)
			assert.Equal(t, replacement, remote.objects[original.ID], "the newer unexpired manifest must survive the old deletion retry")
			state, err = manager.store.read()
			require.NoError(t, err)
			if refreshInventory {
				assert.NotContains(t, state.PendingManifestDeletes, original.ID, "inventory retires the superseded deletion intent")
			} else {
				assert.Equal(t, original, state.PendingManifestDeletes[original.ID], "the deletion guard does not silently acknowledge another archive")
			}
		})
	}
}
