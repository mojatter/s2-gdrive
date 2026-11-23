package gdrive

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mojatter/s2"
	"github.com/mojatter/s2/s2test"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

// --- mock Drive ---

type mockFile struct {
	id       string
	name     string
	mimeType string
	parents  []string
	trashed  bool
	props    map[string]string
	content  []byte
	modified time.Time
}

// mockClient models the parts of Drive the backend relies on: IDs, parents,
// duplicate names, trash, appProperties and mimeType. Requests are decoded from
// the JSON the generated client would send, so NullFields and ForceSendFields are honoured as Drive sees them.
type mockClient struct {
	mu     sync.Mutex
	files  map[string]*mockFile
	rootID string
	seq    int
	// foldCase makes the name term match regardless of case, as Drive's might.
	foldCase bool
	// calls counts requests by method.
	calls map[string]int
}

func newMockClient() *mockClient {
	return &mockClient{files: map[string]*mockFile{}, rootID: "root-id", calls: map[string]int{}}
}

func newMockStorage(t *testing.T, prefix string) (*mockClient, *storage) {
	t.Helper()
	c := newMockClient()
	return c, newStorage(c, c.rootID, prefix, false)
}

func notFound(id string) error {
	return &googleapi.Error{Code: http.StatusNotFound, Message: "File not found: " + id}
}

func (c *mockClient) nextID() string {
	c.seq++
	return fmt.Sprintf("id%04d", c.seq)
}

// add stores a file directly, bypassing the backend, and returns its ID.
func (c *mockClient) add(parentID, name, mimeType string, content []byte) string {
	c.mu.Lock()
	defer c.mu.Unlock()

	id := c.nextID()
	c.files[id] = &mockFile{id: id, name: name, mimeType: mimeType, parents: []string{parentID}, content: content, modified: time.Now()}
	return id
}

// childNamed returns the IDs of the untrashed children of parentID named name.
func (c *mockClient) childNamed(parentID, name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	var ids []string
	for _, f := range c.files {
		if f.name == name && slices.Contains(f.parents, parentID) && !c.inTrash(f) {
			ids = append(ids, f.id)
		}
	}
	return ids
}

// inTrash reports f trashed, explicitly or through a trashed ancestor.
func (c *mockClient) inTrash(f *mockFile) bool {
	for f != nil {
		if f.trashed {
			return true
		}
		if len(f.parents) == 0 {
			return false
		}
		f = c.files[f.parents[0]]
	}
	return false
}

func (c *mockClient) toDrive(f *mockFile) *drive.File {
	out := &drive.File{
		Id:           f.id,
		Name:         f.name,
		MimeType:     f.mimeType,
		Parents:      slices.Clone(f.parents),
		Trashed:      c.inTrash(f),
		ModifiedTime: f.modified.UTC().Format(time.RFC3339Nano),
	}
	if len(f.props) > 0 {
		out.AppProperties = map[string]string{}
		for k, v := range f.props {
			out.AppProperties[k] = v
		}
	}
	if f.mimeType != folderMimeType && !strings.HasPrefix(f.mimeType, workspaceMimeType) {
		out.Size = int64(len(f.content))
		sum := md5.Sum(f.content)
		out.Md5Checksum = hex.EncodeToString(sum[:])
	}
	return out
}

// patch is the request body as Drive receives it.
type patch struct {
	Name          *string            `json:"name"`
	MimeType      *string            `json:"mimeType"`
	Parents       []string           `json:"parents"`
	AppProperties map[string]*string `json:"appProperties"`
	Trashed       *bool              `json:"trashed"`
}

func decodePatch(f *drive.File) (patch, error) {
	var p patch
	b, err := f.MarshalJSON()
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(b, &p)
}

// apply merges p into f as Drive does: a null appProperties entry clears it.
func (p patch) apply(f *mockFile) {
	if p.Name != nil {
		f.name = *p.Name
	}
	if p.MimeType != nil {
		f.mimeType = *p.MimeType
	}
	if p.Trashed != nil {
		f.trashed = *p.Trashed
	}
	for k, v := range p.AppProperties {
		if v == nil {
			delete(f.props, k)
			continue
		}
		if f.props == nil {
			f.props = map[string]string{}
		}
		f.props[k] = *v
	}
}

