// Package archive handles bounded, streaming archive operations over drive files.
package archive

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// RAR probes both the old and new naming schemes via errors.Is.
func (e *Error) Is(target error) bool { return target == fs.ErrNotExist && e.Code == "missing_volume" }

func nextSplit(v Volumes) error {
	last := v[len(v)-1].Name
	m := pattern.FindStringSubmatch(last)
	if m == nil || m[4] == "" {
		return Invalid
	}
	return missing(fmt.Sprintf("%s%0*d", strings.TrimSuffix(last, m[4]), len(m[4]), len(v)+1))
}

var (
	Invalid     = &Error{"invalid_archive", "Invalid or damaged archive"}
	Unsupported = &Error{"unsupported_archive", "Unsupported archive format or compression method"}
	Password    = &Error{"wrong_password", "Password required or incorrect"}
	Memory      = &Error{"memory_limit", "Archive memory limit exceeded"}
	Entries     = &Error{"too_many_entries", "Too many archive entries"}
	Total       = &Error{"archive_too_large", "Archive exceeds the uncompressed size limit"}
	Ratio       = &Error{"ratio_exceeded", "Compression ratio limit exceeded"}
	Disk        = &Error{"disk_limit", "Archive spool capacity exhausted"}
	Busy        = &Error{"archive_busy", "Another archive is being processed. Try again in a moment."}
	Large       = &Error{"entry_too_large", "Entry exceeds the archive spool limit"}
)

func missing(name string) error { return &Error{"missing_volume", "Missing volume: " + name} }

type Volume struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	io.ReaderAt `json:"-"`
}

type Volumes []Volume

var pattern = regexp.MustCompile(`(?i)^(.*?)(?:\.part([0-9]+)\.rar|\.(7z|zip)\.([0-9]+)|\.r([0-9]{2,})|\.(zip|rar|7z)|\.z([0-9]{2,}))$`)

func SiblingMatcher(selected string) func(string) bool {
	m := pattern.FindStringSubmatch(selected)
	if m == nil {
		return func(name string) bool { return name == selected }
	}
	return func(name string) bool {
		x := pattern.FindStringSubmatch(name)
		return x != nil && strings.EqualFold(x[1], m[1])
	}
}

func Resolve(selected Volume, siblings Volumes) (string, Volumes, error) {
	m := pattern.FindStringSubmatch(selected.Name)
	if m == nil {
		return selected.Name, Volumes{selected}, nil
	}
	base := m[1]
	kind := strings.ToLower(m[6])
	width := 0
	switch {
	case m[2] != "":
		kind = "part"
		if m[2][0] == '0' {
			width = len(m[2])
		} else if len(m[2]) > 1 {
			// At part10 prefer an unpadded set if part1 exists.
			for _, v := range siblings {
				if strings.EqualFold(v.Name, base+".part1.rar") {
					width = 0
					break
				}
				if strings.EqualFold(v.Name, fmt.Sprintf("%s.part%0*d.rar", base, len(m[2]), 1)) {
					width = len(m[2])
				}
			}
		}
	case m[4] != "":
		kind = strings.ToLower(m[3]) + "."
		width = len(m[4])
	case m[5] != "":
		kind = "rar"
		width = len(m[5])
	case m[7] != "":
		kind = "zip"
	}
	if kind == "rar" && width == 0 {
		// The shared .rar has no width. Prefer the shortest available .r00.
		for _, v := range siblings {
			x := pattern.FindStringSubmatch(v.Name)
			if x != nil && strings.EqualFold(x[1], base) && x[5] != "" && (width == 0 || len(x[5]) < width) {
				width = len(x[5])
			}
		}
	}
	parts := map[int]Volume{}
	for _, v := range siblings {
		x := pattern.FindStringSubmatch(v.Name)
		if x == nil || !strings.EqualFold(x[1], base) {
			continue
		}
		num := ""
		offset := 0
		switch {
		case kind == "zip" && x[7] != "":
			return "", nil, &Error{"unsupported_archive", "Spanned ZIP (.z01 + .zip) is unsupported"}
		case kind == "rar" && x[5] != "":
			if len(x[5]) != width {
				continue
			}
			num = x[5]
			offset = 2
		case kind == "part" && x[2] != "":
			if width == 0 && x[2][0] == '0' || width > 0 && len(x[2]) != width {
				continue
			}
			num = x[2]
		case x[4] != "" && strings.ToLower(x[3])+"." == kind:
			if len(x[4]) != width {
				continue
			}
			num = x[4]
		case strings.EqualFold(x[6], kind):
			num = "1"
		default:
			continue
		}
		n, err := strconv.Atoi(num)
		if err != nil || n > math.MaxInt32 || n+offset < 1 || parts[n+offset].ID != "" {
			return "", nil, Invalid
		}
		parts[n+offset] = v
	}
	var out Volumes
	for i := 1; i <= len(parts); i++ {
		v, ok := parts[i]
		if !ok {
			name := base + "." + kind
			switch kind {
			case "part":
				name = fmt.Sprintf("%s.part%0*d.rar", base, width, i)
			case "rar":
				if i > 1 {
					name = fmt.Sprintf("%s.r%0*d", base, width, i-2)
				}
			default:
				name += fmt.Sprintf("%0*d", width, i)
			}
			return "", nil, missing(name)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return "", nil, Invalid
	}
	if base == "" || base == "." || base == ".." {
		base = "Archive"
	}
	return base, out, nil
}

func (v Volumes) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, Invalid
	}
	n := 0
	for _, f := range v {
		if off >= f.Size {
			off -= f.Size
			continue
		}
		b := p[:min(int64(len(p)), f.Size-off)]
		k, e := f.ReadAt(b, off)
		n += k
		if k != len(b) {
			if e == nil {
				e = io.ErrUnexpectedEOF
			}
			return n, e
		}
		p = p[k:]
		if len(p) == 0 {
			return n, nil
		}
		off = 0
	}
	return n, io.EOF
}

type rarFile struct{ *io.SectionReader }

func (r rarFile) Close() error { return nil }

func (r rarFile) Stat() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func (v Volumes) Open(name string) (fs.File, error) {
	for _, f := range v {
		if strings.EqualFold(f.Name, name) {
			return rarFile{io.NewSectionReader(f, 0, f.Size)}, nil
		}
	}
	return nil, missing(name)
}
