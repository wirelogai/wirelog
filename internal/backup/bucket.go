package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	// smallTimeout covers one small object, listTimeout one listing.
	smallTimeout  = 10 * time.Second
	listTimeout   = 30 * time.Second
	clientRetries = 3
	// streamPartSize bounds the memory of a streamed upload. With 10,000 parts
	// it still allows 160 GB, far beyond any relational database here.
	streamPartSize = 16 << 20
	// A bucket that somebody else can write to must not fill the memory.
	maxSmallObject = 1 << 20
	maxManifest    = 128 << 10
	// The list in instance.json needs 19 bytes for each backup.
	maxOwner     = 16 << 20
	maxErasures  = 64 << 20
	maxStoreText = 300

	schemeTLS   = "https"
	deleteBatch = 1000
)

var (
	// ErrNoConditionalWrites means the store ignores If-Match or If-None-Match,
	// so two containers could both believe they own the bucket.
	ErrNoConditionalWrites = errors.New("the bucket's store does not support conditional writes (If-None-Match and If-Match), " +
		"which WireLog needs to keep two containers from sharing one bucket")

	errNotFound        = errors.New("object not found")
	errConditionFailed = errors.New("object changed since it was read")
	errRejected        = errors.New("the bucket rejected the request")
	errUnreachable     = errors.New("the bucket is unreachable")
	errBucketURL       = errors.New("WIRELOG_BUCKET_URL must look like https://endpoint/bucket or https://endpoint/bucket/prefix, without credentials or a query")
	errNoDate          = fmt.Errorf("%w: its answers carry no Date header, and WireLog needs the store's clock", errRejected)
	errTooLarge        = errors.New("object is larger than expected")
)

// MaxKept is how many backups the settings may ask to keep. Every one of them is
// listed in instance.json, which must stay far below maxOwner.
const MaxKept = 200_000

// BucketConfig is where backups live and how to get in.
type BucketConfig struct {
	URL       string
	KeyID     string
	KeySecret string
	Region    string
}

// Bucket is the small part of S3 that backups need. Keys are relative to the
// configured prefix.
type Bucket struct {
	client *minio.Client
	host   string
	name   string
	prefix string
	// clockOffset is the store's clock minus ours, in nanoseconds.
	clockOffset atomic.Int64
}

// CheckBucketURL validates a bucket URL and returns it with a trailing slash.
func CheckBucketURL(raw string) (string, error) {
	u, _, _, err := parseBucketURL(raw)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func parseBucketURL(raw string) (parsed *url.URL, name, prefix string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		// The parse error repeats the URL, which could hold a pasted password.
		return nil, "", "", errBucketURL
	}
	path := strings.Trim(u.Path, "/")
	name, prefix, _ = strings.Cut(path, "/")
	if u.Scheme != schemeTLS && u.Scheme != "http" || u.Host == "" || name == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(path, "//") {
		return nil, "", "", errBucketURL
	}
	if prefix != "" {
		prefix += "/"
	}
	u.Path = "/" + path + "/"
	u.Host = strings.ToLower(u.Host) // ClickHouse compares it with a lower-case one
	return u, name, prefix, nil
}

// NewBucket prepares a client. It does not contact the store.
func NewBucket(cfg *BucketConfig) (*Bucket, error) {
	u, name, prefix, err := parseBucketURL(cfg.URL)
	if err != nil {
		return nil, err
	}
	secure := u.Scheme == schemeTLS
	transport, err := newTransport(secure, stallTimeout)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(u.Host, &minio.Options{
		Transport:  transport,
		Creds:      credentials.NewStaticV4(cfg.KeyID, cfg.KeySecret, ""),
		Secure:     secure,
		Region:     cfg.Region,
		MaxRetries: clientRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("prepare bucket client: %w", err)
	}
	return &Bucket{client: client, host: u.Host, name: name, prefix: prefix}, nil
}

// String names the place without credentials.
func (b *Bucket) String() string {
	return strings.TrimSuffix(b.host+"/"+b.name+"/"+b.prefix, "/")
}

// Now is the store's clock. Leases, backup IDs and retention all use it, so a
// wrong clock on one host cannot expire another host's lease or backups.
func (b *Bucket) Now() time.Time {
	return time.Now().Add(time.Duration(b.clockOffset.Load())).UTC()
}

type object struct {
	modified time.Time
	// date is when the store answered, by the clock that also set modified.
	date time.Time
	etag string
	body []byte
}

func (b *Bucket) get(ctx context.Context, key string) (*object, error) {
	return b.getUpTo(ctx, key, maxSmallObject)
}

func (b *Bucket) getUpTo(ctx context.Context, key string, limit int64) (*object, error) {
	ctx, cancel := context.WithTimeout(ctx, smallTimeout)
	defer cancel()
	body, info, header, err := minio.Core{Client: b.client}.GetObject(ctx, b.name, b.prefix+key, minio.GetObjectOptions{})
	if err != nil {
		return nil, classify("read "+key, err)
	}
	defer closeQuietly(body)
	date, err := http.ParseTime(header.Get("Date"))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", key, errNoDate)
	}
	b.clockOffset.Store(int64(time.Until(date)))
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, classify("read "+key, err)
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("read %s: %w", key, errTooLarge)
	}
	return &object{body: raw, etag: info.ETag, modified: info.LastModified, date: date}, nil
}

