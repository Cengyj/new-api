package databasebackup

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/uuid"
)

type inventory struct {
	uploads         map[string]uploadIntent // Executor-owned evidence for archives awaiting settlement.
	manifests       map[string]listedManifest
	Namespace       string
	Backups         []Backup
	UsedBytes       int64
	MetadataBytes   int64
	Multipart       []multipartObject
	OrphanManifests []Manifest
}

type deleteResult struct {
	ArchiveDeleted  bool
	ManifestDeleted bool
}

type multipartObject struct {
	Key, ID string
	Size    int64
}

type remote interface {
	Close()
	List(context.Context) (inventory, error)
	BucketUsage(context.Context) (int64, error)
	Upload(context.Context, Manifest, string) error
	Verify(context.Context, Manifest) error
	Download(context.Context, Manifest, string) error
	Delete(context.Context, Manifest) (deleteResult, error)
	DeleteManifest(context.Context, Manifest) error
	PutManifest(context.Context, Manifest) error
	Test(context.Context) error
	Buckets(context.Context) ([]string, bool, error)
	Abort(context.Context, multipartObject) error
}

// The serialized task may list its destination many times. Once the prefix
// has a namespace, a different or missing marker invalidates its deletion plan.
type taskRemote struct {
	remote
	namespace string
}

func (r *taskRemote) List(ctx context.Context) (inventory, error) {
	inv, err := r.remote.List(ctx)
	if err != nil {
		return inv, err
	}
	if r.namespace != "" && r.namespace != inv.Namespace {
		return inventory{}, errRemoteChanged
	}
	r.namespace = inv.Namespace
	return inv, nil
}

type r2Remote struct {
	client       *s3.Client
	config       Config
	deploymentID string
	manifests    map[string]listedManifest // Scoped to this task's remote client.
	archives     map[string]string         // Listed archive ETags are deletion preconditions.
}

type listedManifest struct {
	etag     string
	manifest Manifest
}

type guardedTransport struct {
	base  http.RoundTripper
	guard func() error
}

func (t guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if t.guard != nil {
		if err := t.guard(); err != nil {
			return nil, err
		}
	}
	return t.base.RoundTrip(req)
}

func (t guardedTransport) CloseIdleConnections() {
	if transport, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}
}

func (r *r2Remote) Close() {
	if client, ok := r.client.Options().HTTPClient.(interface{ CloseIdleConnections() }); ok {
		client.CloseIdleConnections()
	}
}

var accountPattern = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

var ErrBackupSize = errors.New("Backup size verification failed")
var ErrBackupChecksum = errors.New("Backup SHA-256 verification failed")
var ErrBackupMissing = errors.New("The requested R2 backup object does not exist")
var errBucketUsage = errors.New("R2 bucket usage could not be determined")
var errRemoteChanged = errors.New("The R2 backup object changed during this operation")

func r2Endpoint(config Config) (string, error) {
	if !accountPattern.MatchString(config.AccountID) {
		return "", errors.New("R2 Account ID must contain 32 hexadecimal characters")
	}
	suffix := ""
	switch config.Jurisdiction {
	case "":
	case "eu", "us", "fedramp":
		suffix = "." + config.Jurisdiction
	default:
		return "", errors.New("Invalid R2 jurisdiction")
	}
	return "https://" + config.AccountID + suffix + ".r2.cloudflarestorage.com", nil
}

func validateR2Connection(config Config) error {
	if _, err := r2Endpoint(config); err != nil {
		return err
	}
	if !bucketPattern.MatchString(config.Bucket) {
		return errors.New("Invalid R2 bucket name")
	}
	if config.AccessKeyID == "" || config.SecretAccessKey == "" {
		return errors.New("R2 credentials are not configured")
	}
	return nil
}

func validatePrefix(prefix string) error {
	if prefix == "" || strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") || strings.Contains(prefix, "\\") || len(prefix) > 512 {
		return errors.New("A non-empty dedicated backup prefix is required")
	}
	for part := range strings.SplitSeq(prefix, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("Invalid backup prefix")
		}
	}
	if strings.ContainsAny(prefix, "\r\n\x00") {
		return errors.New("Invalid backup prefix")
	}
	return nil
}

