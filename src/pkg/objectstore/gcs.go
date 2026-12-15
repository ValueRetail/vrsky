package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// gcsStore is the Google Cloud Storage ObjectStore backend.
type gcsStore struct {
	client *storage.Client
	bucket string
	sse    SSEConfig
}

// newGCSStore builds a GCS client. Credentials come from a service-account JSON
// when set; an Endpoint override targets the fake-gcs-server emulator (no auth).
func newGCSStore(ctx context.Context, cfg *Config) (ObjectStore, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("gcs: bucket is required")
	}

	var opts []option.ClientOption
	if cfg.Endpoint != "" {
		opts = append(opts, option.WithEndpoint(cfg.Endpoint))
	}
	switch {
	case cfg.CredentialsJSON != "":
		opts = append(opts, option.WithCredentialsJSON([]byte(cfg.CredentialsJSON)))
	case cfg.Endpoint != "":
		// Emulator (fake-gcs-server) needs no credentials.
		opts = append(opts, option.WithoutAuthentication())
	}

	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("gcs: new client: %w", cleanPlain(err))
	}
	return &gcsStore{client: client, bucket: cfg.Bucket, sse: cfg.SSE}, nil
}

func (g *gcsStore) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	it := g.client.Bucket(g.bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gcs list %q: %w", prefix, cleanPlain(err))
		}
		if attrs.Name == "" { // synthetic prefix entry
			continue
		}
		out = append(out, Object{Key: attrs.Name, Size: attrs.Size, LastModified: attrs.Updated,
			Version: strconv.FormatInt(attrs.Generation, 10)})
	}
	return out, nil
}

// gcsGetErr marks a missing object as ErrNotFound. Unlike S3 and Azure, GCS
// cannot tell a missing object from a missing bucket on a read: the client
// maps the 404 for either to storage.ErrObjectNotExist (NewReader never
// returns storage.ErrBucketNotExist), so a missing bucket is ErrNotFound too.
func gcsGetErr(err error) error {
	err = cleanPlain(err)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return notFound(err)
	}
	return err
}

func (g *gcsStore) Get(ctx context.Context, key string) ([]byte, string, error) {
	rc, err := g.client.Bucket(g.bucket).Object(key).NewReader(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("gcs get %q: %w", key, gcsGetErr(err))
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return nil, "", fmt.Errorf("gcs read %q: %w", key, cleanPlain(err))
	}
	return body, rc.Attrs.ContentType, nil
}

// GetStream returns the object body as a stream. The caller must Close it. The
// GCS reader streams, so a multi-GB object is not buffered in memory.
func (g *gcsStore) GetStream(ctx context.Context, key string) (io.ReadCloser, string, error) {
	rc, err := g.client.Bucket(g.bucket).Object(key).NewReader(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("gcs get %q: %w", key, gcsGetErr(err))
	}
	return rc, rc.Attrs.ContentType, nil
}

// PutStream uploads by copying body into the object Writer, which flushes in
// chunks (default 16 MiB) rather than buffering the whole object in memory.
//
// A body that fails aborts the upload, like S3 and Azure: Close would commit
// what was copied so far, so the writer's context is cancelled first. Close
// then returns without finalising and waits for the upload to stop.
func (g *gcsStore) PutStream(ctx context.Context, key string, body io.Reader, contentType string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.client.Bucket(g.bucket).Object(key).NewWriter(ctx)
	if contentType != "" {
		w.ContentType = contentType
	}
	if g.sse.KMSKeyID != "" {
		w.KMSKeyName = g.sse.KMSKeyID
	}
	if _, err := io.Copy(w, body); err != nil {
		cancel()
		_ = w.Close()
		return fmt.Errorf("gcs put-stream %q: %w", key, cleanPlain(err))
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("gcs put-stream %q close: %w", key, cleanPlain(err))
	}
	return nil
}

