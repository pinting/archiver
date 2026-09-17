package remote

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// UploadResult describes a completed upload.
type UploadResult struct {
	Key string
	// StorageClass is what was actually requested; empty means the field was
	// omitted and the object landed in the bucket's default class.
	StorageClass string
	// Archived reports whether the object needs a restore before download.
	Archived bool
	Bytes    int64
	Attempts int
	ETag     string
}

// BuildPutObjectInput assembles the S3 request for a bundle upload.
//
// It is deliberately a pure function with no client attached: the whole point
// of the AWS/MinIO distinction is which fields end up on this struct, and that
// is what the tests assert on.
//
// multipart must be true when the body will be uploaded in parts. For a
// multipart upload the SDK computes per-part checksums and S3 expects a
// checksum-of-checksums, so the whole-object digest must not be sent as
// ChecksumSHA256 — it travels in user metadata instead, where it stays useful
// for verification after download.
func BuildPutObjectInput(bucket, key string, body io.Reader, size int64, policy ObjectPolicy, multipart bool) *s3.PutObjectInput {
	in := &s3.PutObjectInput{
		Bucket:   aws.String(bucket),
		Key:      aws.String(key),
		Body:     body,
		Metadata: policy.Metadata,
	}
	if size > 0 {
		in.ContentLength = aws.Int64(size)
	}
	// An empty storage class means "do not send the field at all", which is
	// what keeps MinIO from rejecting the request.
	if policy.StorageClass != "" {
		in.StorageClass = types.StorageClass(policy.StorageClass)
	}
	if policy.SendChecksum {
		in.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
		if !multipart {
			if raw, err := hex.DecodeString(policy.Metadata["sha256"]); err == nil && len(raw) == 32 {
				in.ChecksumSHA256 = aws.String(base64.StdEncoding.EncodeToString(raw))
			}
		}
	}
	return in
}

// UploadFile sends a local bundle file to object storage, retrying with
// exponential backoff.
func (c *Client) UploadFile(ctx context.Context, localPath, key, checksumHex, bundleID string) (*UploadResult, error) {
	info, err := os.Stat(localPath)
	if err != nil {
		return nil, fmt.Errorf("remote: %w", err)
	}
	size := info.Size()
	policy := c.policyFor(checksumHex, bundleID)
	multipart := size > c.opts.PartSize

	log.Printf("storage: uploading %s (%d bytes) to s3://%s/%s", localPath, size, c.opts.Bucket, key)
	if policy.StorageClass != "" {
		log.Printf("storage: requesting storage class %s", policy.StorageClass)
	}

	uploader := manager.NewUploader(c.s3, func(u *manager.Uploader) {
		u.PartSize = c.opts.PartSize
		u.Concurrency = c.opts.Concurrency
		u.LeavePartsOnError = false
	})

	var lastErr error
	for attempt := 1; attempt <= c.opts.MaxRetries; attempt++ {
		f, err := os.Open(localPath)
		if err != nil {
			return nil, fmt.Errorf("remote: %w", err)
		}
		body := &progressReader{
			r:     f,
			total: size,
			onUpdate: func(read, total int64) {
				if total > 0 {
					log.Printf("storage: upload progress %.1f%% (%d/%d bytes)", float64(read)/float64(total)*100, read, total)
				}
			},
		}
		in := BuildPutObjectInput(c.opts.Bucket, key, body, size, policy, multipart)
		// The manager sets ContentLength per part itself.
		in.ContentLength = nil

		out, uploadErr := uploader.Upload(ctx, in)
		f.Close()

		if uploadErr == nil {
			res := &UploadResult{
				Key:          key,
				StorageClass: policy.StorageClass,
				Archived:     policy.Archived(),
				Bytes:        size,
				Attempts:     attempt,
			}
			if out.ETag != nil {
				res.ETag = *out.ETag
			}
			log.Printf("storage: uploaded %s (%d bytes, attempt %d)", key, size, attempt)
			return res, nil
		}
		lastErr = uploadErr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if IsPermanent(uploadErr) {
			// Retrying a missing bucket or a rejected storage class only
			// delays the error the operator actually needs to see.
			return nil, fmt.Errorf("remote: upload of %s failed: %w", key, uploadErr)
		}
		if attempt < c.opts.MaxRetries {
			backoff := time.Duration(1<<uint(attempt-1)) * time.Second
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			log.Printf("storage: upload attempt %d/%d failed: %v; retrying in %s", attempt, c.opts.MaxRetries, uploadErr, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return nil, fmt.Errorf("remote: upload of %s failed after %d attempts: %w", key, c.opts.MaxRetries, lastErr)
}

// UploadStream sends an in-memory or piped bundle. It is used by tests and by
// callers that never stage the bundle on disk.
func (c *Client) UploadStream(ctx context.Context, key string, body io.Reader, size int64, checksumHex, bundleID string) (*UploadResult, error) {
	policy := c.policyFor(checksumHex, bundleID)
	multipart := size <= 0 || size > c.opts.PartSize

	uploader := manager.NewUploader(c.s3, func(u *manager.Uploader) {
		u.PartSize = c.opts.PartSize
		u.Concurrency = c.opts.Concurrency
	})
	in := BuildPutObjectInput(c.opts.Bucket, key, body, size, policy, multipart)
	in.ContentLength = nil

	out, err := uploader.Upload(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("remote: uploading %s: %w", key, err)
	}
	res := &UploadResult{
		Key:          key,
		StorageClass: policy.StorageClass,
		Archived:     policy.Archived(),
		Bytes:        size,
		Attempts:     1,
	}
	if out.ETag != nil {
		res.ETag = *out.ETag
	}
	return res, nil
}
