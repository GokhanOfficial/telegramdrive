package s3auth_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
)

// Public AWS S3 single-chunk and query-auth example credentials and vectors.
const (
	fixtureKey       = "AKIAIOSFODNN7EXAMPLE"
	fixtureSecret    = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	fixtureTimestamp = "20130524T000000Z"
	fixtureScope     = "20130524/us-east-1/s3/aws4_request"
	fixtureHost      = "https://examplebucket.s3.amazonaws.com"
	fixturePayload   = "Welcome to Amazon S3."
)

var fixtureTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

func fixtureVerifier() s3auth.Verifier {
	return s3auth.Verifier{
		Region:       "us-east-1",
		MaxBodyBytes: 1024,
		Now:          func() time.Time { return fixtureTime },
		Lookup: func(_ context.Context, keyID string) (s3auth.Credential, bool) {
			return s3auth.Credential{Secret: fixtureSecret, Principal: "example-owner"}, keyID == fixtureKey
		},
	}
}

func signedPUT(payload string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, fixtureHost+"/test%24file.text", strings.NewReader(payload))
	r.Header.Set("Date", "Fri, 24 May 2013 00:00:00 GMT")
	r.Header.Set("X-Amz-Date", fixtureTimestamp)
	r.Header.Set("X-Amz-Storage-Class", "REDUCED_REDUNDANCY")
	r.Header.Set("X-Amz-Content-Sha256", "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+fixtureKey+"/"+fixtureScope+
		",SignedHeaders=date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class"+
		",Signature=98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd")
	return r
}

func presignedGET() *http.Request {
	return httptest.NewRequest(http.MethodGet, fixtureHost+"/test.txt?X-Amz-SignedHeaders=host"+
		"&X-Amz-Expires=86400&X-Amz-Date="+fixtureTimestamp+"&X-Amz-Algorithm=AWS4-HMAC-SHA256"+
		"&X-Amz-Credential="+fixtureKey+"%2F20130524%2Fus-east-1%2Fs3%2Faws4_request"+
		"&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404", nil)
}

func TestSignedBodyRequiresVerifiedEOF(t *testing.T) {
	v := fixtureVerifier()
	v.MaxBodyBytes = int64(len(fixturePayload))
	result, err := v.Verify(signedPUT(fixturePayload))
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	if result.Principal != "example-owner" {
		t.Fatalf("principal = %q", result.Principal)
	}
	staged := make([]byte, len(fixturePayload))
	if _, err := io.ReadFull(result.Body, staged); err != nil {
		t.Fatal(err)
	}
	if err := result.Body.Finish(); !errors.Is(err, s3auth.ErrBodyIncomplete) {
		t.Fatalf("Finish before EOF = %v", err)
	}
	if _, err := result.Body.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("final read = %v", err)
	}
	if err := result.Body.Finish(); err != nil || string(staged) != fixturePayload {
		t.Fatalf("Finish = %v, staged = %q", err, staged)
	}
}

func TestBodyChecksReaderReturningFinalBytesWithEOF(t *testing.T) {
	r := signedPUT(fixturePayload)
	r.Body = io.NopCloser(iotest.DataErrReader(strings.NewReader(fixturePayload)))
	result, err := fixtureVerifier().Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	data, err := io.ReadAll(result.Body)
	if err != nil || string(data) != fixturePayload || result.Body.Finish() != nil {
		t.Fatalf("read = %q, error = %v, Finish = %v", data, err, result.Body.Finish())
	}
}

