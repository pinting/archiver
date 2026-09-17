package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"arkiv/internal/config"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ErrArchived is returned when an object cannot be read because it is sitting
// in Glacier and has not been restored yet.
var ErrArchived = errors.New("remote: object is in archival storage and must be restored first")

// ErrNotFound is returned when an object or bucket does not exist.
var ErrNotFound = errors.New("remote: object not found")

// Options configures a Client.
type Options struct {
	Provider config.Provider
	Endpoint string
	Bucket   string
	Region   string
	Prefix   string

	DeepArchive  bool
	StorageClass string

	ForcePathStyle bool
	PartSize       int64
	Concurrency    int
	MaxRetries     int

	// AccessKey and SecretKey override the ambient credential chain. Leaving
	// them empty uses the standard AWS environment and profile resolution.
	AccessKey string
	SecretKey string

	// Warn receives operator-facing warnings. Defaults to log.Printf.
	Warn func(format string, args ...any)
}

func (o *Options) applyDefaults() {
	if o.Region == "" {
		o.Region = "us-east-1"
	}
	if o.PartSize <= 0 {
		o.PartSize = 64 << 20
	}
	if o.Concurrency <= 0 {
		o.Concurrency = 8
	}
	if o.MaxRetries <= 0 {
		o.MaxRetries = 5
	}
	if o.StorageClass == "" {
		o.StorageClass = DeepArchiveClass
	}
	if o.Provider == "" {
		if o.Endpoint != "" {
			o.Provider = config.ProviderMinIO
		} else {
			o.Provider = config.ProviderAWS
		}
	}
	if o.Provider == config.ProviderMinIO {
		o.ForcePathStyle = true
	}
	if o.Warn == nil {
		o.Warn = func(format string, args ...any) {
			log.Printf("WARNING: "+format, args...)
		}
	}
}

// Client talks to one bucket on one S3-compatible endpoint.
type Client struct {
	s3   *s3.Client
	opts Options
	// warnedPolicy makes sure the provider-level warning is printed once per
	// run rather than once per object.
	warnedPolicy bool
}

// FromConfig builds upload options from the application configuration.
func FromConfig(c *config.Config) Options {
	return Options{
		Provider:       c.Storage.Provider,
		Endpoint:       c.Storage.Endpoint,
		Bucket:         c.Storage.Bucket,
		Region:         c.Storage.Region,
		Prefix:         c.Storage.Prefix,
		DeepArchive:    c.Storage.DeepArchive,
		StorageClass:   c.Storage.StorageClass,
		ForcePathStyle: c.Storage.ForcePathStyle,
		PartSize:       c.Storage.PartSize.Int64(),
		Concurrency:    c.Storage.Concurrency,
		MaxRetries:     c.Storage.MaxRetries,
	}
}

// New builds a client for the given options.
func New(ctx context.Context, opts Options) (*Client, error) {
	opts.applyDefaults()
	if opts.Bucket == "" {
		return nil, errors.New("remote: no bucket configured")
	}

	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(opts.Region),
	}
	if opts.AccessKey != "" && opts.SecretKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(opts.AccessKey, opts.SecretKey, ""),
		))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("remote: loading AWS config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
		}
		o.UsePathStyle = opts.ForcePathStyle
	})

	c := &Client{s3: client, opts: opts}
	if opts.Provider == config.ProviderMinIO {
		log.Printf("storage: MinIO endpoint %s, bucket %s", opts.Endpoint, opts.Bucket)
	} else {
		log.Printf("storage: AWS S3 region %s, bucket %s", opts.Region, opts.Bucket)
	}
	return c, nil
}

// Options exposes the resolved options.
func (c *Client) Options() Options { return c.opts }

// S3 exposes the underlying SDK client.
func (c *Client) S3() *s3.Client { return c.s3 }

