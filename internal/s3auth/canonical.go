package s3auth

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpguts"
)

func presignParameterName(lower string) string {
	if lower == "x-amz-signedheaders" {
		return "X-Amz-SignedHeaders"
	}
	return http.CanonicalHeaderKey(lower)
}

func canonicalQuery(query url.Values, presigned bool) string {
	encoded := make([]string, 0, len(query))
	for name, values := range query {
		if presigned && name == "X-Amz-Signature" {
			continue
		}
		encoded = append(encoded, escapeQuery(name)+"="+escapeQuery(values[0]))
	}
	// Sort names after escaping. Sort the pairs by name rather than by the
	// complete string, since a name can be a prefix of another name.
	sort.Slice(encoded, func(i, j int) bool {
		a, _, _ := strings.Cut(encoded[i], "=")
		b, _, _ := strings.Cut(encoded[j], "=")
		return a < b
	})
	return strings.Join(encoded, "&")
}

func escapeQuery(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

func signedHeaderBlock(r *http.Request, headers map[string][]string, auth authorization) (string, error) {
	signed := make(map[string]bool)
	var canonical strings.Builder
	var previous string
	for name := range strings.SplitSeq(auth.signedHeaders, ";") {
		if name <= previous || name != strings.ToLower(name) || !httpguts.ValidHeaderFieldName(name) {
			return "", invalid("invalid SignedHeaders list")
		}
		signed[name] = true
		previous = name

		var value string
		switch name {
		case "authorization", "transfer-encoding", "trailer":
			return "", invalid("unsupported signed header")
		case "host":
			value = r.Host
		case "content-length":
			if r.ContentLength < 0 {
				return "", invalid("missing signed content length")
			}
			value = strconv.FormatInt(r.ContentLength, 10)
		default:
			values := headers[name]
			if len(values) != 1 {
				return "", invalid("missing or repeated signed header")
			}
			value = values[0]
		}
		canonical.WriteString(name)
		canonical.WriteByte(':')
		canonical.WriteString(canonicalHeaderValue(value))
		canonical.WriteByte('\n')
	}
	if !signed["host"] || (!auth.presigned && !signed["x-amz-date"]) {
		return "", invalid("missing required signed host or date")
	}
	for name := range headers {
		required := name == "content-md5" || (strings.HasPrefix(name, "x-amz-") && name != "x-amz-content-sha256")
		if required && !signed[name] {
			return "", invalid("unsigned required header")
		}
	}
	return canonical.String(), nil
}

// SigV4 compresses HTTP whitespace without changing other bytes.
func canonicalHeaderValue(value string) string {
	var canonical strings.Builder
	value = strings.Trim(value, " \t")
	space := false
	for i := 0; i < len(value); i++ {
		if value[i] == ' ' || value[i] == '\t' {
			space = true
			continue
		}
		if space {
			canonical.WriteByte(' ')
			space = false
		}
		canonical.WriteByte(value[i])
	}
	return canonical.String()
}
