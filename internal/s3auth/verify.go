// Package s3auth verifies S3 SigV4 requests made with long-lived credentials.
package s3auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

const (
	algorithm       = "AWS4-HMAC-SHA256"
	timestampFormat = "20060102T150405Z"
	maxClockSkew    = 15 * time.Minute
	maxPresignAge   = 7 * 24 * time.Hour
	maxMetadata     = 64 << 10
	unsignedPayload = "UNSIGNED-PAYLOAD"
)

var (
	ErrInvalidConfig  = errors.New("S3 authentication verifier requires a region, lookup and positive body limit")
	ErrInvalidRequest = errors.New("invalid S3 authentication")
)

// Credential pairs a SigV4 signing secret with an application principal.
type Credential struct {
	Secret    string
	Principal string
}

// Verifier authenticates requests in Region for the s3 service. Configure it
// once before concurrent use. Lookup must be safe for concurrent requests.
type Verifier struct {
	Lookup       func(ctx context.Context, keyID string) (Credential, bool)
	Region       string
	MaxBodyBytes int64

	// AllowUnsignedPayload permits a body whose bytes are outside the signature.
	// Enable it only when endpoint policy permits unsigned request content.
	AllowUnsignedPayload bool

	// Now overrides the clock. The default is time.Now.
	Now func() time.Time
}

// Result contains the authenticated principal and the body to read and close.
type Result struct {
	Principal string
	Body      *Body
}

// Verify authenticates request metadata without reading r.Body. Call it on
// the incoming request before rewriting the path, host, query, or headers.
// Read only from Result.Body and call its Finish method before publishing
// staged bytes or applying side effects. Endpoint authorization, TLS, and
// request read deadlines belong to the caller. The handler must ignore HTTP
// trailers and decide which optional HTTP headers can affect its operations.
//
// Header signatures expire after 15 minutes. Presigned requests have a
// signed lifetime of 1 second to 7 days. Both allow 15 minutes of future skew.
//
// SHA-256 and UNSIGNED-PAYLOAD modes are supported. Other S3 object checksums
// are the endpoint's responsibility. Session tokens, SigV4a, POST policies,
// AWS chunk framing, AWS trailers, repeated query parameters, and repeated
// signed headers are outside this API.
func (v Verifier) Verify(r *http.Request) (Result, error) {
	if v.Lookup == nil || v.Region == "" || v.MaxBodyBytes <= 0 {
		return Result{}, ErrInvalidConfig
	}
	headers, path, query, err := requestMetadata(r)
	if err != nil {
		return Result{}, err
	}
	auth, err := parseAuthorization(headers, query)
	if err != nil {
		return Result{}, err
	}
	keyID, scope, signature, ok := v.validateScope(auth)
	if !ok {
		return Result{}, invalid("invalid credential scope, timestamp or signature encoding")
	}
	canonicalHeaders, err := signedHeaderBlock(r, headers, auth)
	if err != nil {
		return Result{}, err
	}

	payload := unsignedPayload
	if values, present := headers["x-amz-content-sha256"]; present {
		if len(values) != 1 || values[0] == "" {
			return Result{}, invalid("invalid payload declaration")
		}
		payload = values[0]
	} else if !auth.presigned {
		return Result{}, invalid("missing payload declaration")
	}
	var digest []byte
	if payload == unsignedPayload {
		if !v.AllowUnsignedPayload && r.Body != nil && r.Body != http.NoBody {
			return Result{}, invalid("unsigned request body disabled")
		}
	} else {
		digest, ok = decodeSHA256(payload)
		if !ok {
			return Result{}, invalid("unsupported payload declaration")
		}
	}

	credential, found := v.Lookup(r.Context(), keyID)
	if !found || credential.Secret == "" || credential.Principal == "" {
		return Result{}, invalid("signature mismatch")
	}
	canonical := strings.Join([]string{
		r.Method, path, canonicalQuery(query, auth.presigned), canonicalHeaders, auth.signedHeaders, payload,
	}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := algorithm + "\n" + auth.timestamp + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	key := sha256HMAC([]byte("AWS4"+credential.Secret), auth.timestamp[:8])
	for _, step := range []string{v.Region, "s3", "aws4_request"} {
		key = sha256HMAC(key, step)
	}
	if !hmac.Equal(sha256HMAC(key, toSign), signature) {
		return Result{}, invalid("signature mismatch")
	}

	body, err := newBody(r.Body, r.ContentLength, v.MaxBodyBytes, digest)
	if err != nil {
		return Result{}, err
	}
	return Result{Principal: credential.Principal, Body: body}, nil
}

type authorization struct {
	credential, timestamp, signedHeaders, signature string
	presigned                                       bool
	expires                                         time.Duration
}

func parseAuthorization(headers map[string][]string, query url.Values) (authorization, error) {
	var auth authorization
	for name := range query {
		switch strings.ToLower(name) {
		case "x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-expires",
			"x-amz-signedheaders", "x-amz-signature":
			auth.presigned = true
		}
	}
	if auth.presigned {
		if _, mixed := headers["authorization"]; mixed {
			return auth, invalid("mixed authentication")
		}
		seconds, err := strconv.ParseUint(query.Get("X-Amz-Expires"), 10, 32)
		if query.Get("X-Amz-Algorithm") != algorithm || err != nil ||
			seconds == 0 || seconds > uint64(maxPresignAge/time.Second) {
			return auth, invalid("invalid presign algorithm or expiry")
		}
		auth.credential = query.Get("X-Amz-Credential")
		auth.timestamp = query.Get("X-Amz-Date")
		auth.signedHeaders = query.Get("X-Amz-SignedHeaders")
		auth.signature = query.Get("X-Amz-Signature")
		auth.expires = time.Duration(seconds) * time.Second
		return auth, nil
	}

	values := headers["authorization"]
	if len(values) != 1 {
		return auth, invalid("expected one Authorization header")
	}
	fields, ok := strings.CutPrefix(values[0], algorithm+" ")
	if !ok {
		return auth, invalid("unsupported authorization algorithm")
	}
	fieldsByName := make(map[string]string, 3)
	for field := range strings.SplitSeq(fields, ",") {
		name, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || value == "" || fieldsByName[name] != "" || len(fieldsByName) == 3 {
			return auth, invalid("invalid Authorization fields")
		}
		fieldsByName[name] = value
	}
	auth.credential = fieldsByName["Credential"]
	auth.signedHeaders = fieldsByName["SignedHeaders"]
	auth.signature = fieldsByName["Signature"]
	dates := headers["x-amz-date"]
	if len(dates) != 1 {
		return auth, invalid("expected one X-Amz-Date header")
	}
	auth.timestamp = dates[0]
	auth.expires = maxClockSkew
	return auth, nil
}

func (v Verifier) validateScope(auth authorization) (keyID, scope string, signature []byte, ok bool) {
	stamp, err := time.Parse(timestampFormat, auth.timestamp)
	if err != nil || stamp.Format(timestampFormat) != auth.timestamp {
		return "", "", nil, false
	}
	keyID, scope, ok = strings.Cut(auth.credential, "/")
	if !ok || keyID == "" || scope != auth.timestamp[:8]+"/"+v.Region+"/s3/aws4_request" {
		return "", "", nil, false
	}
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	if stamp.After(now.Add(maxClockSkew)) || !now.Before(stamp.Add(auth.expires)) {
		return "", "", nil, false
	}
	signature, ok = decodeSHA256(auth.signature)
	return keyID, scope, signature, ok
}

func decodeSHA256(value string) ([]byte, bool) {
	if len(value) != 2*sha256.Size || strings.ToLower(value) != value {
		return nil, false
	}
	decoded, err := hex.DecodeString(value)
	return decoded, err == nil
}

func sha256HMAC(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

func invalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, reason)
}

