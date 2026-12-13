package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

const s3MaxPage = 1000

type s3Object struct {
	Key          string
	LastModified string
	ETag         string
	Size         int64
	StorageClass string
}

type s3Prefix struct{ Prefix string }

type s3List struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	XMLNS                 string   `xml:"xmlns,attr"`
	Name                  string
	Prefix                string
	Delimiter             string `xml:",omitempty"`
	EncodingType          string `xml:",omitempty"`
	KeyCount              *int   `xml:",omitempty"`
	MaxKeys               int
	IsTruncated           bool
	ContinuationToken     string     `xml:",omitempty"`
	NextContinuationToken string     `xml:",omitempty"`
	StartAfter            string     `xml:",omitempty"`
	Marker                *string    `xml:",omitempty"`
	NextMarker            string     `xml:",omitempty"`
	Contents              []s3Object `xml:"Contents"`
	CommonPrefixes        []s3Prefix `xml:"CommonPrefixes"`
}

type s3Cursor struct {
	After     string `json:"a"`
	Prefix    string `json:"p"`
	Delimiter string `json:"d"`
}

func s3PageSize(q url.Values, name string, limit int) (int, error) {
	if q.Has(name) {
		size, err := strconv.ParseUint(q.Get(name), 10, 31)
		if err != nil {
			return 0, s3Invalid
		}
		return min(int(size), limit), nil
	}
	return limit, nil
}

func s3ListKeyValid(key string) bool {
	if len(key) > caption.MaxStoredPathLen || !utf8.ValidString(key) {
		return false
	}
	for _, r := range key {
		if r < 0x20 || r == 0xfffe || r == 0xffff {
			return false
		}
	}
	return true
}

func s3URLEncoded(key string) string {
	return strings.ReplaceAll(url.QueryEscape(key), "+", "%20")
}

func (d protocolDrive) s3ListObjects(w http.ResponseWriter, r *http.Request, q url.Values) error {
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	encoding := q.Get("encoding-type")
	if !s3ListKeyValid(prefix) || (delimiter != "" && delimiter != "/") || (encoding != "" && encoding != "url") {
		return s3Invalid
	}
	limit, err := s3PageSize(q, "max-keys", s3MaxPage)
	if err != nil {
		return err
	}
	result := s3List{XMLNS: s3Namespace, Name: s3Bucket, Prefix: prefix, Delimiter: delimiter, MaxKeys: limit, EncodingType: encoding}
	after := ""
	count := 0
	switch q.Get("list-type") {
	case "":
		if q.Has("list-type") || q.Has("continuation-token") || q.Has("start-after") {
			return s3Invalid
		}
		after = q.Get("marker")
		result.Marker = &after
	case "2":
		if q.Has("marker") {
			return s3Invalid
		}
		result.KeyCount = &count
		result.StartAfter = q.Get("start-after")
		after = result.StartAfter
		if q.Has("continuation-token") {
			token := q.Get("continuation-token")
			if len(token) > 8*caption.MaxStoredPathLen {
				return s3Invalid
			}
			raw, err := base64.RawURLEncoding.DecodeString(token)
			var cursor s3Cursor
			if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Prefix != prefix ||
				cursor.Delimiter != delimiter || cursor.After == "" {
				return s3Invalid
			}
			after = cursor.After
			result.ContinuationToken = token
		}
	default:
		return s3Invalid
	}
	if !s3ListKeyValid(after) || !s3ListKeyValid(result.StartAfter) {
		return s3Invalid
	}

	last := ""
	if limit > 0 {
		err := d.s3Walk(r.Context(), 0, "", prefix, delimiter, after, func(key string, n node, grouped bool) error {
			if count == limit {
				return errS3PageComplete
			}
			last = key
			count++
			if grouped {
				result.CommonPrefixes = append(result.CommonPrefixes, s3Prefix{key})
			} else {
				result.Contents = append(result.Contents, s3Object{
					Key: key, LastModified: s3Time(n.Modified), ETag: s3ETag(n), Size: n.Size, StorageClass: "STANDARD",
				})
			}
			return nil
		})
		if err != nil && !errors.Is(err, errS3PageComplete) {
			return err
		}
		result.IsTruncated = errors.Is(err, errS3PageComplete)
	}
	if result.IsTruncated {
		if result.KeyCount != nil {
			raw, _ := json.Marshal(s3Cursor{last, prefix, delimiter})
			result.NextContinuationToken = base64.RawURLEncoding.EncodeToString(raw)
		} else {
			result.NextMarker = last
		}
	}
	if encoding == "url" {
		result.Prefix = s3URLEncoded(result.Prefix)
		result.Delimiter = s3URLEncoded(result.Delimiter)
		result.StartAfter = s3URLEncoded(result.StartAfter)
		result.NextMarker = s3URLEncoded(result.NextMarker)
		if result.Marker != nil {
			encoded := s3URLEncoded(*result.Marker)
			result.Marker = &encoded
		}
		for i := range result.Contents {
			result.Contents[i].Key = s3URLEncoded(result.Contents[i].Key)
		}
		for i := range result.CommonPrefixes {
			result.CommonPrefixes[i].Prefix = s3URLEncoded(result.CommonPrefixes[i].Prefix)
		}
	}
	s3XML(w, http.StatusOK, result)
	return nil
}

var errS3PageComplete = errors.New("S3 listing page is full")