func validateConfig(config Config, complete bool) error {
	if config.RetentionDays != nil && (*config.RetentionDays <= 0 || *config.RetentionDays > 365000) {
		return errors.New("R2 retention days must be a positive integer")
	}
	if config.IntervalSeconds < 60 || config.IntervalSeconds > 366*24*3600 {
		return errors.New("Backup interval must be between one minute and one year")
	}
	if config.Timezone == "" || config.Timezone == "Local" {
		return errors.New("A valid IANA quota timezone is required")
	}
	if _, err := time.LoadLocation(config.Timezone); err != nil {
		return errors.New("A valid IANA quota timezone is required")
	}
	if err := validatePrefix(config.Prefix); err != nil {
		return err
	}
	if config.CapacityBytes < 0 || config.CapacityBytes > 9007199254740991 || config.DailyLimit < 0 || int64(config.DailyLimit) > 9007199254740991 {
		return errors.New("Backup capacity and daily limit must be positive integers")
	}
	if complete {
		if err := validateR2Connection(config); err != nil {
			return err
		}
		if config.CapacityBytes == 0 || config.DailyLimit == 0 {
			return errors.New("Backup capacity and daily limit must be positive integers")
		}
	}
	return nil
}

func newR2(config Config, deploymentID string, guard func() error) (remote, error) {
	endpoint, err := r2Endpoint(config)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	// The gateway's optional upstream TLS bypass must never apply to R2 keys.
	transport.TLSClientConfig.InsecureSkipVerify = false
	transport.TLSClientConfig.MinVersion = max(tls.VersionTLS12, transport.TLSClientConfig.MinVersion)
	transport.MaxIdleConnsPerHost = 4
	transport.ResponseHeaderTimeout = 30 * time.Second
	client := s3.New(s3.Options{Region: "auto", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials:                credentials.NewStaticCredentialsProvider(config.AccessKeyID, config.SecretAccessKey, ""),
		HTTPClient:                 &http.Client{Transport: guardedTransport{base: transport, guard: guard}, Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Retryer:                    retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 3; o.MaxBackoff = 5 * time.Second }),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired, ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &r2Remote{client: client, config: config, deploymentID: deploymentID}, nil
}

func r2Error(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errors.New("R2 request was cancelled or timed out")
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NoSuchBucket":
			return errors.New("R2 bucket does not exist; check its name and jurisdiction")
		case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "Unauthorized":
			return errors.New("R2 access denied; check credentials and bucket permissions")
		case "NoSuchKey", "NotFound":
			return ErrBackupMissing
		case "PreconditionFailed", "ConditionalRequestConflict":
			return errRemoteChanged
		case "RequestTimeout", "SlowDown", "ServiceUnavailable", "InternalError":
			return errors.New("R2 is temporarily unavailable or the request timed out")
		}
	}
	var network net.Error
	if errors.As(err, &network) {
		return errors.New("Cannot reach the R2 endpoint")
	}
	// Only fixed protocol identifiers are safe to expose. SDK error strings can
	// contain request URLs, headers, credentials, or provider response bodies.
	operation := "request"
	var operationError *smithy.OperationError
	if errors.As(err, &operationError) && slices.Contains([]string{"AbortMultipartUpload", "CompleteMultipartUpload", "CreateMultipartUpload", "DeleteObject", "GetObject", "HeadObject", "ListBuckets", "ListMultipartUploads", "ListObjectsV2", "ListParts", "PutObject", "UploadPart"}, operationError.Operation()) {
		operation = operationError.Operation()
	}
	status := 0
	var responseError *smithyhttp.ResponseError
	if errors.As(err, &responseError) && responseError.Response != nil && responseError.Response.Response != nil {
		if value := responseError.HTTPStatusCode(); value >= 100 && value <= 599 {
			status = value
		}
	}
	code := "UnknownError"
	if api != nil {
		if value := api.ErrorCode(); slices.Contains([]string{"NotImplemented", "InvalidRequest", "InvalidArgument", "BadDigest", "InvalidDigest", "MalformedXML", "InvalidPart", "InvalidPartOrder", "NoSuchUpload", "EntityTooSmall", "EntityTooLarge", "TooManyParts", "MethodNotAllowed", "UnsupportedOperation", "RequestTimeTooSkewed", "RequestExpired", "AuthorizationHeaderMalformed"}, value) {
			code = value
		}
	}
	return common.NewMessage("R2 {{operation}} failed (HTTP {{status}}, code {{code}})", map[string]any{"operation": operation, "status": status, "code": code})
}

