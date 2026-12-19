// Package s3 keeps manifest files in a content-addressed S3 bucket: it serves byte ranges of them and uploads
// verified copies. A blob lives at <prefix>/blobs/<alg>/<hex>, so revisions that share a file share one object, and
// an object exists only once its bytes matched the manifest digest.
package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	s3api "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

const (
	DefaultPartSize    = 16 << 20
	DefaultMaxInFlight = 8
	// maxParts is S3's limit on the parts of one multipart upload.
	maxParts = 10000
)

var ErrDigestMismatch = errors.New("s3: digest mismatch")

// Location is a bucket and a key prefix. Its URI, s3://<bucket>/<prefix>, is what ModelRevision.status.mirror records.
type Location struct {
	Bucket string
	// Prefix has no leading or trailing slash. Empty puts blobs at the bucket root.
	Prefix string
}

func NewLocation(bucket, prefix string) (Location, error) {
	if bucket == "" || strings.Contains(bucket, "/") {
		return Location{}, fmt.Errorf("s3: invalid bucket name %q", bucket)
	}
	return Location{Bucket: bucket, Prefix: strings.Trim(prefix, "/")}, nil
}

func ParseURI(uri string) (Location, error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	if !ok {
		return Location{}, fmt.Errorf("s3: URI %q does not start with s3://", uri)
	}
	bucket, prefix, _ := strings.Cut(rest, "/")
	return NewLocation(bucket, prefix)
}

func (l Location) URI() string {
	if l.Prefix == "" {
		return "s3://" + l.Bucket
	}
	return "s3://" + l.Bucket + "/" + l.Prefix
}

// Key is the object key of a blob.
func (l Location) Key(d manifest.Digest) string {
	k := "blobs/" + d.Alg().String() + "/" + d.Hex()
	if l.Prefix == "" {
		return k
	}
	return l.Prefix + "/" + k
}

// LoadClient builds a client from the default credential chain (environment, IRSA, instance role). With no region
// configured it asks the instance metadata service, since the mirror bucket is in the node's region.
func LoadClient(ctx context.Context) (*s3api.Client, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithEC2IMDSRegion())
	if err != nil {
		return nil, err
	}
	// A ranged GET carries no whole-object checksum, and the SDK would log that for every read. Readers verify each
	// blob's digest themselves.
	return s3api.NewFromConfig(cfg, func(o *s3api.Options) { o.DisableLogOutputChecksumValidationSkipped = true }), nil
}

// LazyClient returns a getter that calls load at its first use, so a node that never reads a mirror needs no cloud
// configuration. It keeps the client once a load succeeds, and loads again after a failure.
func LazyClient(load func() (*s3api.Client, error)) func() (*s3api.Client, error) {
	var mu sync.Mutex
	var client *s3api.Client
	return func() (*s3api.Client, error) {
		mu.Lock()
		defer mu.Unlock()
		if client != nil {
			return client, nil
		}
		c, err := load()
		if err != nil {
			return nil, err
		}
		client = c
		return c, nil
	}
}

// Bucket reads and writes the blobs under one Location. It is safe for concurrent use.
type Bucket struct {
	client   *s3api.Client
	loc      Location
	partSize int64
	// bufs holds the part buffers. Its capacity bounds the parts held in memory across all concurrent Puts.
	bufs chan []byte
}

var _ source.Source = (*Bucket)(nil)

type Options struct {
	// PartSize is the multipart part size, raised for files that would need more than 10000 parts. Default
	// DefaultPartSize.
	PartSize int64
	// MaxInFlight bounds the parts held in memory, read or uploading, across all Puts. Default DefaultMaxInFlight.
	MaxInFlight int
}

func New(client *s3api.Client, loc Location, opts Options) *Bucket {
	if opts.PartSize <= 0 {
		opts.PartSize = DefaultPartSize
	}
	if opts.MaxInFlight <= 0 {
		opts.MaxInFlight = DefaultMaxInFlight
	}
	b := &Bucket{client: client, loc: loc, partSize: opts.PartSize, bufs: make(chan []byte, opts.MaxInFlight)}
	for range opts.MaxInFlight {
		b.bufs <- nil
	}
	return b
}

func (b *Bucket) Location() Location { return b.loc }

func (b *Bucket) Open(ctx context.Context, f manifest.File, off, length int64) (io.ReadCloser, error) {
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	key := b.loc.Key(f.Digest)
	out, err := b.client.GetObject(ctx, &s3api.GetObjectInput{
		Bucket: &b.loc.Bucket,
		Key:    &key,
		Range:  aws.String(fmt.Sprintf("bytes=%d-%d", off, off+length-1)),
	})
	if err != nil {
		return nil, classify(err, fmt.Sprintf("get %s (%s) [%d, +%d)", key, f.Path, off, length))
	}
	return out.Body, nil
}