// open streams an object of any size.
func (b *Bucket) open(ctx context.Context, key string) (io.ReadCloser, error) {
	body, _, _, err := minio.Core{Client: b.client}.GetObject(ctx, b.name, b.prefix+key, minio.GetObjectOptions{})
	if err != nil {
		return nil, classify("read "+key, err)
	}
	return body, nil
}

// putNew writes an object only if the key is free.
func (b *Bucket) putNew(ctx context.Context, key string, body []byte) (etag string, err error) {
	var opts minio.PutObjectOptions
	opts.SetMatchETagExcept("*")
	return b.put(ctx, key, body, &opts)
}

// replace writes an object only if it still is the version with this ETag.
func (b *Bucket) replace(ctx context.Context, key, etag string, body []byte) (newETag string, err error) {
	var opts minio.PutObjectOptions
	opts.SetMatchETag(etag)
	return b.put(ctx, key, body, &opts)
}

func (b *Bucket) put(ctx context.Context, key string, body []byte, opts *minio.PutObjectOptions) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, smallTimeout)
	defer cancel()
	opts.ContentType = "application/json"
	opts.DisableMultipart = true
	info, err := b.client.PutObject(ctx, b.name, b.prefix+key, bytes.NewReader(body), int64(len(body)), *opts)
	if err != nil {
		return "", classify("write "+key, err)
	}
	return info.ETag, nil
}

// putStream uploads content of unknown length with bounded memory.
func (b *Bucket) putStream(ctx context.Context, key string, r io.Reader) error {
	_, err := b.client.PutObject(ctx, b.name, b.prefix+key, r, -1, minio.PutObjectOptions{
		ContentType: "application/gzip", PartSize: streamPartSize, NumThreads: 1,
	})
	if err != nil {
		return classify("write "+key, err)
	}
	return nil
}

func (b *Bucket) delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, smallTimeout)
	defer cancel()
	err := b.client.RemoveObject(ctx, b.name, b.prefix+key, minio.RemoveObjectOptions{})
	if err != nil {
		return classify("delete "+key, err)
	}
	return nil
}

// listDirs returns the names directly under a key prefix that ends in "/".
func (b *Bucket) listDirs(ctx context.Context, prefix string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	full := b.prefix + prefix
	var names []string
	for info := range b.client.ListObjects(ctx, b.name, minio.ListObjectsOptions{Prefix: full}) {
		if info.Err != nil {
			return nil, classify("list "+prefix, info.Err)
		}
		name, isDir := strings.CutSuffix(strings.TrimPrefix(info.Key, full), "/")
		if isDir {
			names = append(names, name)
		}
	}
	return names, nil
}

// listErasures returns the names of the recorded erasures, with the time each was
// written by the store's clock.
func (b *Bucket) listErasures(ctx context.Context) (map[string]time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	full := b.prefix + erasuresKey
	names := make(map[string]time.Time)
	for info := range b.client.ListObjects(ctx, b.name, minio.ListObjectsOptions{Prefix: full}) {
		if info.Err != nil {
			return nil, classify("list "+erasuresKey, info.Err)
		}
		if !strings.HasSuffix(info.Key, "/") {
			names[strings.TrimPrefix(info.Key, full)] = info.LastModified
		}
	}
	return names, nil
}