func isMissing(err error) bool {
	var api smithy.APIError
	return errors.As(err, &api) && (api.ErrorCode() == "NoSuchKey" || api.ErrorCode() == "NotFound")
}
func (r *r2Remote) key(id, extension string) string {
	return r.config.Prefix + "/archives/" + id + extension
}

func (r *r2Remote) namespace(ctx context.Context, create bool) (string, error) {
	key := r.config.Prefix + "/namespace.json"
	result, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &r.config.Bucket, Key: &key})
	if isMissing(err) {
		if !create {
			return "", nil
		}
		data, marshalErr := common.Marshal(map[string]any{"format": "new-api-database-backup", "version": ArchiveVersion, "deployment_id": r.deploymentID})
		if marshalErr != nil {
			return "", marshalErr
		}
		_, err = r.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &r.config.Bucket, Key: &key, Body: bytes.NewReader(data), IfNoneMatch: aws.String("*"), ContentType: aws.String("application/json")})
		if err == nil {
			return r.deploymentID, nil
		}
		// A competing initialization is only adopted after reading its marker.
		result, err = r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &r.config.Bucket, Key: &key})
	}
	if err != nil {
		return "", r2Error(err)
	}
	defer result.Body.Close()
	var marker struct {
		Format       string `json:"format"`
		Version      int    `json:"version"`
		DeploymentID string `json:"deployment_id"`
	}
	data, err := io.ReadAll(io.LimitReader(result.Body, 4097))
	if err != nil {
		return "", r2Error(err)
	}
	if len(data) > 4096 || common.Unmarshal(data, &marker) != nil || marker.Format != "new-api-database-backup" || marker.Version != ArchiveVersion {
		return "", errors.New("The R2 prefix does not contain a supported backup namespace")
	}
	if _, err = uuid.Parse(marker.DeploymentID); err != nil {
		return "", errors.New("Invalid backup deployment identity")
	}
	return marker.DeploymentID, nil
}

func validManifest(m Manifest, namespace, id string) bool {
	_, idErr := uuid.Parse(m.ID)
	digest, hashErr := hex.DecodeString(m.SHA256)
	return namespace != "" && idErr == nil && m.ID == id && m.DeploymentID == namespace && m.ArchiveVersion == ArchiveVersion && m.SnapshotAt > 0 && m.SnapshotAt <= 253402300799 && m.Size > 0 && m.Size <= 9007199254740991 && m.DatabaseBytes >= 0 && m.DatabaseBytes <= 9007199254740991 && hashErr == nil && len(digest) == sha256.Size
}

// Upload and verification receipts may advance while the snapshot is unchanged.
func (m Manifest) sameArchive(other Manifest) bool {
	m.UploadedAt, m.VerifiedAt = other.UploadedAt, other.VerifiedAt
	return m == other
}

// BucketUsage includes every object and uploaded multipart part in the selected
// bucket. It never reads object content, creates a namespace, or lists buckets.
// Its result is display-only; the dedicated backup prefix retains its quota.
func (r *r2Remote) BucketUsage(ctx context.Context) (int64, error) {
	return r.scanStorage(ctx, nil, nil, nil)
}

