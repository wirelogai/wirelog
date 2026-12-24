package backup

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"wirelog/internal/chserver"
)

const (
	partPathSegments = 5
	// maxListText bounds one element, so that the decoder's memory is bounded.
	maxListText = 64 << 10
)

var errFileList = errors.New("the backup's file list is not one WireLog wrote")

// fileList is what an events backup says about itself.
type fileList struct {
	// parts holds "table/part" names.
	parts map[string]struct{}
	// base is the backup this one builds on, as ClickHouse addresses it.
	base string
	// bytes is what the files take on disk, including those in the base.
	bytes uint64
}

// boundedText fails when a document holds too much between two tags.
type boundedText struct {
	r   io.Reader
	run int
}

func (b *boundedText) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	for _, c := range p[:n] {
		b.run++
		if c == '<' {
			b.run = 0
		}
		if b.run > maxListText {
			return 0, errFileList
		}
	}
	return n, err //nolint:wrapcheck // a transparent reader must pass io.EOF through
}

// readFileList reads and checks a backup's own list, its .backup file. The list
// decides which files ClickHouse writes and where it reads them.
func readFileList(r io.Reader) (*fileList, error) {
	list := &fileList{parts: make(map[string]struct{})}
	decoder := xml.NewDecoder(&boundedText{r: r})
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return list, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errFileList, err)
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "base_backup":
			err = decoder.DecodeElement(&list.base, &start)
		case "size":
			var size uint64
			err = decoder.DecodeElement(&size, &start)
			if list.bytes+size < list.bytes {
				return nil, fmt.Errorf("%w: sizes", errFileList)
			}
			list.bytes += size
		case "name":
			var path string
			err = decoder.DecodeElement(&path, &start)
			if err == nil {
				err = list.add(path)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errFileList, err)
		}
	}
}

// add accepts metadata/<database>.sql, metadata/<database>/<table>.sql and
// data/<database>/<table>/<part>/<file>, where a file may be in a directory.
func (l *fileList) add(path string) error {
	segments := strings.Split(path, "/")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "\\\x00") {
			return fmt.Errorf("%w: path %q", errFileList, path)
		}
	}
	const metadataSegments = 3
	switch {
	case path == "metadata/"+chserver.Database+".sql":
	case len(segments) == metadataSegments && segments[0] == "metadata" && segments[1] == chserver.Database:
	case len(segments) >= partPathSegments && segments[0] == "data" && segments[1] == chserver.Database:
		table, err := url.PathUnescape(segments[2])
		if err != nil {
			return fmt.Errorf("%w: path %q", errFileList, path)
		}
		// Every part has one of these. Other directories hold mutations.
		if len(segments) == partPathSegments && segments[4] == "checksums.txt" {
			l.parts[table+"/"+segments[3]] = struct{}{}
		}
	default:
		return fmt.Errorf("%w: path %q", errFileList, path)
	}
	return nil
}