// Key turns a bundle file name into a full object key.
func (c *Client) Key(name string) string {
	prefix := c.opts.Prefix
	if prefix == "" {
		return name
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix + name
}

// policyFor computes the storage policy for an object and prints any warnings.
func (c *Client) policyFor(checksumHex, bundleID string) ObjectPolicy {
	p := BuildObjectPolicy(PolicyInput{
		Provider:     c.opts.Provider,
		DeepArchive:  c.opts.DeepArchive,
		StorageClass: c.opts.StorageClass,
		ChecksumHex:  checksumHex,
		BundleID:     bundleID,
	})
	if len(p.Warnings) > 0 && !c.warnedPolicy {
		for _, w := range p.Warnings {
			c.opts.Warn("%s", w)
		}
		c.warnedPolicy = true
	}
	return p
}

// EnsureBucket creates the bucket when it is missing. It is mainly useful
// against a local MinIO; on AWS the bucket is normally provisioned already.
func (c *Client) EnsureBucket(ctx context.Context) error {
	_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(c.opts.Bucket)})
	if err == nil {
		return nil
	}
	if !isNotFound(err) {
		return fmt.Errorf("remote: checking bucket %s: %w", c.opts.Bucket, err)
	}
	input := &s3.CreateBucketInput{Bucket: aws.String(c.opts.Bucket)}
	// us-east-1 must not carry a location constraint.
	if c.opts.Region != "" && c.opts.Region != "us-east-1" {
		input.CreateBucketConfiguration = &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(c.opts.Region),
		}
	}
	if _, err := c.s3.CreateBucket(ctx, input); err != nil {
		var exists *types.BucketAlreadyOwnedByYou
		if errors.As(err, &exists) {
			return nil
		}
		return fmt.Errorf("remote: creating bucket %s: %w", c.opts.Bucket, err)
	}
	log.Printf("storage: created bucket %s", c.opts.Bucket)
	return nil
}

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key          string
	Size         int64
	StorageClass string
	// Restore is the raw x-amz-restore header, present while a Glacier object
	// is being or has been restored.
	Restore  string
	Metadata map[string]string
	Modified time.Time
}

// Restored reports whether an archived object is currently downloadable.
func (o ObjectInfo) Restored() bool {
	return strings.Contains(o.Restore, `ongoing-request="false"`)
}

// Archived reports whether the object needs a restore before it can be read.
func (o ObjectInfo) Archived() bool {
	return IsArchiveClass(o.StorageClass) && !o.Restored()
}

// Head fetches metadata about a single object.
func (c *Client) Head(ctx context.Context, key string) (*ObjectInfo, error) {
	out, err := c.s3.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, err
	}
	info := &ObjectInfo{
		Key:          key,
		StorageClass: string(out.StorageClass),
		Metadata:     out.Metadata,
	}
	if out.ContentLength != nil {
		info.Size = *out.ContentLength
	}
	if out.Restore != nil {
		info.Restore = *out.Restore
	}
	if out.LastModified != nil {
		info.Modified = *out.LastModified
	}
	// S3 reports STANDARD objects with an empty storage class.
	if info.StorageClass == "" {
		info.StorageClass = "STANDARD"
	}
	return info, nil
}

// List enumerates objects under a prefix.
func (c *Client) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	var out []ObjectInfo
	p := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.opts.Bucket),
		Prefix: aws.String(prefix),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			info := ObjectInfo{
				Key:          aws.ToString(o.Key),
				StorageClass: string(o.StorageClass),
			}
			if o.Size != nil {
				info.Size = *o.Size
			}
			if o.LastModified != nil {
				info.Modified = *o.LastModified
			}
			out = append(out, info)
		}
	}
	return out, nil
}

// isNotFound recognises the several shapes S3 uses for "it is not there".
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var nsb *types.NoSuchBucket
	if errors.As(err, &nsb) {
		return true
	}
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "NotFound", "NoSuchKey", "NoSuchBucket", "404":
			return true
		}
	}
	var respErr interface{ HTTPStatusCode() int }
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	return false
}

// permanentErrorCodes are failures that will not fix themselves: retrying an
// upload against them only wastes time and hides the real problem.
var permanentErrorCodes = map[string]bool{
	"NoSuchBucket":                 true,
	"InvalidStorageClass":          true,
	"AccessDenied":                 true,
	"InvalidAccessKeyId":           true,
	"SignatureDoesNotMatch":        true,
	"InvalidBucketName":            true,
	"MethodNotAllowed":             true,
	"AuthorizationHeaderMalformed": true,
}

// IsPermanent reports whether an error is worth retrying.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		return permanentErrorCodes[api.ErrorCode()]
	}
	return false
}

// CheckBucket confirms the bucket exists and is reachable with the configured
// credentials.
func (c *Client) CheckBucket(ctx context.Context) error {
	_, err := c.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(c.opts.Bucket)})
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return fmt.Errorf("%w: bucket %s", ErrNotFound, c.opts.Bucket)
	}
	return fmt.Errorf("remote: cannot reach bucket %s: %w", c.opts.Bucket, err)
}

// isInvalidObjectState recognises an attempt to read an un-restored Glacier
// object.
func isInvalidObjectState(err error) bool {
	if err == nil {
		return false
	}
	var ios *types.InvalidObjectState
	if errors.As(err, &ios) {
		return true
	}
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "InvalidObjectState" {
		return true
	}
	return false
}

// progressReader reports how much of a stream has been consumed.
type progressReader struct {
	r        io.Reader
	total    int64
	read     int64
	last     time.Time
	onUpdate func(read, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	if p.onUpdate != nil && (time.Since(p.last) > time.Second || errors.Is(err, io.EOF)) {
		p.last = time.Now()
		p.onUpdate(p.read, p.total)
	}
	return n, err
}
