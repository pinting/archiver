package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Get opens an object for sequential reading. The caller must close the
// returned reader. When the object is in Glacier and has not been restored,
// ErrArchived is returned.
func (c *Client) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	out, err := c.s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isInvalidObjectState(err) {
			return nil, 0, fmt.Errorf("%w: %s", ErrArchived, key)
		}
		if isNotFound(err) {
			return nil, 0, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, 0, err
	}
	var size int64
	if out.ContentLength != nil {
		size = *out.ContentLength
	}
	return out.Body, size, nil
}

// DownloadFile fetches an object into a local file using ranged, concurrent
// reads, and returns the SHA-256 of what was written.
func (c *Client) DownloadFile(ctx context.Context, key, localPath string) (string, int64, error) {
	f, err := os.Create(localPath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	downloader := manager.NewDownloader(c.s3, func(d *manager.Downloader) {
		d.PartSize = c.opts.PartSize
		d.Concurrency = c.opts.Concurrency
	})
	n, err := downloader.Download(ctx, f, &s3.GetObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isInvalidObjectState(err) {
			return "", 0, fmt.Errorf("%w: %s", ErrArchived, key)
		}
		if isNotFound(err) {
			return "", 0, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return "", 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// RestoreTier names how quickly a Glacier restore should complete.
type RestoreTier string

// Restore tiers. Deep Archive accepts Standard (around 12 hours) and Bulk
// (around 48 hours); Expedited is not available for Deep Archive.
const (
	TierStandard  RestoreTier = "Standard"
	TierBulk      RestoreTier = "Bulk"
	TierExpedited RestoreTier = "Expedited"
)

// RestoreStatus describes where an archived object is in its restore cycle.
type RestoreStatus struct {
	// NeedsRestore is true when a restore must be requested before download.
	NeedsRestore bool
	// InProgress is true when a restore has been requested and is running.
	InProgress bool
	// Ready is true when the object can be downloaded right now.
	Ready bool
	// StorageClass is the object's class.
	StorageClass string
}

// RestoreState inspects an object and reports whether it can be read.
func (c *Client) RestoreState(ctx context.Context, key string) (*RestoreStatus, error) {
	info, err := c.Head(ctx, key)
	if err != nil {
		return nil, err
	}
	st := &RestoreStatus{StorageClass: info.StorageClass}
	if !IsArchiveClass(info.StorageClass) {
		st.Ready = true
		return st, nil
	}
	switch {
	case info.Restored():
		st.Ready = true
	case info.Restore != "":
		st.InProgress = true
	default:
		st.NeedsRestore = true
	}
	return st, nil
}

// RequestRestore asks S3 to bring an archived object back for the given number
// of days. It is a no-op against MinIO, which never archives anything.
func (c *Client) RequestRestore(ctx context.Context, key string, days int32, tier RestoreTier) error {
	if tier == "" {
		tier = TierStandard
	}
	if days <= 0 {
		days = 7
	}
	_, err := c.s3.RestoreObject(ctx, &s3.RestoreObjectInput{
		Bucket: aws.String(c.opts.Bucket),
		Key:    aws.String(key),
		RestoreRequest: &types.RestoreRequest{
			Days: aws.Int32(days),
			GlacierJobParameters: &types.GlacierJobParameters{
				Tier: types.Tier(tier),
			},
		},
	})
	if err != nil {
		// A restore already in flight is not a failure.
		if isRestoreAlreadyInProgress(err) {
			log.Printf("storage: a restore of %s is already in progress", key)
			return nil
		}
		return fmt.Errorf("remote: requesting restore of %s: %w", key, err)
	}
	log.Printf("storage: restore of %s requested (%s tier, %d days)", key, tier, days)
	return nil
}

func isRestoreAlreadyInProgress(err error) bool {
	var api interface{ ErrorCode() string }
	if ok := asAPIError(err, &api); ok {
		return api.ErrorCode() == "RestoreAlreadyInProgress"
	}
	return false
}
