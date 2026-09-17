package bundle

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// The bundle container is an authenticated, chunked stream so that a bundle of
// any size can be produced and consumed without ever holding it in memory.
//
// Layout:
//
//	header (36 bytes, cleartext, authenticated as AAD on every frame)
//	frame*  ... each: uint32be lengthWord | ciphertext
//
// The high bit of lengthWord marks the final frame. The final frame carries an
// empty plaintext, so a truncated stream is always detected: cutting the stream
// short removes the terminator and Read returns ErrTruncated instead of EOF.
const (
	// KeySize is the AES-256 key length in bytes.
	KeySize = 32

	headerSize     = 36
	magicSize      = 8
	noncePrefixLen = 4
	nonceSize      = 12
	tagSize        = 16

	// DefaultChunkSize is the plaintext size of a single encrypted frame.
	DefaultChunkSize = 1 << 20 // 1 MiB

	maxChunkSize = 1 << 26 // 64 MiB, guards against hostile headers
	finalBit     = uint32(1) << 31
	lengthMask   = finalBit - 1
)

// Container format version written into every header.
const formatVersion = 1

// Header flag bits.
const (
	flagGzip = 1 << 0
)

var magic = [magicSize]byte{'A', 'R', 'K', 'I', 'V', 'B', 0x00, 0x01}

var (
	// ErrBadMagic is returned when the stream is not an arkiv bundle.
	ErrBadMagic = errors.New("bundle: not an arkiv bundle (bad magic)")
	// ErrTruncated is returned when the stream ends before its final frame.
	ErrTruncated = errors.New("bundle: stream truncated before final frame")
	// ErrAuth is returned when a frame fails authentication, i.e. the bundle
	// was corrupted or tampered with, or the key is wrong.
	ErrAuth = errors.New("bundle: authentication failed (wrong key or corrupted data)")
)

// header is the cleartext preamble of a bundle.
type header struct {
	version     uint8
	flags       uint8
	chunkSize   uint32
	noncePrefix [noncePrefixLen]byte
	bundleID    [16]byte
	raw         [headerSize]byte
}

func (h *header) gzip() bool { return h.flags&flagGzip != 0 }

func (h *header) encode() {
	b := h.raw[:]
	copy(b[0:magicSize], magic[:])
	b[8] = h.version
	b[9] = h.flags
	b[10], b[11] = 0, 0 // reserved
	binary.BigEndian.PutUint32(b[12:16], h.chunkSize)
	copy(b[16:16+noncePrefixLen], h.noncePrefix[:])
	copy(b[20:36], h.bundleID[:])
}