// Both quota admission and the display-only bucket total require a complete,
// non-overlapping inventory, including unfinished multipart uploads.
func (r *r2Remote) scanStorage(ctx context.Context, prefix *string, objectFound func(string, int64, string), uploadFound func(multipartObject)) (int64, error) {
	var used int64
	var continuationToken *string
	seenPages := map[string]bool{}
	lastKey := ""
	for {
		page, err := r.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &r.config.Bucket, Prefix: prefix, ContinuationToken: continuationToken})
		if err != nil {
			return 0, r2Error(err)
		}
		for _, object := range page.Contents {
			key := aws.ToString(object.Key)
			if key == "" || key <= lastKey || !strings.HasPrefix(key, aws.ToString(prefix)) || object.Size == nil || *object.Size < 0 || used > math.MaxInt64-*object.Size {
				return 0, errBucketUsage
			}
			lastKey = key
			used += *object.Size
			if objectFound != nil {
				objectFound(key, *object.Size, aws.ToString(object.ETag))
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		next := aws.ToString(page.NextContinuationToken)
		if next == "" || seenPages[next] {
			return 0, errBucketUsage
		}
		seenPages[next] = true
		continuationToken = page.NextContinuationToken
	}
	var keyMarker, uploadMarker *string
	seenUploads := map[[2]string]struct{}{}
	seenUploadPages := map[[2]string]bool{}
	for {
		page, err := r.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &r.config.Bucket, Prefix: prefix, KeyMarker: keyMarker, UploadIdMarker: uploadMarker})
		if err != nil {
			return 0, r2Error(err)
		}
		for _, upload := range page.Uploads {
			identity := [2]string{aws.ToString(upload.Key), aws.ToString(upload.UploadId)}
			if identity[0] == "" || identity[1] == "" || !strings.HasPrefix(identity[0], aws.ToString(prefix)) {
				return 0, errBucketUsage
			}
			if _, duplicate := seenUploads[identity]; duplicate {
				return 0, errBucketUsage
			}
			seenUploads[identity] = struct{}{}
			var partMarker *string
			lastPart := int32(0)
			item := multipartObject{Key: identity[0], ID: identity[1]}
			for {
				parts, err := r.client.ListParts(ctx, &s3.ListPartsInput{Bucket: &r.config.Bucket, Key: upload.Key, UploadId: upload.UploadId, PartNumberMarker: partMarker})
				if err != nil {
					return 0, r2Error(err)
				}
				for _, part := range parts.Parts {
					number := aws.ToInt32(part.PartNumber)
					if number <= lastPart || number > 10000 || part.Size == nil || *part.Size < 0 || used > math.MaxInt64-*part.Size {
						return 0, errBucketUsage
					}
					lastPart = number
					item.Size += *part.Size
					used += *part.Size
				}
				if !aws.ToBool(parts.IsTruncated) {
					break
				}
				marker, err := strconv.ParseInt(aws.ToString(parts.NextPartNumberMarker), 10, 32)
				previous, _ := strconv.ParseInt(aws.ToString(partMarker), 10, 32)
				if err != nil || marker <= previous || marker != int64(lastPart) || marker >= 10000 {
					return 0, errBucketUsage
				}
				partMarker = parts.NextPartNumberMarker
			}
			if uploadFound != nil {
				uploadFound(item)
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		nextKey, nextUpload := aws.ToString(page.NextKeyMarker), aws.ToString(page.NextUploadIdMarker)
		nextPage := [2]string{nextKey, nextUpload}
		if nextKey == "" || nextKey < aws.ToString(keyMarker) || nextKey == aws.ToString(keyMarker) && nextUpload == "" || seenUploadPages[nextPage] {
			return 0, errBucketUsage
		}
		seenUploadPages[nextPage] = true
		keyMarker, uploadMarker = page.NextKeyMarker, page.NextUploadIdMarker
	}
	return used, nil
}