func (c *mockClient) get(_ context.Context, id string) (*drive.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["get"]++
	if id == c.rootID {
		return &drive.File{Id: id, MimeType: folderMimeType}, nil
	}
	f, ok := c.files[id]
	if !ok {
		return nil, notFound(id)
	}
	return c.toDrive(f), nil
}

func (c *mockClient) list(_ context.Context, parentID, name string, limit int) ([]*drive.File, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["list"]++
	var out []*drive.File
	// Map order is random, as Drive's is without orderBy.
	for _, f := range c.files {
		if !slices.Contains(f.parents, parentID) || c.inTrash(f) {
			continue
		}
		if name != "" && f.name != name && (!c.foldCase || !strings.EqualFold(f.name, name)) {
			continue
		}
		out = append(out, c.toDrive(f))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (c *mockClient) parentExists(id string) bool {
	if id == c.rootID {
		return true
	}
	f, ok := c.files[id]
	return ok && f.mimeType == folderMimeType
}

func (c *mockClient) create(_ context.Context, f *drive.File, media io.Reader) (*drive.File, error) {
	// The body is read before anything is stored, so a failing one stores nothing.
	var content []byte
	if media != nil {
		b, err := io.ReadAll(media)
		if err != nil {
			return nil, err
		}
		content = b
	}
	p, err := decodePatch(f)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["create"]++
	if len(p.Parents) != 1 || !c.parentExists(p.Parents[0]) {
		return nil, fmt.Errorf("mock: create with parents %v", p.Parents)
	}
	nf := &mockFile{id: c.nextID(), parents: p.Parents, content: content, modified: time.Now()}
	p.apply(nf)
	c.files[nf.id] = nf
	return c.toDrive(nf), nil
}

func (c *mockClient) update(_ context.Context, id string, f *drive.File, addParent, removeParent string, media io.Reader) (*drive.File, error) {
	var content []byte
	if media != nil {
		b, err := io.ReadAll(media)
		if err != nil {
			return nil, err
		}
		content = b
	}
	p, err := decodePatch(f)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["update"]++
	mf, ok := c.files[id]
	if !ok {
		return nil, notFound(id)
	}
	if addParent != "" {
		if !c.parentExists(addParent) {
			return nil, fmt.Errorf("mock: no parent %s", addParent)
		}
		i := slices.Index(mf.parents, removeParent)
		if i < 0 {
			return nil, fmt.Errorf("mock: %s is not in %s", id, removeParent)
		}
		mf.parents[i] = addParent
	}
	p.apply(mf)
	if media != nil {
		mf.content = content
	}
	mf.modified = time.Now()
	return c.toDrive(mf), nil
}

func (c *mockClient) copy(_ context.Context, id string, f *drive.File) (*drive.File, error) {
	p, err := decodePatch(f)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["copy"]++
	src, ok := c.files[id]
	if !ok {
		return nil, notFound(id)
	}
	if src.mimeType == folderMimeType {
		return nil, errors.New("mock: folders can't be copied")
	}
	nf := &mockFile{id: c.nextID(), name: src.name, mimeType: src.mimeType, parents: p.Parents, content: slices.Clone(src.content), modified: time.Now()}
	p.apply(nf)
	c.files[nf.id] = nf
	return c.toDrive(nf), nil
}

func (c *mockClient) remove(_ context.Context, id string, permanent bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["remove"]++
	f, ok := c.files[id]
	if !ok {
		return notFound(id)
	}
	if !permanent {
		f.trashed = true
		return nil
	}
	c.deleteTree(id)
	return nil
}

func (c *mockClient) deleteTree(id string) {
	delete(c.files, id)
	for _, f := range c.files {
		if slices.Contains(f.parents, id) {
			c.deleteTree(f.id)
		}
	}
}

func (c *mockClient) download(_ context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls["download"]++
	f, ok := c.files[id]
	if !ok {
		return nil, notFound(id)
	}
	if strings.HasPrefix(f.mimeType, workspaceMimeType) {
		return nil, &googleapi.Error{Code: http.StatusForbidden, Message: "fileNotDownloadable"}
	}
	end := int64(len(f.content))
	if length >= 0 {
		end = min(end, offset+length)
	}
	return io.NopCloser(bytes.NewReader(slices.Clone(f.content[offset:end]))), nil
}

// --- conformance ---

func TestS2Test(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		caseName string
		run      func(s2.Storage) error
	}{
		{caseName: "GetPut", run: func(s s2.Storage) error { return s2test.TestStorageGetPut(ctx, s) }},
		{caseName: "GetNotExist", run: func(s s2.Storage) error { return s2test.TestStorageGetNotExist(ctx, s) }},
		{caseName: "Exists", run: func(s s2.Storage) error { return s2test.TestStorageExists(ctx, s) }},
		{caseName: "UploadConditions", run: func(s s2.Storage) error { return s2test.TestStorageUploadConditions(ctx, s) }},
		{caseName: "CopyMove", run: func(s s2.Storage) error { return s2test.TestStorageCopyMove(ctx, s) }},
		{caseName: "Delete", run: func(s s2.Storage) error { return s2test.TestStorageDelete(ctx, s) }},
		{caseName: "PutMetadata", run: func(s s2.Storage) error { return s2test.TestStoragePutMetadata(ctx, s) }},
		{caseName: "NameEscape", run: func(s s2.Storage) error { return s2test.TestStorageNameEscape(ctx, s) }},
		{caseName: "SubConsistency", run: func(s s2.Storage) error { return s2test.TestStorageSubConsistency(ctx, s) }},
		{caseName: "DirMarker", run: func(s s2.Storage) error { return s2test.TestStorageDirMarker(ctx, s) }},
		{caseName: "DirMarkerBesideObject", run: func(s s2.Storage) error { return s2test.TestStorageDirMarkerBesideObject(ctx, s) }},
		{caseName: "ListRecursivePrefix", run: func(s s2.Storage) error { return s2test.TestStorageListRecursivePrefix(ctx, s) }},
		{caseName: "ListPaging", run: func(s s2.Storage) error { return s2test.TestStorageListPaging(ctx, s) }},
		{caseName: "ListDefaultPage", run: func(s s2.Storage) error { return s2test.TestStorageListDefaultPage(ctx, s) }},
		{caseName: "Count", run: func(s s2.Storage) error { return s2test.TestStorageCount(ctx, s) }},
		{caseName: "List", run: func(s s2.Storage) error {
			for _, name := range []string{"a.txt", "b.txt", "cc/c1.txt", "cc/c2.txt"} {
				if err := s.Put(ctx, s2.NewObjectBytes(name, []byte(name))); err != nil {
					return err
				}
			}
			if err := s2test.TestStorageListRecursive(ctx, s, "a.txt", "b.txt", "cc/c1.txt", "cc/c2.txt"); err != nil {
				return err
			}
			if err := s2test.TestStorageList(ctx, s, "", "a.txt", "b.txt"); err != nil {
				return err
			}
			return s2test.TestStorageList(ctx, s, "cc", "cc/c1.txt", "cc/c2.txt")
		}},
	}
	for _, prefix := range []string{"", "pfx", "p/q"} {
		for _, tc := range testCases {
			t.Run(fmt.Sprintf("%s/prefix=%q", tc.caseName, prefix), func(t *testing.T) {
				_, strg := newMockStorage(t, prefix)
				require.NoError(t, tc.run(strg))
			})
		}
	}
}

// --- Drive-specific behaviour ---

func TestWorkspaceFiles(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		caseName string
		mimeType string
	}{
		{caseName: "document", mimeType: "application/vnd.google-apps.document"},
		{caseName: "shortcut", mimeType: "application/vnd.google-apps.shortcut"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, strg := newMockStorage(t, "")
			c.add(c.rootID, "doc", tc.mimeType, nil)
			require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("other.txt", []byte("x"))))

			res, err := strg.List(ctx, s2.ListOptions{})
			require.NoError(t, err)
			require.Len(t, res.Objects, 2)
			doc := res.Objects[0]
			require.Equal(t, "doc", doc.Name())
			require.Empty(t, doc.ETag())
			require.Equal(t, tc.mimeType, doc.ContentType())
			_, err = doc.Open()
			require.ErrorIs(t, err, errors.ErrUnsupported)

			ok, err := strg.Exists(ctx, "doc")
			require.NoError(t, err)
			require.True(t, ok)
			_, err = strg.Get(ctx, "doc")
			require.ErrorIs(t, err, errors.ErrUnsupported)

			// The user's document is never written over.
			require.ErrorIs(t, strg.Put(ctx, s2.NewObjectBytes("doc", []byte("x"))), errors.ErrUnsupported)
			require.ErrorIs(t, strg.PutMetadata(ctx, "doc", s2.Metadata{"k": "v"}), errors.ErrUnsupported)
			require.ErrorIs(t, strg.Copy(ctx, "other.txt", "doc"), errors.ErrUnsupported)
			require.ErrorIs(t, strg.Move(ctx, "other.txt", "doc"), errors.ErrUnsupported)
			require.ErrorIs(t, strg.Copy(ctx, "doc", "copied"), errors.ErrUnsupported)
			require.Len(t, c.childNamed(c.rootID, "doc"), 1)
		})
	}
}

