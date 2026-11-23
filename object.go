package gdrive

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mojatter/s2"
	"google.golang.org/api/drive/v3"
)

type objectKind int

const (
	kindFile objectKind = iota
	kindMarker
	kindWorkspace
)

// object is a Drive file, or the marker a folder carries. Open reads the file
// ID Get or List saw, so it cannot tell a replaced or trashed object (no s2.ErrModified).
type object struct {
	client       driveClient
	id           string
	name         string
	kind         objectKind
	length       uint64
	lastModified time.Time
	metadata     s2.Metadata
	contentType  string
	etag         string
}

func (s *storage) fileObject(name string, f *drive.File) *object {
	o := &object{
		client:       s.client,
		id:           f.Id,
		name:         name,
		length:       s2.MustUint64(f.Size),
		lastModified: parseTime(f.ModifiedTime),
		metadata:     s2.Metadata(f.AppProperties),
		contentType:  f.MimeType,
	}
	if isWorkspace(f) {
		// md5Checksum is only kept for binary content.
		o.kind = kindWorkspace
	} else {
		o.etag = quoteMD5(f.Md5Checksum)
	}
	return o
}

func (s *storage) markerObject(name string, folder *drive.File) *object {
	return &object{
		client:       s.client,
		id:           folder.Id,
		name:         name,
		kind:         kindMarker,
		lastModified: parseTime(folder.ModifiedTime),
		metadata:     markerMetadata(folder.AppProperties),
		contentType:  folder.AppProperties[markerTypeKey],
		etag:         emptyETag,
	}
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (o *object) Name() string {
	return o.name
}

func (o *object) Open() (io.ReadCloser, error) {
	return o.read(0, -1)
}

func (o *object) OpenRange(offset, length uint64) (io.ReadCloser, error) {
	if length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	return o.read(s2.MustInt64(offset), s2.MustInt64(length))
}

func (o *object) read(offset, length int64) (io.ReadCloser, error) {
	switch o.kind {
	case kindMarker:
		return io.NopCloser(strings.NewReader("")), nil
	case kindWorkspace:
		return nil, unsupportedFile(o.name)
	}
	rc, err := o.client.download(context.Background(), o.id, offset, length)
	if err != nil {
		return nil, mapNotFound(fmt.Errorf("gdrive: read %s: %w", o.name, err), o.name)
	}
	return rc, nil
}

func (o *object) Length() uint64 {
	return o.length
}

func (o *object) LastModified() time.Time {
	return o.lastModified
}

func (o *object) Metadata() s2.Metadata {
	return o.metadata
}

func (o *object) ContentType() string {
	return o.contentType
}

func (o *object) ETag() string {
	return o.etag
}