func supportedHeader(name string) bool {
	switch name {
	case "x-amz-security-token", "x-amz-region-set", "x-amz-trailer", "x-amz-decoded-content-length":
		return false
	}
	return true
}

func requestMetadata(r *http.Request) (map[string][]string, string, url.Values, error) {
	if r == nil || r.URL == nil || r.URL.Opaque != "" || r.Host == "" {
		return nil, "", nil, invalid("invalid request target")
	}
	size := len(r.Method) + len(r.Host) + len(r.URL.Path) + len(r.URL.RawPath) + len(r.URL.RawQuery)
	if size > maxMetadata || !httpguts.ValidHeaderFieldName(r.Method) || !httpguts.ValidHostHeader(r.Host) {
		return nil, "", nil, invalid("invalid or oversized request target")
	}
	headers := make(map[string][]string)
	for name, values := range r.Header {
		size += len(name) + 2
		if size > maxMetadata || !httpguts.ValidHeaderFieldName(name) {
			return nil, "", nil, invalid("invalid or oversized request headers")
		}
		name = strings.ToLower(name)
		if !supportedHeader(name) || name == "host" {
			return nil, "", nil, invalid("unsupported request header")
		}
		if _, duplicate := headers[name]; duplicate {
			return nil, "", nil, invalid("ambiguous request headers")
		}
		for _, value := range values {
			size += len(value) + 2
			if size > maxMetadata || !httpguts.ValidHeaderFieldValue(value) {
				return nil, "", nil, invalid("invalid or oversized request headers")
			}
		}
		headers[name] = values
	}
	for _, value := range headers["content-encoding"] {
		for encoding := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(encoding), "aws-chunked") {
				return nil, "", nil, invalid("unsupported AWS chunk encoding")
			}
		}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, "", nil, invalid("malformed query string")
	}
	for key, values := range query {
		name := strings.ToLower(key)
		if len(values) != 1 || !supportedHeader(name) || name == "x-amz-content-sha256" {
			return nil, "", nil, invalid("unsupported or repeated query parameter")
		}
		if _, inHeader := headers[name]; inHeader && strings.HasPrefix(name, "x-amz-") {
			return nil, "", nil, invalid("conflicting header and query parameter")
		}
		// Reserve the authentication fields case-insensitively, while requiring
		// their exact SigV4 spelling on the wire.
		switch name {
		case "x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-expires",
			"x-amz-signedheaders", "x-amz-signature":
			if key != presignParameterName(name) {
				return nil, "", nil, invalid("noncanonical authentication parameter name")
			}
		}
	}
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	if path[0] != '/' {
		return nil, "", nil, invalid("non-absolute request path")
	}
	return headers, path, query, nil
}