func TestDuplicateNames(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		caseName  string
		driveName string
		mimeType  string
		name      string
	}{
		{caseName: "two files", driveName: "dup.txt", mimeType: "text/plain", name: "dup.txt"},
		{caseName: "two folders", driveName: "dup", mimeType: folderMimeType, name: "dup/x.txt"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, strg := newMockStorage(t, "")
			for range 2 {
				c.add(c.rootID, tc.driveName, tc.mimeType, []byte("x"))
			}
			_, err := strg.Get(ctx, tc.name)
			require.ErrorIs(t, err, ErrDuplicate)
			require.NotErrorIs(t, err, s2.ErrNotExist)
			require.ErrorIs(t, strg.Put(ctx, s2.NewObjectBytes(tc.name, []byte("y"))), ErrDuplicate)
			_, err = strg.List(ctx, s2.ListOptions{Recursive: true})
			require.ErrorIs(t, err, ErrDuplicate)
		})
	}
}

// A file and a folder may share a name, as "x" and "x/" do on S3.
func TestFileBesideFolder(t *testing.T) {
	ctx := context.Background()
	_, strg := newMockStorage(t, "")
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("x", []byte("file"))))
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("x/y", []byte("inner"))))

	res, err := strg.List(ctx, s2.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"x/"}, res.CommonPrefixes)
	require.Len(t, res.Objects, 1)
	got, err := strg.Get(ctx, "x")
	require.NoError(t, err)
	body, err := io.ReadAll(must(got.Open()))
	require.NoError(t, err)
	require.Equal(t, "file", string(body))
}

