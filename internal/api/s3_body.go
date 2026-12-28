package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
)

const s3ControlLimit = 1 << 20

type s3Checksum struct {
	header string
	hash   hash.Hash
	want   []byte
}

func s3NewChecksum(algorithm string) hash.Hash {
	switch algorithm {
	case "MD5":
		return md5.New()
	case "CRC32":
		return crc32.NewIEEE()
	case "CRC32C":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "CRC64NVME":
		return crc64.New(crc64.MakeTable(0x9a6c9329ac4bc9b5))
	case "SHA1":
		return sha1.New()
	case "SHA256":
		return sha256.New()
	}
	return nil
}

// s3ChecksumOption reports whether an x-amz-checksum-* header configures
// checksums. The others hold a digest.
func s3ChecksumOption(suffix string) bool {
	return suffix == "type" || suffix == "mode" || suffix == "algorithm"
}

// s3RequestedChecksum returns the algorithm of the additional checksum that the
// client asks for, if any. MD5 is not one of them: ETags cover it.
func s3RequestedChecksum(h http.Header) (string, error) {
	algorithm := h.Get("X-Amz-Checksum-Algorithm")
	if algorithm != "" && (algorithm == "MD5" || s3NewChecksum(algorithm) == nil) {
		return "", s3Invalid
	}
	return algorithm, nil
}

func s3Checksums(h http.Header) ([]s3Checksum, error) {
	var sums []s3Checksum
	for name, values := range h {
		algorithm := ""
		lower := strings.ToLower(name)
		if lower == "content-md5" {
			algorithm = "MD5"
		} else if suffix, ok := strings.CutPrefix(lower, "x-amz-checksum-"); ok {
			if s3ChecksumOption(suffix) {
				continue
			}
			algorithm = strings.ToUpper(suffix)
		} else {
			continue
		}
		digest := s3NewChecksum(algorithm)
		if digest == nil || len(values) != 1 {
			return nil, s3Invalid
		}
		want, err := base64.StdEncoding.Strict().DecodeString(values[0])
		if err != nil || len(want) != digest.Size() {
			return nil, s3Invalid
		}
		sums = append(sums, s3Checksum{name, digest, want})
	}
	return sums, nil
}

func s3VerifyChecksums(sums []s3Checksum) error {
	for _, sum := range sums {
		if sum.want != nil && !hmac.Equal(sum.hash.Sum(nil), sum.want) {
			return s3BadDigest
		}
	}
	return nil
}

func s3VerifiedEmpty(r *http.Request, body *s3auth.Body) error {
	if err := s3EmptyBody(body); err != nil {
		return err
	}
	sums, err := s3Checksums(r.Header)
	if err != nil {
		return err
	}
	return s3VerifyChecksums(sums)
}

func s3ReadControl(body *s3auth.Body, headers http.Header) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, s3ControlLimit+1))
	if err != nil {
		return nil, bodyReadError(err)
	}
	if len(payload) > s3ControlLimit {
		return nil, s3TooLarge
	}
	if err := body.Finish(); err != nil {
		return nil, err
	}
	sums, err := s3Checksums(headers)
	if err != nil {
		return nil, err
	}
	for _, sum := range sums {
		_, _ = sum.hash.Write(payload)
	}
	return payload, s3VerifyChecksums(sums)
}

type s3StagedPart struct {
	*stagedUpload
	md5       [md5.Size]byte
	date      string
	checksums map[string]string
}

func (s *server) s3Stage(r *http.Request, owner int64, body *s3auth.Body, limit int64, algorithm string, progress func()) (s3StagedPart, error) {
	var part s3StagedPart
	if r.ContentLength > limit {
		return part, s3TooLarge
	}
	sums, err := s3RequestChecksums(r, algorithm)
	if err != nil {
		return part, err
	}
	md := md5.New()
	defer func() { s.recordBandwidth(r.Context(), owner, body.BytesRead(), 0) }()
	f, err := s.spool.stage(r.Context(), s3Tee(body, md, sums), limit, false, progress)
	if err != nil {
		return part, err
	}
	if err := body.Finish(); err != nil {
		f.release()
		return part, err
	}
	if err := s3VerifyChecksums(sums); err != nil {
		f.release()
		return part, err
	}
	part.stagedUpload = f
	copy(part.md5[:], md.Sum(nil))
	part.date = s3Time(time.Now())
	part.checksums = s3ResponseChecksums(sums)
	return part, nil
}