// Directory names sort with their trailing slash, so depth-first traversal
// produces the same byte order as a flat S3 key list. Keep at most one small
// page of children per path component and close SQL rows before descending.
func (d protocolDrive) s3Walk(ctx context.Context, parent int64, base, prefix, delimiter, after string, emit func(string, node, bool) error) error {
	const batch = 32
	cursor := ""
	// Skip whole branches preceding the prefix or cursor. Keep the branch
	// whose descendants may still match.
	bound := max(prefix, after)
	if strings.HasPrefix(bound, base) {
		relative := strings.TrimPrefix(bound, base)
		first, _, hasSlash := strings.Cut(relative, "/")
		if hasSlash {
			first += "/"
		}
		cursor = first
	}
	collation := " COLLATE BINARY"
	if d.s.db.Dialect == db.Postgres {
		collation = ` COLLATE "C"`
	}
	order := "(n.name || CASE WHEN n.kind = 'dir' THEN '/' ELSE '' END)" + collation
	operator := ">="
	for {
		items, err := d.s3Children(ctx, parent, order, operator, cursor, batch)
		if err != nil {
			return err
		}
		for _, item := range items {
			cursor = item.Name
			if item.Kind == "dir" {
				cursor += "/"
			}
			key := base + cursor
			matches := strings.HasPrefix(key, prefix)
			if !matches && (item.Kind != "dir" || !strings.HasPrefix(prefix, key)) {
				if key > prefix {
					return nil
				}
				continue
			}
			grouped := matches && delimiter != "" && strings.Contains(strings.TrimPrefix(key, prefix), delimiter)
			if matches && key > after {
				if err := emit(key, item, grouped); err != nil {
					return err
				}
			}
			if item.Kind == "dir" && !grouped && (key >= after || strings.HasPrefix(after, key)) {
				if err := d.s3Walk(ctx, nodeID(item), key, prefix, delimiter, after, emit); err != nil {
					return err
				}
			}
		}
		if len(items) < batch {
			return nil
		}
		operator = ">"
	}
}

func (d protocolDrive) s3Children(ctx context.Context, parent int64, order, operator, cursor string, limit int) ([]node, error) {
	rows, err := d.s.db.QueryContext(ctx, d.s.db.Rebind(`SELECT n.id, n.uid, n.name, n.kind, n.size, n.modified_at, COALESCE(n.s3_etag, '')
		FROM nodes n WHERE n.user_id = ? AND COALESCE(n.parent_id, 0) = ? AND n.trashed_at IS NULL AND `+
		order+" "+operator+" ? ORDER BY "+order+" LIMIT ?"), d.owner, parent, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]node, 0, limit)
	for rows.Next() {
		var n node
		var id int64
		if err := rows.Scan(&id, &n.UID, &n.Name, &n.Kind, &n.Size, &n.Modified, &n.S3ETag); err != nil {
			return nil, err
		}
		n.ID = strconv.FormatInt(id, 10)
		items = append(items, n)
	}
	return items, rows.Err()
}

func (d protocolDrive) s3ListBuckets(w http.ResponseWriter, r *http.Request) error {
	root, err := d.lookup(r.Context(), d.s.db, nil)
	if err != nil {
		return err
	}
	type bucket struct{ Name, CreationDate string }
	s3XML(w, http.StatusOK, struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		XMLNS   string   `xml:"xmlns,attr"`
		Owner   struct{ ID, DisplayName string }
		Buckets []bucket `xml:"Buckets>Bucket"`
	}{XMLNS: s3Namespace, Owner: struct{ ID, DisplayName string }{strconv.FormatInt(d.owner, 10), d.username},
		Buckets: []bucket{{s3Bucket, s3Time(root.Created)}}})
	return nil
}

func (d protocolDrive) s3DeleteObjects(w http.ResponseWriter, r *http.Request, payload []byte) error {
	var request struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool
		Objects []struct {
			Key     string
			Version string `xml:"VersionId"`
		} `xml:"Object"`
	}
	if err := s3DecodeXML(payload, &request); err != nil || len(request.Objects) == 0 || len(request.Objects) > s3MaxPage {
		return s3Invalid
	}
	type deleted struct{ Key string }
	type failure struct{ Key, Code, Message string }
	result := struct {
		XMLName xml.Name  `xml:"DeleteResult"`
		XMLNS   string    `xml:"xmlns,attr"`
		Deleted []deleted `xml:"Deleted"`
		Errors  []failure `xml:"Error"`
	}{XMLNS: s3Namespace}
	for _, object := range request.Objects {
		path, err := parseS3Path(s3URLEncodedPath(object.Key))
		if object.Version != "" {
			err = s3Unsupported
		}
		if err == nil {
			err = d.s3Delete(r.Context(), path)
		}
		if err != nil {
			var fault s3Fault
			if !errors.As(err, &fault) {
				fault = s3Fault{500, "InternalError", "Unable to delete object"}
			}
			result.Errors = append(result.Errors, failure{object.Key, fault.code, fault.message})
		} else if !request.Quiet {
			result.Deleted = append(result.Deleted, deleted{object.Key})
		}
	}
	s3XML(w, http.StatusOK, result)
	return nil
}

func s3URLEncodedPath(path string) string {
	return strings.ReplaceAll(url.PathEscape(path), "%2F", "/")
}