func (r *r2Remote) List(ctx context.Context) (inventory, error) {
	inv := inventory{Backups: []Backup{}}
	namespace, err := r.namespace(ctx, false)
	if err != nil {
		return inv, err
	}
	inv.Namespace = namespace
	prefix := r.config.Prefix + "/archives/"
	archiveIndex := map[string]int{}
	archiveTags := map[string]string{}
	type manifestFile struct{ id, etag string }
	var metadata []manifestFile
	_, err = r.scanStorage(ctx, &prefix, func(key string, size int64, etag string) {
		name := strings.TrimPrefix(key, prefix)
		if id, archive := strings.CutSuffix(name, ".archive"); archive {
			inv.UsedBytes += size
			if _, err := uuid.Parse(id); err == nil {
				archiveIndex[id] = len(inv.Backups)
				archiveTags[id] = etag
				inv.Backups = append(inv.Backups, Backup{Manifest: Manifest{ID: id, Size: size}, ActualSize: size, Reason: "Backup metadata is missing or invalid"})
			}
			return
		}
		inv.MetadataBytes += size
		if id, found := strings.CutSuffix(name, ".json"); found && namespace != "" {
			if _, err := uuid.Parse(id); err == nil {
				metadata = append(metadata, manifestFile{id: id, etag: etag})
			}
		}
	}, func(item multipartObject) {
		if strings.HasSuffix(item.Key, ".archive") {
			inv.UsedBytes += item.Size
			inv.Multipart = append(inv.Multipart, item)
		} else {
			inv.MetadataBytes += item.Size
		}
	})
	if err != nil {
		return inventory{}, err
	}
	// Ownership requires both the namespace and a listed, valid manifest. An
	// absent archive still leaves its owned manifest eligible for cleanup.
	inv.manifests = make(map[string]listedManifest, len(metadata))
	for _, file := range metadata {
		entry, err := r.readListedManifest(ctx, namespace, file.id, file.etag)
		if err != nil {
			return inv, err
		}
		inv.manifests[file.id] = entry
		manifest := entry.manifest
		if manifest.ID == "" {
			continue
		}
		index, exists := archiveIndex[file.id]
		if !exists {
			inv.OrphanManifests = append(inv.OrphanManifests, manifest)
			continue
		}
		backup := &inv.Backups[index]
		backup.Manifest = manifest
		backup.Restorable = manifest.Size == backup.ActualSize && manifest.VerifiedAt > 0
		backup.Reason = ""
		if !backup.Restorable {
			backup.Reason = "Backup content has not passed verification"
		}
		if r.config.RetentionDays != nil {
			expiry := manifest.SnapshotAt + int64(*r.config.RetentionDays)*86400
			backup.ExpiresAt = &expiry
		}
	}
	r.manifests = inv.manifests
	r.archives = archiveTags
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

// If-Match must name exactly one strong entity tag. A wildcard or a list
// of tags would also authorize a different version of an object.
func strongETag(tag string) bool {
	if len(tag) <= 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for i := 1; i < len(tag)-1; i++ {
		if tag[i] <= ' ' || tag[i] == '"' || tag[i] == 127 {
			return false
		}
	}
	return true
}

// Repeated scans still list the namespace marker, every object and every part.
// A matching strong ETag identifies previously parsed JSON within this task.
// Archives themselves always use a full SHA-256 readback.
func (r *r2Remote) readListedManifest(ctx context.Context, namespace, id, etag string) (listedManifest, error) {
	if previous, ok := r.manifests[id]; ok && strongETag(etag) && previous.etag == etag && previous.manifest.DeploymentID == namespace {
		return previous, nil
	}
	key := r.key(id, ".json")
	object, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &r.config.Bucket, Key: &key})
	if isMissing(err) {
		return listedManifest{}, nil
	}
	if err != nil {
		return listedManifest{}, r2Error(err)
	}
	defer object.Body.Close()
	var entry listedManifest
	if tag := aws.ToString(object.ETag); strongETag(etag) && tag != "" {
		if tag != etag {
			return listedManifest{}, errRemoteChanged
		}
		entry.etag = etag
	}
	data, err := io.ReadAll(io.LimitReader(object.Body, 65537))
	if err != nil {
		return listedManifest{}, r2Error(err)
	}
	if len(data) > 65536 || common.Unmarshal(data, &entry.manifest) != nil || !validManifest(entry.manifest, namespace, id) {
		return listedManifest{}, nil
	}
	return entry, nil
}