func TestBodyFailuresAreSticky(t *testing.T) {
	for _, tt := range []struct {
		name, payload string
		length        int64
		limit         int64
		want          error
	}{
		{"digest mismatch", strings.Repeat("x", len(fixturePayload)), -1, 1024, s3auth.ErrPayloadDigest},
		{"length mismatch", fixturePayload, 100, 1024, io.ErrUnexpectedEOF},
		{"unknown length over limit", fixturePayload, -1, 5, s3auth.ErrBodyTooLarge},
		{"known length over limit", fixturePayload, int64(len(fixturePayload)), 5, s3auth.ErrBodyTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := signedPUT(tt.payload)
			r.ContentLength = tt.length
			v := fixtureVerifier()
			v.MaxBodyBytes = tt.limit
			result, err := v.Verify(r)
			if tt.length > tt.limit {
				if !errors.Is(err, tt.want) {
					t.Fatalf("Verify = %v, want %v", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer result.Body.Close()
			n, err := io.Copy(io.Discard, result.Body)
			if n > tt.limit || !errors.Is(err, tt.want) {
				t.Fatalf("copied %d bytes, error = %v, want %v", n, err, tt.want)
			}
			if err := result.Body.Finish(); !errors.Is(err, tt.want) {
				t.Fatalf("Finish = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRejectsInvalidHeaderAuth(t *testing.T) {
	changeAuth := func(from, to string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), from, to, 1))
		}
	}
	for _, tt := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"method", func(r *http.Request) { r.Method = http.MethodPost }},
		{"host", func(r *http.Request) { r.Host = "different.example" }},
		{"path", func(r *http.Request) { r.URL.Path = "/other" }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "acl" }},
		{"malformed query", func(r *http.Request) { r.URL.RawQuery = "ignored=%zz" }},
		{"region", changeAuth("/us-east-1/", "/us-west-2/")},
		{"service", changeAuth("/s3/", "/iam/")},
		{"scope date", changeAuth(fixtureScope, "20130525/us-east-1/s3/aws4_request")},
		{"wrong key", changeAuth(fixtureKey, "wrong-key")},
		{"missing signed host", changeAuth(";host;", ";")},
		{"missing signed date", changeAuth(";x-amz-date;", ";")},
		{"duplicate signed header", changeAuth(";host;", ";host;host;")},
		{"unsigned amz header", func(r *http.Request) { r.Header.Set("X-Amz-Meta-Extra", "new") }},
		{"unsigned content MD5", func(r *http.Request) { r.Header.Set("Content-Md5", "anything") }},
		{"duplicate date", func(r *http.Request) { r.Header.Add("X-Amz-Date", fixtureTimestamp) }},
		{"duplicate auth field", changeAuth(",Signature=", ",SignedHeaders=host,Signature=")},
		{"missing digest", func(r *http.Request) { r.Header.Del("X-Amz-Content-Sha256") }},
		{"aws chunked", func(r *http.Request) { r.Header.Set("Content-Encoding", "aws-chunked") }},
		{"unbounded metadata", func(r *http.Request) { r.Header.Set("Some-Header", strings.Repeat("a", 70<<10)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := signedPUT(fixturePayload)
			tt.mutate(r)
			if _, err := fixtureVerifier().Verify(r); !errors.Is(err, s3auth.ErrInvalidRequest) {
				t.Fatalf("Verify = %v", err)
			}
		})
	}
}

func TestRequestTimeWindows(t *testing.T) {
	for _, tt := range []struct {
		name    string
		request *http.Request
		offset  time.Duration
		valid   bool
	}{
		{"header within window", signedPUT(fixturePayload), 14 * time.Minute, true},
		{"stale header", signedPUT(fixturePayload), 16 * time.Minute, false},
		{"future header", signedPUT(fixturePayload), -16 * time.Minute, false},
		{"valid presign", presignedGET(), 23 * time.Hour, true},
		{"expired presign", presignedGET(), 24 * time.Hour, false},
		{"future presign", presignedGET(), -16 * time.Minute, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := fixtureVerifier()
			v.Now = func() time.Time { return fixtureTime.Add(tt.offset) }
			result, err := v.Verify(tt.request)
			if !tt.valid {
				if !errors.Is(err, s3auth.ErrInvalidRequest) {
					t.Fatalf("Verify = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer result.Body.Close()
			if _, err := io.Copy(io.Discard, result.Body); err != nil {
				t.Fatal(err)
			}
			if err := result.Body.Finish(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRejectsAmbiguousPresign(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"duplicate signature", func(r *http.Request) { r.URL.RawQuery += "&X-Amz-Signature=duplicate" }},
		{"duplicate expiry", func(r *http.Request) { r.URL.RawQuery += "&X-Amz-Expires=10" }},
		{"mixed authentication", func(r *http.Request) { r.Header.Set("Authorization", "other") }},
		{"temporary credentials", func(r *http.Request) { r.URL.RawQuery += "&X-Amz-Security-Token=x" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := presignedGET()
			tt.mutate(r)
			if _, err := fixtureVerifier().Verify(r); !errors.Is(err, s3auth.ErrInvalidRequest) {
				t.Fatalf("Verify = %v", err)
			}
		})
	}
}

func TestPresignExpiryBounds(t *testing.T) {
	// These signatures were computed for the given expiry using the public
	// AWS example credentials and canonical GET. The signature is valid
	// even when the expiry falls outside the verifier's permitted range.
	for _, tt := range []struct {
		expiry, signature string
		valid             bool
	}{
		{"0", "484f5ec985aad060ba7f07196b086fcab0f67505cba4c4a4fe522ec7b13faad7", false},
		{"604800", "ac6b6752478f6402474c09fa025d8c8ac0012e84d29a679d5600972fc7a664a4", true},
		{"604801", "d6f285ce1eb895802441320846b195098ec0d2ec9c83f6a36b9797c993b45a80", false},
	} {
		t.Run(tt.expiry, func(t *testing.T) {
			r := presignedGET()
			query := r.URL.Query()
			query.Set("X-Amz-Expires", tt.expiry)
			query.Set("X-Amz-Signature", tt.signature)
			r.URL.RawQuery = query.Encode()
			result, err := fixtureVerifier().Verify(r)
			if tt.valid {
				if err != nil {
					t.Fatal(err)
				}
				defer result.Body.Close()
			} else if !errors.Is(err, s3auth.ErrInvalidRequest) {
				t.Fatalf("Verify = %v", err)
			}
		})
	}
}