func TestCaseSensitiveLookup(t *testing.T) {
	ctx := context.Background()
	c, strg := newMockStorage(t, "")
	c.foldCase = true
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("a.txt", []byte("lower"))))
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("A.txt", []byte("upper"))))

	for name, want := range map[string]string{"a.txt": "lower", "A.txt": "upper"} {
		got, err := strg.Get(ctx, name)
		require.NoError(t, err)
		body, err := io.ReadAll(must(got.Open()))
		require.NoError(t, err)
		require.Equal(t, want, string(body))
	}
}

func TestInvalidDriveNamesAreSkipped(t *testing.T) {
	ctx := context.Background()
	c, strg := newMockStorage(t, "")
	for _, name := range []string{"a/b", ".", "..", ""} {
		c.add(c.rootID, name, "text/plain", []byte("x"))
	}
	c.add(c.rootID, "ok.txt", "text/plain", []byte("x"))

	res, err := strg.List(ctx, s2.ListOptions{Recursive: true})
	require.NoError(t, err)
	require.Len(t, res.Objects, 1)
	require.Equal(t, "ok.txt", res.Objects[0].Name())

	// DeleteRecursive leaves what s2 cannot name.
	require.NoError(t, strg.DeleteRecursive(ctx, ""))
	require.Len(t, c.childNamed(c.rootID, "a/b"), 1)
	require.Empty(t, c.childNamed(c.rootID, "ok.txt"))
}