func (r *r2Remote) PutManifest(ctx context.Context, m Manifest) error {
	namespace, err := r.namespace(ctx, false)
	if err != nil {
		return err
	}
	if namespace != m.DeploymentID {
		return errRemoteChanged
	}
	data, err := common.Marshal(m)
	if err != nil {
		return err
	}
	key := r.key(m.ID, ".json")
	input := &s3.PutObjectInput{Bucket: &r.config.Bucket, Key: &key, Body: bytes.NewReader(data), ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*")}
	if previous, exists := r.manifests[m.ID]; exists {
		if !strongETag(previous.etag) || !previous.manifest.sameArchive(m) {
			return errRemoteChanged
		}
		input.IfNoneMatch, input.IfMatch = nil, &previous.etag
	}
	result, err := r.client.PutObject(ctx, input)
	if err != nil {
		return r2Error(err)
	}
	if r.manifests == nil {
		r.manifests = map[string]listedManifest{}
	}
	r.manifests[m.ID] = listedManifest{etag: aws.ToString(result.ETag), manifest: m}
	return nil
}

// Only a failed Complete can still be settled immediately by the caller's
// mandatory full readback. Earlier failures leave the upload pending.
type uncertainCompletion struct{ error }

func (r *r2Remote) Upload(ctx context.Context, m Manifest, path string) error {
	namespace, err := r.namespace(ctx, true)
	if err != nil {
		return err
	}
	if namespace != m.DeploymentID {
		return errors.New("Invalid backup deployment identity")
	}
	if err := r.PutManifest(ctx, m); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	key := r.key(m.ID, ".archive")
	created, err := r.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &r.config.Bucket, Key: &key})
	if err != nil {
		return r2Error(err)
	}
	partSize := max(int64(16*1024*1024), (m.Size+9999)/10000)
	completed := make([]types.CompletedPart, 0, (m.Size+partSize-1)/partSize)
	// SectionReader keeps memory bounded independently of archive and part size.
	// R2 supports Content-MD5 for part transport integrity. The complete archive
	// is independently read back and verified with SHA-256 after upload.
	for offset := int64(0); offset < m.Size; offset += partSize {
		length := min(partSize, m.Size-offset)
		hash := md5.New()
		if _, err = io.Copy(hash, io.NewSectionReader(f, offset, length)); err != nil {
			return err
		}
		checksum := base64.StdEncoding.EncodeToString(hash.Sum(nil))
		number := int32(len(completed) + 1)
		part, err := r.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &r.config.Bucket, Key: &key, UploadId: created.UploadId, PartNumber: &number, Body: io.NewSectionReader(f, offset, length), ContentLength: &length, ContentMD5: &checksum})
		if err != nil {
			return r2Error(err)
		}
		completed = append(completed, types.CompletedPart{PartNumber: &number, ETag: part.ETag})
	}
	_, err = r.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &r.config.Bucket, Key: &key, UploadId: created.UploadId, IfNoneMatch: aws.String("*"), MultipartUpload: &types.CompletedMultipartUpload{Parts: completed}})
	if err != nil {
		return &uncertainCompletion{r2Error(err)}
	}
	return nil
}

func (r *r2Remote) readArchive(ctx context.Context, m Manifest, destination io.Writer) error {
	key := r.key(m.ID, ".archive")
	obj, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &r.config.Bucket, Key: &key})
	if err != nil {
		return r2Error(err)
	}
	defer obj.Body.Close()
	if aws.ToInt64(obj.ContentLength) != m.Size {
		return ErrBackupSize
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(hash, destination), io.LimitReader(obj.Body, m.Size+1))
	if err != nil {
		return r2Error(err)
	}
	if written != m.Size || hex.EncodeToString(hash.Sum(nil)) != m.SHA256 {
		return ErrBackupChecksum
	}
	return nil
}
func (r *r2Remote) Verify(ctx context.Context, m Manifest) error {
	return r.readArchive(ctx, m, io.Discard)
}
func (r *r2Remote) Download(ctx context.Context, m Manifest, path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if err = r.readArchive(ctx, m, f); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}
func (r *r2Remote) Delete(ctx context.Context, m Manifest) (deleteResult, error) {
	result := deleteResult{}
	manifestTag, err := r.deletionVersion(ctx, m)
	if err != nil {
		return result, err
	}
	archiveTag := r.archives[m.ID]
	if !strongETag(archiveTag) {
		return result, errRemoteChanged
	}
	archiveKey := r.key(m.ID, ".archive")
	head, err := r.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &r.config.Bucket, Key: &archiveKey, IfMatch: &archiveTag})
	if err != nil {
		return result, r2Error(err)
	}
	if aws.ToString(head.ETag) != archiveTag {
		return result, errRemoteChanged
	}
	// Delete the archive first. A remaining manifest is harmless and discoverable.
	for _, extension := range []string{".archive", ".json"} {
		key := r.key(m.ID, extension)
		tag := archiveTag
		if extension == ".json" {
			tag = manifestTag
		}
		if _, err := r.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &r.config.Bucket, Key: &key, IfMatch: &tag}); err != nil {
			return result, r2Error(err)
		}
		if extension == ".archive" {
			result.ArchiveDeleted = true
		} else {
			result.ManifestDeleted = true
		}
	}
	return result, nil
}
func (r *r2Remote) DeleteManifest(ctx context.Context, manifest Manifest) error {
	tag, err := r.deletionVersion(ctx, manifest)
	if err != nil {
		return err
	}
	archiveKey := r.key(manifest.ID, ".archive")
	if _, err := r.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &r.config.Bucket, Key: &archiveKey}); !isMissing(err) {
		if err != nil {
			return r2Error(err)
		}
		return errRemoteChanged
	}
	key := r.key(manifest.ID, ".json")
	_, err = r.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &r.config.Bucket, Key: &key, IfMatch: &tag})
	return r2Error(err)
}

