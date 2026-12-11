package s3auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
)

var (
	ErrBodyTooLarge   = errors.New("S3 request body exceeds limit")
	ErrPayloadDigest  = errors.New("S3 request payload SHA-256 mismatch")
	ErrBodyIncomplete = errors.New("S3 request body has not reached verified EOF")
)

// Body streams request bytes with a size limit and checks the signed SHA-256
// digest at EOF when present. Use it from one goroutine. It can return bytes
// before the digest has been verified, so write them to staging only.
type Body struct {
	source   io.ReadCloser
	expected int64
	limit    int64
	read     int64
	digest   []byte
	hash     hash.Hash
	terminal error
}

func newBody(source io.ReadCloser, length, limit int64, digest []byte) (*Body, error) {
	if length > limit {
		return nil, ErrBodyTooLarge
	}
	if source == nil {
		source = http.NoBody
	}
	b := &Body{source: source, expected: length, limit: limit, digest: digest}
	if digest != nil {
		b.hash = sha256.New()
	}
	return b, nil
}

// Read never returns bytes beyond the configured limit or declared length.
// It reads once more at the boundary to distinguish EOF from excess data.
func (b *Body) Read(p []byte) (int, error) {
	if b.terminal != nil {
		return 0, b.terminal
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := b.limit
	if b.expected >= 0 {
		end = min(end, b.expected)
	}
	remaining := end - b.read
	if remaining == 0 {
		var extra [1]byte
		n, err := b.source.Read(extra[:])
		b.read += int64(n)
		if n != 0 {
			if end == b.limit {
				err = ErrBodyTooLarge
			} else {
				err = io.ErrUnexpectedEOF
			}
		}
		return 0, b.record(err)
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.source.Read(p)
	b.read += int64(n)
	if b.hash != nil {
		_, _ = b.hash.Write(p[:n])
	}
	return n, b.record(err)
}

func (b *Body) record(err error) error {
	if err == io.EOF {
		switch {
		case b.expected >= 0 && b.read != b.expected:
			err = io.ErrUnexpectedEOF
		case b.hash != nil && !hmac.Equal(b.hash.Sum(nil), b.digest):
			err = ErrPayloadDigest
		}
	}
	b.terminal = err
	return err
}

// BytesRead returns how many bytes have been consumed from the source,
// including the extra byte when rejecting a body that exceeds its limit.
func (b *Body) BytesRead() int64 { return b.read }

// Finish succeeds only after Read has observed EOF and all applicable
// validations succeeded. It never consumes data. After copying exactly N
// bytes, make another nonempty Read and require EOF before calling Finish.
func (b *Body) Finish() error {
	switch b.terminal {
	case nil:
		return ErrBodyIncomplete
	case io.EOF:
		return nil
	default:
		return b.terminal
	}
}

// Close releases the source without certifying a body that was not read to EOF.
func (b *Body) Close() error {
	if b.terminal == nil {
		b.terminal = ErrBodyIncomplete
	}
	return b.source.Close()
}