// Has reports whether f's blob is in the bucket. An object of another size is not f's blob, and a Put replaces it.
func (b *Bucket) Has(ctx context.Context, f manifest.File) (bool, error) {
	key := b.loc.Key(f.Digest)
	out, err := b.client.HeadObject(ctx, &s3api.HeadObjectInput{Bucket: &b.loc.Bucket, Key: &key})
	if err != nil {
		err = classify(err, "head "+key)
		if errors.Is(err, source.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return aws.ToInt64(out.ContentLength) == f.Size, nil
}

// Put uploads f's bytes, read from body, as f's blob. It hashes them on the way and makes the object visible only if
// they match f.Digest: a small file goes up in one PutObject after the check, a large one as a multipart upload that
// is completed after the check and aborted otherwise.
func (b *Bucket) Put(ctx context.Context, f manifest.File, body io.Reader) error {
	partSize := max(b.partSize, (f.Size+maxParts-1)/maxParts)
	if f.Size <= partSize {
		return b.putOne(ctx, f, body)
	}
	return b.putMultipart(ctx, f, body, partSize)
}

func (b *Bucket) putOne(ctx context.Context, f manifest.File, body io.Reader) error {
	buf, err := b.acquire(ctx, f.Size)
	if err != nil {
		return err
	}
	defer b.release(buf)
	if _, err := io.ReadFull(body, buf); err != nil {
		return fmt.Errorf("s3: read %s: %w", f.Path, err)
	}
	h := f.Digest.Alg().NewHasher(f.Size)
	h.Write(buf)
	if got := h.Digest(); got != f.Digest {
		return fmt.Errorf("%w: %s: want %s, got %s", ErrDigestMismatch, f.Path, f.Digest, got)
	}
	key := b.loc.Key(f.Digest)
	_, err = b.client.PutObject(ctx, &s3api.PutObjectInput{
		Bucket:        &b.loc.Bucket,
		Key:           &key,
		Body:          bytes.NewReader(buf),
		ContentLength: aws.Int64(f.Size),
	})
	if err != nil {
		return classify(err, "put "+key)
	}
	return nil
}

func (b *Bucket) putMultipart(ctx context.Context, f manifest.File, body io.Reader, partSize int64) (err error) {
	key := b.loc.Key(f.Digest)
	created, err := b.client.CreateMultipartUpload(ctx, &s3api.CreateMultipartUploadInput{
		Bucket:            &b.loc.Bucket,
		Key:               &key,
		ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
	})
	if err != nil {
		return classify(err, "start upload of "+key)
	}
	uploadID := created.UploadId
	defer func() {
		if err == nil {
			return
		}
		// The caller's context may be what failed, so the abort gets its own.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, aerr := b.client.AbortMultipartUpload(actx, &s3api.AbortMultipartUploadInput{Bucket: &b.loc.Bucket, Key: &key, UploadId: uploadID})
		if aerr != nil {
			err = errors.Join(err, classify(aerr, "abort upload of "+key))
		}
	}()

	uctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	parts := make([]types.CompletedPart, (f.Size+partSize-1)/partSize)
	h := f.Digest.Alg().NewHasher(f.Size)
	var wg sync.WaitGroup
	for i := range parts {
		n := min(partSize, f.Size-int64(i)*partSize)
		buf, err := b.acquire(uctx, n)
		if err != nil {
			break
		}
		if _, err := io.ReadFull(body, buf); err != nil {
			b.release(buf)
			cancel(fmt.Errorf("s3: read %s: %w", f.Path, err))
			break
		}
		h.Write(buf)
		num := int32(i + 1)
		wg.Go(func() {
			defer b.release(buf)
			out, err := b.client.UploadPart(uctx, &s3api.UploadPartInput{
				Bucket:            &b.loc.Bucket,
				Key:               &key,
				UploadId:          uploadID,
				PartNumber:        &num,
				Body:              bytes.NewReader(buf),
				ContentLength:     aws.Int64(n),
				ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
			})
			if err != nil {
				cancel(classify(err, fmt.Sprintf("upload part %d of %s", num, key)))
				return
			}
			parts[num-1] = types.CompletedPart{PartNumber: &num, ETag: out.ETag, ChecksumCRC32: out.ChecksumCRC32}
		})
	}
	wg.Wait()
	if err := context.Cause(uctx); err != nil {
		return err
	}
	if got := h.Digest(); got != f.Digest {
		return fmt.Errorf("%w: %s: want %s, got %s", ErrDigestMismatch, f.Path, f.Digest, got)
	}
	_, err = b.client.CompleteMultipartUpload(ctx, &s3api.CompleteMultipartUploadInput{
		Bucket:          &b.loc.Bucket,
		Key:             &key,
		UploadId:        uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return classify(err, "complete upload of "+key)
	}
	return nil
}

func (b *Bucket) acquire(ctx context.Context, size int64) ([]byte, error) {
	select {
	case buf := <-b.bufs:
		if int64(cap(buf)) < size {
			buf = make([]byte, max(size, b.partSize))
		}
		return buf[:size], nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (b *Bucket) release(buf []byte) { b.bufs <- buf }

// classify maps S3 failures onto the source errors by HTTP status, which HEAD responses carry without an error code.
func classify(err error, what string) error {
	err = fmt.Errorf("s3: %s: %w", what, err)
	var resp *awshttp.ResponseError
	if !errors.As(err, &resp) {
		return err
	}
	switch code := resp.HTTPStatusCode(); {
	case code == http.StatusNotFound:
		return fmt.Errorf("%w: %w", source.ErrNotFound, err)
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fmt.Errorf("%w: %w", source.ErrUnauthorized, err)
	case code == http.StatusTooManyRequests || code >= 500:
		return &source.RetryableError{Err: err}
	}
	return err
}