// Destructive operations require the exact manifest observed by this task.
// Both HEAD and conditional DELETE are needed: a changed manifest must stop
// archive deletion, and a change after HEAD must still protect that object.
func (r *r2Remote) deletionVersion(ctx context.Context, manifest Manifest) (string, error) {
	previous, exists := r.manifests[manifest.ID]
	if !exists || !strongETag(previous.etag) || previous.manifest != manifest {
		return "", errRemoteChanged
	}
	namespace, err := r.namespace(ctx, false)
	if err != nil {
		return "", err
	}
	if namespace != manifest.DeploymentID {
		return "", errRemoteChanged
	}
	key := r.key(manifest.ID, ".json")
	head, err := r.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &r.config.Bucket, Key: &key, IfMatch: &previous.etag})
	if err != nil {
		return "", r2Error(err)
	}
	if aws.ToString(head.ETag) != previous.etag {
		return "", errRemoteChanged
	}
	return previous.etag, nil
}
func (r *r2Remote) Abort(ctx context.Context, item multipartObject) error {
	_, err := r.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &r.config.Bucket, Key: &item.Key, UploadId: &item.ID})
	return r2Error(err)
}
func (r *r2Remote) probeVersion(ctx context.Context, key string, payload []byte) (string, error) {
	obj, err := r.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &r.config.Bucket, Key: &key})
	if err != nil {
		return "", r2Error(err)
	}
	defer obj.Body.Close()
	data, err := io.ReadAll(io.LimitReader(obj.Body, int64(len(payload))+1))
	tag := aws.ToString(obj.ETag)
	if err != nil || !bytes.Equal(data, payload) || !strongETag(tag) {
		return "", errors.New("R2 test object verification failed")
	}
	return tag, nil
}

func (r *r2Remote) Test(ctx context.Context) (resultErr error) {
	if !bucketPattern.MatchString(r.config.Bucket) {
		return errors.New("Invalid R2 bucket name")
	}
	key := r.config.Prefix + "/probes/" + uuid.NewString()
	payload := []byte(uuid.NewString())
	var tag string
	// A lost PUT may leave our probe or someone else's object at this key.
	// Only a readback of our random value authorizes a conditional delete.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		var err error
		if tag == "" {
			tag, err = r.probeVersion(cleanupCtx, key, payload)
			if errors.Is(err, ErrBackupMissing) {
				return
			}
		}
		if err == nil {
			_, err = r.client.DeleteObject(cleanupCtx, &s3.DeleteObjectInput{Bucket: &r.config.Bucket, Key: &key, IfMatch: &tag})
			err = r2Error(err)
		}
		if err != nil {
			resultErr = common.NewMessage("R2 test object cleanup failed: {{reason}}", map[string]any{"reason": err.Error()})
		}
	}()
	if _, err := r.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &r.config.Bucket, Key: &key, Body: bytes.NewReader(payload), IfNoneMatch: aws.String("*")}); err != nil {
		return r2Error(err)
	}
	var err error
	if tag, err = r.probeVersion(ctx, key, payload); err != nil {
		return err
	}
	page, err := r.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &r.config.Bucket, Prefix: &key, MaxKeys: aws.Int32(2)})
	if err != nil {
		return r2Error(err)
	}
	if !slices.ContainsFunc(page.Contents, func(o types.Object) bool { return aws.ToString(o.Key) == key }) {
		return errors.New("R2 test object could not be listed")
	}
	return nil
}
func (r *r2Remote) Buckets(ctx context.Context) ([]string, bool, error) {
	names := []string{}
	paginator := s3.NewListBucketsPaginator(r.client, &s3.ListBucketsInput{})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			var api smithy.APIError
			if errors.As(err, &api) && api.ErrorCode() == "AccessDenied" {
				return []string{}, true, nil
			}
			return nil, false, r2Error(err)
		}
		for _, bucket := range page.Buckets {
			names = append(names, aws.ToString(bucket.Name))
		}
	}
	slices.Sort(names)
	return names, false, nil
}