func TestMetadataLimits(t *testing.T) {
	ctx := context.Background()
	many := s2.Metadata{}
	for i := range maxProperties + 1 {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	testCases := []struct {
		caseName string
		name     string
		md       s2.Metadata
		wantErr  error
	}{
		{caseName: "at the entry limit", name: "f", md: many.Clone(), wantErr: ErrMetadataLimit},
		{caseName: "long value", name: "f", md: s2.Metadata{"k": strings.Repeat("v", maxPropertyBytes)}, wantErr: ErrMetadataLimit},
		{caseName: "fits", name: "f", md: s2.Metadata{"k": strings.Repeat("v", maxPropertyBytes-1)}},
		// A marker's keys carry a prefix of their own, which counts.
		{caseName: "marker long value", name: "d/", md: s2.Metadata{"k": strings.Repeat("v", maxPropertyBytes-1)}, wantErr: ErrMetadataLimit},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			_, strg := newMockStorage(t, "")
			var body []byte
			if !isMarkerName(tc.name) {
				body = []byte("x")
			}
			err := strg.Put(ctx, s2.NewObjectBytes(tc.name, body, s2.WithMetadata(tc.md)))
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			ok, err := strg.Exists(ctx, tc.name)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestConditionalUploadWritesNothing(t *testing.T) {
	ctx := context.Background()
	_, strg := newMockStorage(t, "")
	_, err := s2.Upload(ctx, strg, s2.NewObjectBytes("new/x", []byte("x")), s2.UploadOptions{IfNoneMatch: "*"})
	require.ErrorIs(t, err, errors.ErrUnsupported)
	ok, err := strg.Exists(ctx, "new")
	require.NoError(t, err)
	require.False(t, ok, "a refused upload must not create its folders")
}

func TestMarkerWithBody(t *testing.T) {
	ctx := context.Background()
	_, strg := newMockStorage(t, "")
	require.ErrorIs(t, strg.Put(ctx, s2.NewObjectBytes("d/", []byte("x"))), errors.ErrUnsupported)
	ok, err := strg.Exists(ctx, "d")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSignedURL(t *testing.T) {
	_, strg := newMockStorage(t, "")
	_, err := strg.SignedURL(context.Background(), s2.SignedURLOptions{Name: "a.txt"})
	require.ErrorIs(t, err, errors.ErrUnsupported)
}

func TestDeleteTrashesOrDeletes(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		caseName  string
		permanent bool
	}{
		{caseName: "trash"},
		{caseName: "permanent", permanent: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c := newMockClient()
			strg := newStorage(c, c.rootID, "", tc.permanent)
			require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("keep.txt", []byte("x"))))
			require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("d/x.txt", []byte("x"))))
			require.NoError(t, strg.Delete(ctx, "d/x.txt"))
			// Both the file and the folder it emptied are gone, to the trash or for good.
			kept := 0
			for _, f := range c.files {
				if f.name != "keep.txt" {
					kept++
					require.False(t, tc.permanent, "%s survived a permanent delete", f.name)
					require.True(t, f.trashed, "%s was not trashed", f.name)
				}
			}
			if !tc.permanent {
				require.Equal(t, 2, kept)
			}
		})
	}
}

