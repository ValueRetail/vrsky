package objectstore

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
)

// azureStore is the Azure Blob Storage ObjectStore backend. The bucket field
// holds the container name.
type azureStore struct {
	client    *azblob.Client
	container string
	sse       SSEConfig
}

// newAzureStore builds an Azure Blob client from either a connection string
// (also the way to target the Azurite emulator) or an account name + shared key.
func newAzureStore(_ context.Context, cfg *Config) (ObjectStore, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("azure: container (bucket) is required")
	}

	var (
		client *azblob.Client
		err    error
	)
	switch {
	case cfg.ConnectionString != "":
		client, err = azblob.NewClientFromConnectionString(cfg.ConnectionString, &azblob.ClientOptions{ClientOptions: AzureClientOptions()})
	case cfg.AccountName != "" && cfg.AccountKey != "":
		cred, cerr := azblob.NewSharedKeyCredential(cfg.AccountName, cfg.AccountKey)
		if cerr != nil {
			return nil, fmt.Errorf("azure: shared key credential: %w", cerr)
		}
		serviceURL := fmt.Sprintf("https://%s.blob.core.windows.net/", cfg.AccountName)
		client, err = azblob.NewClientWithSharedKeyCredential(serviceURL, cred, &azblob.ClientOptions{ClientOptions: AzureClientOptions()})
	default:
		return nil, errors.New("azure: set connection_string, or account_name + account_key")
	}
	if err != nil {
		return nil, fmt.Errorf("azure: new client: %w", err)
	}
	if err := CheckAzureEndpoint("blob", client.URL()); err != nil {
		return nil, fmt.Errorf("azure: new client: %w", err)
	}
	return &azureStore{client: client, container: cfg.Bucket, sse: cfg.SSE}, nil
}

// CheckAzureEndpoint refuses a service endpoint ("blob", "queue") that cannot
// be a service URL. The SDK does not look at it before the first request, and a
// SAS token pasted into the endpoint without its "?" becomes part of the host,
// port or path, which error texts show (#872). The error never quotes it.
func CheckAzureEndpoint(service, serviceURL string) error {
	base, _, _ := strings.Cut(serviceURL, "?")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(u.Host, "=&") || strings.ContainsAny(u.Path, "=&@") {
		return fmt.Errorf("the %s endpoint is not a valid service URL: check account_name, or the account name, endpoint and SharedAccessSignature in the connection string", service)
	}
	return nil
}

// AzureClientOptions are the options of every Azure storage client. They set
// the SDK's own HTTP client up again with one difference: a redirect is not
// followed but is the answer (#872). Azure storage sends none. Go would send
// the request's URL, SAS token included, to the new address in the Referer
// header, and error texts would name a URL that the answer chose.
func AzureClientOptions() policy.ClientOptions {
	return policy.ClientOptions{Transport: azureHTTP}
}

var azureHTTP = newAzureHTTP()

func newAzureHTTP() *http.Client {
	return &http.Client{
		// The values of azcore's runtime/transport_default_http_client.go.
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   10,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
			TLSClientConfig: &tls.Config{
				MinVersion:    tls.VersionTLS12,
				Renegotiation: tls.RenegotiateFreelyAsClient,
			},
			HTTP2: &http.HTTP2Config{SendPingTimeout: 10 * time.Second, PingTimeout: 5 * time.Second},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// cleanBody cleans the errors of a blob's body. A chunked answer's trailer is
// quoted when it is malformed.
type cleanBody struct{ io.ReadCloser }

func (b cleanBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	return n, CleanErr(err)
}

// callerBody remembers the error of a body a caller passed in, so that it can
// be told from the request's.
type callerBody struct {
	io.Reader
	err error
}

func (b *callerBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF {
		b.err = err
	}
	return n, err
}

func (a *azureStore) List(ctx context.Context, prefix string) ([]Object, error) {
	var prefixPtr *string
	if prefix != "" {
		prefixPtr = &prefix
	}
	var out []Object
	pager := a.client.NewListBlobsFlatPager(a.container, &azblob.ListBlobsFlatOptions{Prefix: prefixPtr})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("azure list %q: %w", prefix, CleanErr(err))
		}
		if page.Segment == nil {
			continue
		}
		for _, b := range page.Segment.BlobItems {
			if b.Name == nil {
				continue
			}
			obj := Object{Key: *b.Name}
			if b.Properties != nil {
				if b.Properties.ContentLength != nil {
					obj.Size = *b.Properties.ContentLength
				}
				if b.Properties.LastModified != nil {
					obj.LastModified = *b.Properties.LastModified
				}
				if b.Properties.ETag != nil {
					obj.Version = etagVersion(string(*b.Properties.ETag))
				}
			}
			out = append(out, obj)
		}
	}
	return out, nil
}

