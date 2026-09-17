// Package remote uploads and retrieves bundles from S3-compatible storage.
package remote

import (
	"fmt"
	"strings"

	"arkiv/internal/config"
)

// DeepArchiveClass is the Glacier Deep Archive storage class: the cheapest and
// slowest tier Amazon offers, and the one arkiv targets by default.
const DeepArchiveClass = "DEEP_ARCHIVE"

// archiveClasses are the storage classes that put an object out of immediate
// reach, so a download has to be preceded by a restore request.
var archiveClasses = map[string]bool{
	"DEEP_ARCHIVE": true,
	"GLACIER":      true,
	"GLACIER_IR":   false, // instant retrieval: readable straight away
	"OUTPOSTS":     false,
}

// IsArchiveClass reports whether objects in this class must be restored before
// they can be read.
func IsArchiveClass(class string) bool {
	return archiveClasses[strings.ToUpper(strings.TrimSpace(class))]
}

// ObjectPolicy is the set of provider-dependent decisions for a single upload.
// It is computed separately from any AWS call so the rules can be tested on
// their own.
type ObjectPolicy struct {
	// StorageClass is sent with the request. Empty means the field is omitted
	// entirely, which is what MinIO requires: it rejects Glacier classes.
	StorageClass string
	// SendChecksum controls whether the AWS SHA-256 checksum headers are
	// attached. MinIO does not implement them compatibly, so they are omitted
	// there and the checksum travels as plain metadata instead.
	SendChecksum bool
	// Metadata is attached to the object in both cases.
	Metadata map[string]string
	// Warnings must be printed to the operator. They are raised whenever the
	// deep-archive flags end up not being applied.
	Warnings []string
}

// Archived reports whether an object written under this policy will need a
// restore before it can be downloaded.
func (p ObjectPolicy) Archived() bool { return IsArchiveClass(p.StorageClass) }

// PolicyInput is what BuildObjectPolicy needs to decide.
type PolicyInput struct {
	Provider config.Provider
	// DeepArchive is the operator's request for Glacier Deep Archive.
	DeepArchive bool
	// StorageClass overrides the class used when DeepArchive is set.
	StorageClass string
	// ChecksumHex is the SHA-256 of the bundle, hex encoded.
	ChecksumHex string
	// BundleID identifies the bundle in object metadata.
	BundleID string
	// Extra metadata merged into the object's user metadata.
	Extra map[string]string
}

// BuildObjectPolicy decides which storage class and checksum fields to send.
//
// The rules are:
//
//   - Against Amazon S3 the deep-archive storage class and the AWS checksum
//     headers are always included when deep archive is requested.
//   - Against MinIO they are always omitted, because a local MinIO rejects the
//     Glacier storage classes outright and does not implement the AWS checksum
//     headers compatibly.
//   - Whenever the deep-archive flags are not applied — for either reason — a
//     warning is raised so the operator knows the object did not land in cold
//     storage.
func BuildObjectPolicy(in PolicyInput) ObjectPolicy {
	class := strings.ToUpper(strings.TrimSpace(in.StorageClass))
	if class == "" {
		class = DeepArchiveClass
	}

	p := ObjectPolicy{
		Metadata: map[string]string{
			"sha256": in.ChecksumHex,
			"format": "arkiv-1",
		},
	}
	if in.BundleID != "" {
		p.Metadata["bundle-id"] = in.BundleID
	}
	for k, v := range in.Extra {
		p.Metadata[k] = v
	}

	switch in.Provider {
	case config.ProviderMinIO:
		// Nothing Glacier-shaped may be sent: MinIO returns an error for these
		// fields rather than ignoring them.
		p.StorageClass = ""
		p.SendChecksum = false
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"target is MinIO: the %s storage class and the AWS SHA-256 checksum headers are NOT being sent. "+
				"This object is stored on ordinary local storage, not in cold archival storage.", class))

	default: // config.ProviderAWS
		p.SendChecksum = true
		if in.DeepArchive {
			p.StorageClass = class
			if !IsArchiveClass(class) {
				p.Warnings = append(p.Warnings, fmt.Sprintf(
					"storage class %q is not an archival class: objects will cost standard storage rates.", class))
			}
		} else {
			// The operator turned deep archive off against real AWS.
			p.StorageClass = ""
			p.Warnings = append(p.Warnings, fmt.Sprintf(
				"deep archive is disabled for this AWS target: the %s storage class is NOT being applied "+
					"and objects will be stored at STANDARD rates.", class))
		}
	}
	return p
}