func decodeHeader(r io.Reader) (*header, error) {
	var h header
	if _, err := io.ReadFull(r, h.raw[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrBadMagic
		}
		return nil, err
	}
	b := h.raw[:]
	for i := range magic {
		if b[i] != magic[i] {
			return nil, ErrBadMagic
		}
	}
	h.version = b[8]
	if h.version != formatVersion {
		return nil, fmt.Errorf("bundle: unsupported format version %d", h.version)
	}
	h.flags = b[9]
	h.chunkSize = binary.BigEndian.Uint32(b[12:16])
	if h.chunkSize == 0 || h.chunkSize > maxChunkSize {
		return nil, fmt.Errorf("bundle: invalid chunk size %d", h.chunkSize)
	}
	copy(h.noncePrefix[:], b[16:16+noncePrefixLen])
	copy(h.bundleID[:], b[20:36])
	return &h, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("bundle: key must be %d bytes, got %d", KeySize, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// nonce derives the per-frame nonce from the header prefix and frame counter.
// Frames within a bundle therefore never reuse a nonce, and because the prefix
// is random per bundle, neither do two different bundles sharing a key.
func frameNonce(prefix [noncePrefixLen]byte, counter uint64) []byte {
	var n [nonceSize]byte
	copy(n[:noncePrefixLen], prefix[:])
	binary.BigEndian.PutUint64(n[noncePrefixLen:], counter)
	return n[:]
}

// frameAAD binds every frame to the header, its position in the stream and
// whether it terminates the stream, so frames cannot be reordered, dropped,
// duplicated or moved between bundles.
func frameAAD(hdr []byte, counter uint64, final bool) []byte {
	aad := make([]byte, 0, headerSize+9)
	aad = append(aad, hdr...)
	var c [8]byte
	binary.BigEndian.PutUint64(c[:], counter)
	aad = append(aad, c[:]...)
	if final {
		aad = append(aad, 1)
	} else {
		aad = append(aad, 0)
	}
	return aad
}

// encWriter encrypts everything written to it into chunked AEAD frames.
type encWriter struct {
	w       io.Writer
	aead    cipher.AEAD
	hdr     *header
	counter uint64
	buf     []byte
	filled  int
	closed  bool
	err     error
}

// newEncWriter writes the bundle header to w and returns a writer that
// encrypts subsequent data. Close must be called to terminate the stream.
func newEncWriter(w io.Writer, key []byte, chunkSize int, gzipFlag bool, bundleID [16]byte) (*encWriter, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if chunkSize > maxChunkSize {
		return nil, fmt.Errorf("bundle: chunk size %d exceeds maximum %d", chunkSize, maxChunkSize)
	}
	h := &header{
		version:   formatVersion,
		chunkSize: uint32(chunkSize),
		bundleID:  bundleID,
	}
	if gzipFlag {
		h.flags |= flagGzip
	}
	if _, err := rand.Read(h.noncePrefix[:]); err != nil {
		return nil, err
	}
	h.encode()
	if _, err := w.Write(h.raw[:]); err != nil {
		return nil, err
	}
	return &encWriter{w: w, aead: aead, hdr: h, buf: make([]byte, chunkSize)}, nil
}

func (e *encWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	if e.closed {
		return 0, errors.New("bundle: write after close")
	}
	written := 0
	for len(p) > 0 {
		n := copy(e.buf[e.filled:], p)
		e.filled += n
		p = p[n:]
		written += n
		if e.filled == len(e.buf) {
			if err := e.flushFrame(false); err != nil {
				e.err = err
				return written, err
			}
		}
	}
	return written, nil
}

func (e *encWriter) flushFrame(final bool) error {
	plain := e.buf[:e.filled]
	nonce := frameNonce(e.hdr.noncePrefix, e.counter)
	aad := frameAAD(e.hdr.raw[:], e.counter, final)
	ct := e.aead.Seal(nil, nonce, plain, aad)

	lengthWord := uint32(len(ct))
	if final {
		lengthWord |= finalBit
	}
	var lw [4]byte
	binary.BigEndian.PutUint32(lw[:], lengthWord)
	if _, err := e.w.Write(lw[:]); err != nil {
		return err
	}
	if _, err := e.w.Write(ct); err != nil {
		return err
	}
	e.counter++
	e.filled = 0
	return nil
}

// Close flushes any buffered plaintext and writes the terminating frame.
func (e *encWriter) Close() error {
	if e.closed {
		return e.err
	}
	e.closed = true
	if e.err != nil {
		return e.err
	}
	if e.filled > 0 {
		if err := e.flushFrame(false); err != nil {
			e.err = err
			return err
		}
	}
	// Empty, explicitly-marked final frame terminates the stream.
	if err := e.flushFrame(true); err != nil {
		e.err = err
		return err
	}
	return nil
}

// decReader is the inverse of encWriter.
type decReader struct {
	r       io.Reader
	aead    cipher.AEAD
	hdr     *header
	counter uint64
	pending []byte
	lenBuf  [4]byte
	ctBuf   []byte
	done    bool
	err     error
}

// newDecReader reads and validates the bundle header from r.
func newDecReader(r io.Reader, key []byte) (*decReader, error) {
	hdr, err := decodeHeader(r)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &decReader{
		r:     r,
		aead:  aead,
		hdr:   hdr,
		ctBuf: make([]byte, int(hdr.chunkSize)+tagSize),
	}, nil
}

func (d *decReader) Read(p []byte) (int, error) {
	for len(d.pending) == 0 {
		if d.err != nil {
			return 0, d.err
		}
		if d.done {
			return 0, io.EOF
		}
		if err := d.nextFrame(); err != nil {
			d.err = err
			return 0, err
		}
	}
	n := copy(p, d.pending)
	d.pending = d.pending[n:]
	return n, nil
}

func (d *decReader) nextFrame() error {
	if _, err := io.ReadFull(d.r, d.lenBuf[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrTruncated
		}
		return err
	}
	word := binary.BigEndian.Uint32(d.lenBuf[:])
	final := word&finalBit != 0
	ctLen := int(word & lengthMask)
	if ctLen < tagSize || ctLen > len(d.ctBuf) {
		return fmt.Errorf("bundle: invalid frame length %d", ctLen)
	}
	ct := d.ctBuf[:ctLen]
	if _, err := io.ReadFull(d.r, ct); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrTruncated
		}
		return err
	}
	nonce := frameNonce(d.hdr.noncePrefix, d.counter)
	aad := frameAAD(d.hdr.raw[:], d.counter, final)
	plain, err := d.aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return ErrAuth
	}
	d.counter++
	d.pending = plain
	if final {
		d.done = true
	}
	return nil
}

// NewKey returns a fresh random AES-256 key.
func NewKey() ([]byte, error) {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}