// azureGetErr marks a missing blob as ErrNotFound. A missing container
// (ContainerNotFound) is a configuration error and stays one.
func azureGetErr(err error) error {
	err = CleanErr(err)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return notFound(err)
	}
	return err
}

func (a *azureStore) Get(ctx context.Context, key string) ([]byte, string, error) {
	resp, err := a.client.DownloadStream(ctx, a.container, key, nil)
	if err != nil {
		return nil, "", fmt.Errorf("azure get %q: %w", key, azureGetErr(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("azure read %q: %w", key, CleanErr(err))
	}
	ct := ""
	if resp.ContentType != nil {
		ct = *resp.ContentType
	}
	return body, ct, nil
}

// GetStream returns the blob body as a stream. The caller must Close it. The
// download body is streamed, so a multi-GB blob is not buffered in memory.
func (a *azureStore) GetStream(ctx context.Context, key string) (io.ReadCloser, string, error) {
	resp, err := a.client.DownloadStream(ctx, a.container, key, nil)
	if err != nil {
		return nil, "", fmt.Errorf("azure get %q: %w", key, azureGetErr(err))
	}
	ct := ""
	if resp.ContentType != nil {
		ct = *resp.ContentType
	}
	return cleanBody{resp.Body}, ct, nil
}

// PutStream uploads from body using UploadStream, which stages the reader into
// blocks and commits them, so nothing is buffered whole in memory.
func (a *azureStore) PutStream(ctx context.Context, key string, body io.Reader, contentType string) error {
	opts := &azblob.UploadStreamOptions{}
	if contentType != "" {
		ct := contentType
		opts.HTTPHeaders = &blob.HTTPHeaders{BlobContentType: &ct}
	}
	if a.sse.KMSKeyID != "" {
		scope := a.sse.KMSKeyID
		opts.CPKScopeInfo = &blob.CPKScopeInfo{EncryptionScope: &scope}
	}
	src := &callerBody{Reader: body}
	if _, err := a.client.UploadStream(ctx, a.container, key, src, opts); err != nil {
		if src.err != nil && matcher(src.err)(err) {
			return fmt.Errorf("azure put-stream %q: %w", key, cleanPlain(err))
		}
		return fmt.Errorf("azure put-stream %q: %w", key, CleanErr(err))
	}
	return nil
}

func (a *azureStore) Put(ctx context.Context, key string, body []byte, contentType string) error {
	opts := &azblob.UploadBufferOptions{}
	if contentType != "" {
		ct := contentType
		opts.HTTPHeaders = &blob.HTTPHeaders{BlobContentType: &ct}
	}
	// Azure blobs are always encrypted at rest; an encryption scope (named in
	// KMSKeyID) is the per-blob configurable knob.
	if a.sse.KMSKeyID != "" {
		scope := a.sse.KMSKeyID
		opts.CPKScopeInfo = &blob.CPKScopeInfo{EncryptionScope: &scope}
	}
	if _, err := a.client.UploadBuffer(ctx, a.container, key, body, opts); err != nil {
		return fmt.Errorf("azure put %q: %w", key, CleanErr(err))
	}
	return nil
}

// Stat reads the blob's properties. Azure names the error in a header on a
// HEAD answer too, so a missing container stays a configuration error.
func (a *azureStore) Stat(ctx context.Context, key string) (Object, error) {
	resp, err := a.client.ServiceClient().NewContainerClient(a.container).NewBlobClient(key).GetProperties(ctx, nil)
	if err != nil {
		return Object{}, fmt.Errorf("azure stat %q: %w", key, azureGetErr(err))
	}
	obj := Object{Key: key}
	if resp.ContentLength != nil {
		obj.Size = *resp.ContentLength
	}
	if resp.LastModified != nil {
		obj.LastModified = *resp.LastModified
	}
	if resp.ETag != nil {
		obj.Version = etagVersion(string(*resp.ETag))
	}
	return obj, nil
}

func (a *azureStore) Delete(ctx context.Context, key string) error {
	if _, err := a.client.DeleteBlob(ctx, a.container, key, nil); err != nil {
		return fmt.Errorf("azure delete %q: %w", key, CleanErr(err))
	}
	return nil
}

// Copy implements after_action=move via a streamed download+upload. Azure's
// server-side copy (StartCopyFromURL) needs a SAS-signed source URL and, for
// large blobs, an async poll-until-complete loop, so a client-side round-trip is
// simpler and the only caller is the move after-action. Unlike the previous
// buffered Get+Put, this streams source→dest so a multi-GB blob is bounded to a
// small buffer instead of being held whole in memory (which would OOM the worker).
func (a *azureStore) Copy(ctx context.Context, srcKey, dstKey string) error {
	rc, ct, err := a.GetStream(ctx, srcKey)
	if err != nil {
		return err
	}
	defer rc.Close()
	if err := a.PutStream(ctx, dstKey, rc, ct); err != nil {
		return fmt.Errorf("azure copy %q->%q: %w", srcKey, dstKey, err)
	}
	return nil
}

var _ Conditional = (*azureStore)(nil)

// DeleteIf deletes the blob with If-Match on its ETag (#718); Azure answers a
// changed blob with 412 ConditionNotMet.
func (a *azureStore) DeleteIf(ctx context.Context, key, version string) error {
	if _, err := a.client.DeleteBlob(ctx, a.container, key, &azblob.DeleteBlobOptions{
		AccessConditions: azureIfMatch(version),
	}); err != nil {
		return fmt.Errorf("azure delete %q: %w", key, azureCondErr(err))
	}
	return nil
}

// CopyIf is Copy with If-Match on the source's download, so the blob that is
// copied is the one at version.
func (a *azureStore) CopyIf(ctx context.Context, srcKey, dstKey, version string) error {
	resp, err := a.client.DownloadStream(ctx, a.container, srcKey, &azblob.DownloadStreamOptions{
		AccessConditions: azureIfMatch(version),
	})
	if err != nil {
		return fmt.Errorf("azure get %q: %w", srcKey, azureCondErr(err))
	}
	defer resp.Body.Close()
	ct := ""
	if resp.ContentType != nil {
		ct = *resp.ContentType
	}
	if err := a.PutStream(ctx, dstKey, cleanBody{resp.Body}, ct); err != nil {
		return fmt.Errorf("azure copy %q->%q: %w", srcKey, dstKey, err)
	}
	return nil
}

func azureIfMatch(version string) *blob.AccessConditions {
	etag := azcore.ETag(quotedETag(version))
	return &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: &etag}}
}

// azureCondErr marks the answers to a conditional request: ConditionNotMet is
// a changed blob, BlobNotFound a missing one.
func azureCondErr(err error) error {
	err = CleanErr(err)
	if bloberror.HasCode(err, bloberror.ConditionNotMet) {
		return versionChanged(err)
	}
	return azureGetErr(err)
}

// Close is a no-op: the azblob client holds no resources requiring release.
func (s *azureStore) Close() error { return nil }