// deleteTree removes everything under a key prefix that ends in "/".
func (b *Bucket) deleteTree(ctx context.Context, prefix string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	batch := make([]minio.ObjectInfo, 0, deleteBatch)
	for info := range b.client.ListObjects(ctx, b.name, minio.ListObjectsOptions{Prefix: b.prefix + prefix, Recursive: true}) {
		if info.Err != nil {
			return classify("list "+prefix, info.Err)
		}
		batch = append(batch, minio.ObjectInfo{Key: info.Key})
		if len(batch) == deleteBatch {
			err := b.deleteBatch(ctx, batch)
			if err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	return b.deleteBatch(ctx, batch)
}

func (b *Bucket) deleteBatch(ctx context.Context, batch []minio.ObjectInfo) error {
	if len(batch) == 0 {
		return nil
	}
	objects := make(chan minio.ObjectInfo, len(batch))
	for i := range batch {
		objects <- batch[i]
	}
	close(objects)
	var firstErr error
	for failed := range b.client.RemoveObjects(ctx, b.name, objects, minio.RemoveObjectsOptions{}) {
		if firstErr == nil && failed.Err != nil {
			firstErr = classify("delete "+failed.ObjectName, failed.Err)
		}
	}
	return firstErr
}

// checkConditionalWrites proves the store honors both conditions. One lost
// answer looks the same as a store that does not, so it asks twice.
func (b *Bucket) checkConditionalWrites(ctx context.Context, probeKey string) error {
	err := b.probe(ctx, probeKey)
	if errors.Is(err, ErrNoConditionalWrites) || errors.Is(err, errConditionFailed) {
		err = b.probe(ctx, probeKey+"-2")
	}
	if errors.Is(err, errConditionFailed) {
		return ErrNoConditionalWrites
	}
	return err
}

// probe finds a store that ignores the conditions by its 200 to writes that must
// fail. It also reads the store's clock, which everything after it needs.
func (b *Bucket) probe(ctx context.Context, probeKey string) error {
	err := b.delete(ctx, probeKey)
	if err != nil {
		return err
	}
	etag, err := b.putNew(ctx, probeKey, []byte("1"))
	if err != nil {
		return conditionalError(err)
	}
	_, err = b.get(ctx, probeKey)
	if err != nil {
		return err
	}
	_, againErr := b.putNew(ctx, probeKey, []byte("2"))
	newETag, replaceErr := b.replace(ctx, probeKey, etag, []byte("3"))
	_, staleErr := b.replace(ctx, probeKey, etag, []byte("4"))
	for _, probeErr := range []error{againErr, replaceErr, staleErr} {
		if errors.Is(probeErr, errUnreachable) || errors.Is(probeErr, errRejected) {
			return conditionalError(probeErr)
		}
	}
	err = b.delete(ctx, probeKey)
	if err != nil {
		return err
	}
	if !errors.Is(againErr, errConditionFailed) || replaceErr != nil || newETag == etag || !errors.Is(staleErr, errConditionFailed) {
		return ErrNoConditionalWrites
	}
	return nil
}

func conditionalError(err error) error {
	resp, ok := errors.AsType[minio.ErrorResponse](err)
	if ok && (resp.StatusCode == http.StatusNotImplemented || resp.Code == "NotImplemented") {
		return ErrNoConditionalWrites
	}
	return err
}

func classify(what string, err error) error {
	kind := errUnreachable
	resp, ok := errors.AsType[minio.ErrorResponse](err)
	if ok {
		switch {
		case resp.StatusCode == http.StatusPreconditionFailed, resp.StatusCode == http.StatusConflict,
			resp.Code == minio.PreconditionFailed:
			kind = errConditionFailed
		case resp.Code == minio.NoSuchKey:
			kind = errNotFound
		case resp.Code == minio.NoSuchBucket, resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden,
			resp.StatusCode == http.StatusBadRequest, resp.StatusCode == http.StatusNotFound:
			kind = errRejected
		}
	}
	return fmt.Errorf("%w (%s: %w)", kind, what, &storeError{err})
}

// storeError shortens what the store said, which can be anything.
type storeError struct{ err error }

func (e *storeError) Error() string { return clip(e.err.Error(), maxStoreText) }
func (e *storeError) Unwrap() error { return e.err }

func clip(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "..."
}

func closeQuietly(c io.Closer) {
	_ = c.Close()
}