func (g *gcsStore) Put(ctx context.Context, key string, body []byte, contentType string) error {
	w := g.client.Bucket(g.bucket).Object(key).NewWriter(ctx)
	if contentType != "" {
		w.ContentType = contentType
	}
	// GCS objects are always encrypted at rest; a customer-managed key (CMEK,
	// named in KMSKeyID) is the configurable knob.
	if g.sse.KMSKeyID != "" {
		w.KMSKeyName = g.sse.KMSKeyID
	}
	if _, err := w.Write(body); err != nil {
		_ = w.Close()
		return fmt.Errorf("gcs put %q: %w", key, cleanPlain(err))
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("gcs put %q close: %w", key, cleanPlain(err))
	}
	return nil
}

// Stat reads the object's attributes. As with Get, GCS reports a missing
// bucket as a missing object (see gcsGetErr). Version is the generation, which
// changes only when the content is written, not on a metadata update.
func (g *gcsStore) Stat(ctx context.Context, key string) (Object, error) {
	attrs, err := g.client.Bucket(g.bucket).Object(key).Attrs(ctx)
	if err != nil {
		return Object{}, fmt.Errorf("gcs stat %q: %w", key, gcsGetErr(err))
	}
	return Object{Key: key, Size: attrs.Size, LastModified: attrs.Updated,
		Version: strconv.FormatInt(attrs.Generation, 10)}, nil
}

func (g *gcsStore) Delete(ctx context.Context, key string) error {
	if err := g.client.Bucket(g.bucket).Object(key).Delete(ctx); err != nil {
		return fmt.Errorf("gcs delete %q: %w", key, cleanPlain(err))
	}
	return nil
}

func (g *gcsStore) Copy(ctx context.Context, srcKey, dstKey string) error {
	src := g.client.Bucket(g.bucket).Object(srcKey)
	dst := g.client.Bucket(g.bucket).Object(dstKey)
	if _, err := dst.CopierFrom(src).Run(ctx); err != nil {
		return fmt.Errorf("gcs copy %q->%q: %w", srcKey, dstKey, cleanPlain(err))
	}
	return nil
}

var _ Conditional = (*gcsStore)(nil)

// DeleteIf deletes key with ifGenerationMatch (#718); GCS answers a changed
// object with 412.
func (g *gcsStore) DeleteIf(ctx context.Context, key, version string) error {
	gen, err := strconv.ParseInt(version, 10, 64)
	if err != nil {
		return fmt.Errorf("gcs delete %q: version %q is not a generation: %w", key, version, err)
	}
	obj := g.client.Bucket(g.bucket).Object(key).If(storage.Conditions{GenerationMatch: gen})
	if err := obj.Delete(ctx); err != nil {
		return fmt.Errorf("gcs delete %q: %w", key, gcsCondErr(err))
	}
	return nil
}

// CopyIf copies with ifSourceGenerationMatch.
func (g *gcsStore) CopyIf(ctx context.Context, srcKey, dstKey, version string) error {
	gen, err := strconv.ParseInt(version, 10, 64)
	if err != nil {
		return fmt.Errorf("gcs copy %q->%q: version %q is not a generation: %w", srcKey, dstKey, version, err)
	}
	src := g.client.Bucket(g.bucket).Object(srcKey).If(storage.Conditions{GenerationMatch: gen})
	dst := g.client.Bucket(g.bucket).Object(dstKey)
	if _, err := dst.CopierFrom(src).Run(ctx); err != nil {
		return fmt.Errorf("gcs copy %q->%q: %w", srcKey, dstKey, gcsCondErr(err))
	}
	return nil
}

// gcsCondErr marks the answers to a conditional request: 412 is a changed
// object, a 404 a missing one.
func gcsCondErr(err error) error {
	err = cleanPlain(err)
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusPreconditionFailed {
		return versionChanged(err)
	}
	if errors.As(err, &gerr) && gerr.Code == http.StatusNotFound {
		return notFound(err)
	}
	return gcsGetErr(err)
}

// Close releases the underlying GCS storage.Client (connection pool + goroutines).
func (s *gcsStore) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}