// s3RequestChecksums returns the request's checksums to verify, plus those to
// compute: the one the request asks for and the one for algorithm, when set.
func s3RequestChecksums(r *http.Request, algorithm string) ([]s3Checksum, error) {
	sums, err := s3Checksums(r.Header)
	if err != nil {
		return nil, err
	}
	declared := r.Header.Get("X-Amz-Sdk-Checksum-Algorithm")
	if declared != "" && !slices.ContainsFunc(sums, func(sum s3Checksum) bool {
		return sum.header == s3ChecksumHeader(declared)
	}) {
		return nil, s3Invalid
	}
	requested, err := s3RequestedChecksum(r.Header)
	if err != nil {
		return nil, err
	}
	for _, algorithm := range []string{algorithm, requested} {
		if algorithm == "" {
			continue
		}
		name := s3ChecksumHeader(algorithm)
		if !slices.ContainsFunc(sums, func(sum s3Checksum) bool { return sum.header == name }) {
			sums = append(sums, s3Checksum{header: name, hash: s3NewChecksum(algorithm)})
		}
	}
	return sums, nil
}

func s3Tee(body io.Reader, md hash.Hash, sums []s3Checksum) io.Reader {
	writers := []io.Writer{md}
	for _, sum := range sums {
		writers = append(writers, sum.hash)
	}
	return io.TeeReader(body, io.MultiWriter(writers...))
}

func s3ResponseChecksums(sums []s3Checksum) map[string]string {
	var out map[string]string
	for _, sum := range sums {
		if strings.HasPrefix(strings.ToLower(sum.header), "x-amz-checksum-") {
			if out == nil {
				out = make(map[string]string, len(sums))
			}
			out[sum.header] = base64.StdEncoding.EncodeToString(sum.hash.Sum(nil))
		}
	}
	return out
}

// s3StreamPut uploads a known-length PUT body without staging it. Pieces
// stream to Telegram as the body arrives, but no part is posted until the body
// reached a verified EOF: the signed payload SHA-256, Content-MD5 and any
// x-amz-checksum-* all match. A bad digest therefore leaves only unposted
// pieces, which Telegram discards, and the upload is cancelled.
func (d protocolDrive) s3StreamPut(r *http.Request, body *s3auth.Body, req uploadRequest, progress func()) (string, map[string]string, error) {
	if r.ContentLength > maxUploadSize {
		return "", nil, s3TooLarge
	}
	sums, err := s3RequestChecksums(r, "")
	if err != nil {
		return "", nil, err
	}
	md := md5.New()
	defer func() { d.s.recordBandwidth(r.Context(), d.owner, body.BytesRead(), 0) }()
	req.size = r.ContentLength
	var etag string
	req.verify = func() (string, error) {
		// io.ReadFull drops an error returned with the final bytes, such as a
		// payload digest mismatch. Read to EOF explicitly and certify it.
		var extra [1]byte
		if n, err := body.Read(extra[:]); n != 0 || err != io.EOF {
			if err == nil || err == io.EOF {
				return "", io.ErrUnexpectedEOF
			}
			return "", bodyReadError(err)
		}
		if err := body.Finish(); err != nil {
			return "", err
		}
		if err := s3VerifyChecksums(sums); err != nil {
			return "", err
		}
		etag = hex.EncodeToString(md.Sum(nil))
		return etag, nil
	}
	if _, err := d.put(r.Context(), req, s3Tee(body, md, sums), progress); err != nil {
		return "", nil, err
	}
	return etag, s3ResponseChecksums(sums), nil
}

func s3DecodeXML(payload []byte, target any) error {
	decoder := xml.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(target); err != nil {
		return s3Invalid
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return s3Invalid
		}
		if space, ok := token.(xml.CharData); !ok || len(bytes.TrimSpace(space)) != 0 {
			return s3Invalid
		}
	}
}

func s3ChecksumHeader(algorithm string) string {
	return http.CanonicalHeaderKey("x-amz-checksum-" + algorithm)
}
