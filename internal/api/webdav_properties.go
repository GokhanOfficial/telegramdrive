package api

import (
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const davNS = "DAV:"

type davPropfind struct {
	XMLName xml.Name       `xml:"DAV: propfind"`
	All     *struct{}      `xml:"DAV: allprop"`
	Names   *struct{}      `xml:"DAV: propname"`
	Props   *davProperties `xml:"DAV: prop"`
}

type davProperties struct {
	Items []davProperty `xml:",any"`
}

type davProperty struct {
	XMLName    xml.Name
	Text       string    `xml:",chardata"`
	Collection *struct{} `xml:"DAV: collection,omitempty"`
}

type davPropstat struct {
	XMLName xml.Name      `xml:"DAV: propstat"`
	Props   davProperties `xml:"DAV: prop"`
	Status  string        `xml:"DAV: status"`
}

type davResponse struct {
	XMLName xml.Name `xml:"DAV: response"`
	Href    string   `xml:"DAV: href"`
	Stats   []davPropstat
}

var davLiveProperties = []string{"displayname", "resourcetype", "creationdate", "getlastmodified", "getcontentlength", "getcontenttype", "getetag"}

func (p davPropfind) response(path []string, n node) davResponse {
	href := davRoot + "/" + strings.Join(path, "/")
	if len(path) != 0 && n.Kind == "dir" {
		href += "/"
	}
	res := davResponse{Href: (&url.URL{Path: href}).EscapedPath()}
	found := davPropstat{Status: "HTTP/1.1 200 OK"}
	missing := davPropstat{Status: "HTTP/1.1 404 Not Found"}
	properties := p.Props
	if properties == nil {
		properties = &davProperties{}
		for _, name := range davLiveProperties {
			properties.Items = append(properties.Items, davProperty{XMLName: xml.Name{Space: davNS, Local: name}})
		}
	}
	for _, item := range properties.Items {
		name := item.XMLName
		property := davProperty{XMLName: name}
		if name.Space != davNS || !slices.Contains(davLiveProperties, name.Local) ||
			(n.Kind == "dir" && (name.Local == "getcontentlength" || name.Local == "getcontenttype" || name.Local == "getetag")) {
			if p.Props != nil {
				missing.Props.Items = append(missing.Props.Items, property)
			}
			continue
		}
		if p.Names == nil {
			switch name.Local {
			case "displayname":
				property.Text = n.Name
			case "resourcetype":
				if n.Kind == "dir" {
					property.Collection = &struct{}{}
				}
			case "creationdate":
				property.Text = n.Created.UTC().Format(time.RFC3339)
			case "getlastmodified":
				property.Text = n.Modified.UTC().Format(http.TimeFormat)
			case "getcontentlength":
				property.Text = strconv.FormatInt(n.Size, 10)
			case "getcontenttype":
				property.Text = n.MIME
				if property.Text == "" {
					property.Text = "application/octet-stream"
				}
			case "getetag":
				property.Text = davETag(n)
			}
		}
		found.Props.Items = append(found.Props.Items, property)
	}
	if len(found.Props.Items) > 0 || len(missing.Props.Items) == 0 {
		res.Stats = append(res.Stats, found)
	}
	if len(missing.Props.Items) > 0 {
		res.Stats = append(res.Stats, missing)
	}
	return res
}

func (d protocolDrive) propfind(w http.ResponseWriter, r *http.Request, path []string) {
	depth := r.Header.Get("Depth")
	switch depth {
	case "0", "1":
	case "", "infinity":
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<error xmlns="DAV:"><propfind-finite-depth/></error>`)
		return
	default:
		http.Error(w, "Invalid Depth header", http.StatusBadRequest)
		return
	}
	var request davPropfind
	decoder := xml.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	err := decoder.Decode(&request)
	if err == nil {
		// Reject trailing documents and invalid combinations. Empty prop
		// requests are valid and still return a response for each resource.
		err = decoder.Decode(new(struct{}))
		if request.Props != nil && (request.Names != nil || request.All != nil) || request.Names != nil && request.All != nil {
			err = errors.New("multiple property selectors")
		} else if err == nil {
			err = errors.New("extra XML document")
		}
	}
	if !errors.Is(err, io.EOF) {
		http.Error(w, "Invalid PROPFIND body", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	n, err := d.lookup(ctx, d.s.db, path)
	if err != nil {
		davError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	encoder := xml.NewEncoder(w)
	start := xml.StartElement{Name: xml.Name{Space: davNS, Local: "multistatus"}}
	if encoder.EncodeToken(start) != nil || encoder.Encode(request.response(path, n)) != nil {
		return
	}
	if depth == "1" && n.Kind == "dir" {
		if err := d.walkChildren(ctx, nodeID(n), func(child node) error {
			childPath := append(slices.Clone(path), child.Name)
			return encoder.Encode(request.response(childPath, child))
		}); err != nil {
			// Leave the XML incomplete so clients cannot accept a partial
			// successful listing after a database or connection failure.
			return
		}
	}
	_ = encoder.EncodeToken(start.End())
	_ = encoder.Flush()
}