// Concurrent writes under a missing prefix create its folder once.
func TestConcurrentPutsShareFolders(t *testing.T) {
	ctx := context.Background()
	c, strg := newMockStorage(t, "")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			require.NoError(t, strg.Put(ctx, s2.NewObjectBytes(fmt.Sprintf("race/dir/f%d", i), []byte("x"))))
		})
	}
	wg.Wait()

	folders := c.childNamed(c.rootID, "race")
	require.Len(t, folders, 1)
	require.Len(t, c.childNamed(folders[0], "dir"), 1)
	n, err := s2.Count(ctx, strg, s2.CountOptions{Prefix: "race/"})
	require.NoError(t, err)
	require.EqualValues(t, 20, n.Objects)
}

// Moving keeps the file ID, so no body is streamed.
func TestMoveKeepsID(t *testing.T) {
	ctx := context.Background()
	c, strg := newMockStorage(t, "")
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("a/x.txt", []byte("x"), s2.WithMetadata(s2.Metadata{"k": "v"}))))
	id := c.childNamed(c.childNamed(c.rootID, "a")[0], "x.txt")[0]

	require.NoError(t, strg.Move(ctx, "a/x.txt", "b/y.txt"))
	require.Equal(t, []string{id}, c.childNamed(c.childNamed(c.rootID, "b")[0], "y.txt"))
	require.Empty(t, c.childNamed(c.rootID, "a"), "the emptied folder goes with the file")
	require.Zero(t, c.calls["copy"])
	got, err := strg.Get(ctx, "b/y.txt")
	require.NoError(t, err)
	require.Equal(t, "v", got.Metadata()["k"])
}

// Overwriting keeps the file ID and replaces the metadata.
func TestPutOverwriteKeepsID(t *testing.T) {
	ctx := context.Background()
	c, strg := newMockStorage(t, "")
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("x.txt", []byte("one"), s2.WithMetadata(s2.Metadata{"old": "1"}))))
	ids := c.childNamed(c.rootID, "x.txt")
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("x.txt", []byte("two"), s2.WithMetadata(s2.Metadata{"new": "2"}))))
	require.Equal(t, ids, c.childNamed(c.rootID, "x.txt"))

	got, err := strg.Get(ctx, "x.txt")
	require.NoError(t, err)
	require.Equal(t, s2.Metadata{"new": "2"}, got.Metadata())
	require.Equal(t, defaultContentType, got.ContentType())
}

func TestOpenRange(t *testing.T) {
	ctx := context.Background()
	_, strg := newMockStorage(t, "")
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("x.txt", []byte("0123456789"))))
	got, err := strg.Get(ctx, "x.txt")
	require.NoError(t, err)
	testCases := []struct {
		caseName       string
		offset, length uint64
		want           string
	}{
		{caseName: "head", offset: 0, length: 3, want: "012"},
		{caseName: "middle", offset: 4, length: 2, want: "45"},
		{caseName: "empty", offset: 4, length: 0, want: ""},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			b, err := io.ReadAll(must(got.OpenRange(tc.offset, tc.length)))
			require.NoError(t, err)
			require.Equal(t, tc.want, string(b))
		})
	}
}

func TestURI(t *testing.T) {
	_, strg := newMockStorage(t, "pfx")
	require.Equal(t, "gdrive://root-id/pfx/", strg.URI())
	sub, err := strg.Sub(context.Background(), "a/b")
	require.NoError(t, err)
	require.Equal(t, "gdrive://root-id/pfx/a/b/", sub.URI())
}

// setProperties must produce the JSON Drive needs to replace, not merge, appProperties.
func TestSetPropertiesJSON(t *testing.T) {
	testCases := []struct {
		caseName string
		old, new map[string]string
		want     string
	}{
		{caseName: "replace", old: map[string]string{"a": "1", "b": "2"}, new: map[string]string{"a": "3"}, want: `{"appProperties":{"a":"3","b":null}}`},
		{caseName: "clear", old: map[string]string{"a": "1"}, want: `{"appProperties":{"a":null}}`},
		{caseName: "none to none", want: `{"appProperties":{}}`},
		{caseName: "key with a dot", old: map[string]string{"m.k": "1"}, want: `{"appProperties":{"m.k":null}}`},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			f := &drive.File{}
			setProperties(f, tc.old, tc.new)
			b, err := f.MarshalJSON()
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(b))
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
