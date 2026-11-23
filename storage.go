// Package gdrive is an s2.Storage backed by a Google Drive folder.
//
// Object names map to nested Drive folders: "a/b/c.txt" is the file "c.txt" in
// folder "b" in folder "a" in the root folder. See README.md for where Drive's
// model differs from s2's.
package gdrive

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/mojatter/s2"
	"google.golang.org/api/drive/v3"
)

const (
	folderMimeType     = "application/vnd.google-apps.folder"
	workspaceMimeType  = "application/vnd.google-apps."
	defaultContentType = "application/octet-stream"
	// emptyETag is the quoted MD5 of an empty body, which a directory marker reports.
	emptyETag        = `"d41d8cd98f00b204e9800998ecf8427e"`
	defaultListLimit = 1000
)

// appProperties limits from Drive's properties guide.
const (
	maxProperties    = 30
	maxPropertyBytes = 124
)

// A directory marker "a/" is folder "a" carrying these appProperties; its metadata keys are stored under markerMetaPrefix.
const (
	markerKey        = "s2.marker"
	markerTypeKey    = "s2.type"
	markerMetaPrefix = "m."
)

var (
	// ErrDuplicate is returned when a folder holds more than one file, or more than one folder, under a name s2 resolves.
	ErrDuplicate = errors.New("gdrive: duplicate name")
	// ErrMetadataLimit is returned when metadata does not fit Drive's appProperties limits: 30 entries, 124 bytes per key and value.
	ErrMetadataLimit = errors.New("gdrive: metadata exceeds the appProperties limits")
)

// Process-wide locks: lookup-then-create runs under the name's lock, and pruning
// empty folders excludes every write that might be creating inside one.
var (
	treeMu    sync.RWMutex
	nameLocks [64]sync.Mutex
)

// lockName locks name in parentID and returns the unlock.
func lockName(parentID, name string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(parentID + "/" + name))
	mu := &nameLocks[h.Sum32()%uint32(len(nameLocks))]
	mu.Lock()
	return mu.Unlock
}

type storage struct {
	client    driveClient
	rootID    string
	prefix    string
	uri       string
	permanent bool
}

var (
	_ s2.Uploader = (*storage)(nil)
	_ s2.Mover    = (*storage)(nil)
)

func newStorage(client driveClient, rootID, prefix string, permanent bool) *storage {
	return &storage{
		client:    client,
		rootID:    rootID,
		prefix:    prefix,
		uri:       s2.JoinURI((&url.URL{Scheme: "gdrive", Host: rootID, Path: "/"}).String(), prefix),
		permanent: permanent,
	}
}

func (s *storage) Type() s2.Type {
	return Type
}

// URI returns where s stores objects, such as "gdrive://<folderID>/prefix/".
func (s *storage) URI() string {
	return s.uri
}

func (s *storage) Sub(_ context.Context, prefix string) (s2.Storage, error) {
	if err := s2.ValidatePrefix(prefix); err != nil {
		return nil, err
	}
	return &storage{
		client:    s.client,
		rootID:    s.rootID,
		prefix:    path.Join(s.prefix, prefix),
		uri:       s2.JoinURI(s.uri, prefix),
		permanent: s.permanent,
	}, nil
}

// --- listing ---

// entry is one listed item: an object, a marker, or a common prefix.
type entry struct {
	key    string
	file   *drive.File
	marker bool
	prefix bool
}

func (s *storage) List(ctx context.Context, opts s2.ListOptions) (s2.ListResult, error) {
	for _, p := range []string{opts.Prefix, opts.StartAfter, opts.After} {
		if err := s2.ValidatePrefix(p); err != nil {
			return s2.ListResult{}, err
		}
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	// After is the last key a page emitted, so both resume the same way.
	after := opts.After
	if after == "" {
		after = opts.StartAfter
	}
	// dir is the folder to read, "" or ending in "/"; leaf filters its children by string.
	var dir, leaf string
	if opts.Recursive {
		i := strings.LastIndex(opts.Prefix, "/")
		dir, leaf = opts.Prefix[:i+1], opts.Prefix[i+1:]
	} else if dir = opts.Prefix; dir != "" && !strings.HasSuffix(dir, "/") {
		dir += "/"
	}

	out := s2.ListResult{Objects: make([]s2.Object, 0), CommonPrefixes: make([]string, 0)}
	chain, ok, err := s.walk(ctx, s.segs(dir))
	if err != nil || !ok {
		return out, err
	}
	entries := make([]entry, 0, min(limit+1, defaultListLimit+1))
	emit := func(e entry) bool {
		entries = append(entries, e)
		return len(entries) > limit
	}
	// The folder's own marker leads its listing, except at the storage's root, where its name would be "".
	stopped := false
	if folder := lastFolder(chain); dir != "" && leaf == "" && isMarker(folder) && dir > after {
		stopped = emit(entry{key: dir, file: folder, marker: true})
	}
	if !stopped {
		if _, err := s.walkList(ctx, s.parentID(chain), dir, leaf, opts.Recursive, after, emit); err != nil {
			return s2.ListResult{}, err
		}
	}
	if len(entries) > limit {
		entries = entries[:limit]
		out.NextAfter = entries[limit-1].key
	}
	for _, e := range entries {
		switch {
		case e.prefix:
			out.CommonPrefixes = append(out.CommonPrefixes, e.key)
		case e.marker:
			out.Objects = append(out.Objects, s.markerObject(e.key, e.file))
		default:
			out.Objects = append(out.Objects, s.fileObject(e.key, e.file))
		}
	}
	return out, nil
}

// walkList emits the children of folderID sorting after after, in key order, until emit asks to stop.
// A folder's key ends in "/", and "/" sorts below every other character a name may hold after it,
// so a depth-first walk in key order is already lexicographic.
func (s *storage) walkList(ctx context.Context, folderID, dirKey, leaf string, recursive bool, after string, emit func(entry) bool) (bool, error) {
	kids, err := s.client.list(ctx, folderID, "", 0)
	if err != nil {
		return false, err
	}
	items := make([]entry, 0, len(kids))
	for _, f := range kids {
		if !validSegment(f.Name) {
			continue
		}
		key := f.Name
		if isFolder(f) {
			key += "/"
		}
		if !strings.HasPrefix(key, leaf) {
			continue
		}
		items = append(items, entry{key: dirKey + key, file: f})
	}
	slices.SortFunc(items, func(a, b entry) int { return strings.Compare(a.key, b.key) })
	for i := 1; i < len(items); i++ {
		if items[i].key == items[i-1].key {
			return false, fmt.Errorf("%w: %q in folder %s", ErrDuplicate, items[i].file.Name, folderID)
		}
	}

	for _, it := range items {
		switch {
		case !isFolder(it.file):
			if it.key > after && emit(it) {
				return true, nil
			}
		case !recursive:
			if it.key > after && emit(entry{key: it.key, prefix: true}) {
				return true, nil
			}
		// Every key under the folder starts with its key, so an after past them all skips it unread.
		case after >= it.key && !strings.HasPrefix(after, it.key):
		default:
			if isMarker(it.file) && it.key > after && emit(entry{key: it.key, file: it.file, marker: true}) {
				return true, nil
			}
			if stop, err := s.walkList(ctx, it.file.Id, it.key, "", true, after, emit); err != nil || stop {
				return stop, err
			}
		}
	}
	return false, nil
}

// --- reads ---

func (s *storage) Get(ctx context.Context, name string) (s2.Object, error) {
	if err := s2.ValidateName(name); err != nil {
		return nil, err
	}
	if isMarkerName(name) {
		folder, _, err := s.findMarker(ctx, name)
		if err != nil {
			return nil, err
		}
		if folder == nil {
			return nil, notExist(name)
		}
		return s.markerObject(name, folder), nil
	}
	loc, err := s.locate(ctx, name)
	if err != nil {
		return nil, err
	}
	if loc.file == nil {
		return nil, notExist(name)
	}
	if isWorkspace(loc.file) {
		return nil, unsupportedFile(name)
	}
	o := s.fileObject(name, loc.file)
	if o.metadata == nil {
		o.metadata = make(s2.Metadata)
	}
	return o, nil
}

// Exists reports a file, a folder or, for a name ending in "/", a marker at name.
func (s *storage) Exists(ctx context.Context, name string) (bool, error) {
	// "" is the root; "/" is a spelling of it that no name may take.
	if name == "" {
		return true, nil
	}
	if err := s2.ValidateName(name); err != nil {
		return false, err
	}
	if isMarkerName(name) {
		folder, _, err := s.findMarker(ctx, name)
		return folder != nil, err
	}
	loc, err := s.locate(ctx, name)
	return loc.file != nil || loc.folder != nil, err
}

// --- writes ---

func (s *storage) Put(ctx context.Context, obj s2.Object) error {
	_, err := s.Upload(ctx, obj, s2.UploadOptions{})
	return err
}

// Upload implements s2.Uploader. Drive has no conditional write, so a condition
// that holds is refused with errors.ErrUnsupported; one that fails is reported as such.
func (s *storage) Upload(ctx context.Context, obj s2.Object, opts s2.UploadOptions) (s2.UploadResult, error) {
	name := obj.Name()
	if err := s2.ValidateName(name); err != nil {
		return s2.UploadResult{}, err
	}
	if opts.Conditional() {
		return s2.UploadResult{}, s.refuseCondition(ctx, name, opts)
	}
	put := s.putFile
	if isMarkerName(name) {
		put = s.putMarker
	}
	res, chain, created, err := put(ctx, obj)
	if err != nil && created {
		// Folders made for a write that failed would list as prefixes holding nothing.
		_ = s.prune(context.WithoutCancel(ctx), chain)
	}
	return res, err
}

// refuseCondition reports the condition that fails at name, else errors.ErrUnsupported: a write cannot be held to it.
func (s *storage) refuseCondition(ctx context.Context, name string, opts s2.UploadOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	var etag string
	var exists bool
	if isMarkerName(name) {
		folder, _, err := s.findMarker(ctx, name)
		if err != nil {
			return err
		}
		etag, exists = emptyETag, folder != nil
	} else {
		loc, err := s.locate(ctx, name)
		if err != nil {
			return err
		}
		if loc.file != nil {
			etag, exists = s.fileObject(name, loc.file).etag, true
		}
	}
	if err := opts.Check(name, etag, exists); err != nil {
		return err
	}
	return fmt.Errorf("gdrive: conditional upload of %s: %w", name, errors.ErrUnsupported)
}

// putFile writes obj as a file, reusing the ID of the one at its name; it reports the folders it walked and whether it created any.
func (s *storage) putFile(ctx context.Context, obj s2.Object) (s2.UploadResult, []*drive.File, bool, error) {
	name := obj.Name()
	md := map[string]string(obj.Metadata())
	if err := checkProperties(md); err != nil {
		return s2.UploadResult{}, nil, false, fmt.Errorf("gdrive: put %s: %w", name, err)
	}
	contentType := obj.ContentType()
	if contentType == "" {
		contentType = defaultContentType
	}

	treeMu.RLock()
	defer treeMu.RUnlock()

	segs := s.segs(name)
	dirSegs, base := segs[:len(segs)-1], segs[len(segs)-1]
	chain, created, err := s.ensure(ctx, dirSegs)
	if err != nil {
		return s2.UploadResult{}, chain, created, err
	}
	parentID := s.parentID(chain)
	unlock := lockName(parentID, base)
	defer unlock()

	existing, _, err := s.lookup(ctx, parentID, base)
	if err != nil {
		return s2.UploadResult{}, chain, created, err
	}
	if existing != nil && isWorkspace(existing) {
		return s2.UploadResult{}, chain, created, unsupportedFile(name)
	}
	rc, err := obj.Open()
	if err != nil {
		return s2.UploadResult{}, chain, created, err
	}
	defer func() { _ = rc.Close() }()

	body := &trackingReader{r: rc}
	var f *drive.File
	if existing != nil {
		patch := &drive.File{MimeType: contentType}
		setProperties(patch, existing.AppProperties, md)
		f, err = s.client.update(ctx, existing.Id, patch, "", "", body)
	} else {
		f, err = s.client.create(ctx, &drive.File{Name: base, Parents: []string{parentID}, MimeType: contentType, AppProperties: md}, body)
	}
	if err != nil {
		if body.err != nil {
			return s2.UploadResult{}, chain, created, fmt.Errorf("gdrive: put %s: %w (%w)", name, body.err, err)
		}
		return s2.UploadResult{}, chain, created, fmt.Errorf("gdrive: put %s: %w", name, err)
	}
	return s2.UploadResult{ETag: quoteMD5(f.Md5Checksum)}, chain, created, nil
}

// putMarker writes the marker obj names as appProperties of its folder, creating the folder when missing.
func (s *storage) putMarker(ctx context.Context, obj s2.Object) (s2.UploadResult, []*drive.File, bool, error) {
	name := obj.Name()
	if err := checkEmptyBody(obj); err != nil {
		return s2.UploadResult{}, nil, false, err
	}
	props := markerProperties(obj.ContentType(), obj.Metadata())
	if err := checkProperties(props); err != nil {
		return s2.UploadResult{}, nil, false, fmt.Errorf("gdrive: put %s: %w", name, err)
	}

	treeMu.RLock()
	defer treeMu.RUnlock()

	chain, created, err := s.ensure(ctx, s.segs(name))
	if err != nil {
		return s2.UploadResult{}, chain, created, err
	}
	folder := lastFolder(chain)
	patch := &drive.File{}
	setProperties(patch, folder.AppProperties, props)
	if _, err := s.client.update(ctx, folder.Id, patch, "", "", nil); err != nil {
		return s2.UploadResult{}, chain, created, fmt.Errorf("gdrive: put %s: %w", name, err)
	}
	return s2.UploadResult{ETag: emptyETag}, chain, created, nil
}

// checkEmptyBody refuses a marker with a body: a folder has nothing to hold it.
func checkEmptyBody(obj s2.Object) error {
	rc, err := obj.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	n, err := rc.Read(make([]byte, 1))
	if n > 0 {
		return fmt.Errorf("gdrive: %s ends in \"/\" and cannot hold a body: %w", obj.Name(), errors.ErrUnsupported)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (s *storage) PutMetadata(ctx context.Context, name string, metadata s2.Metadata) error {
	if err := s2.ValidateName(name); err != nil {
		return err
	}
	var id string
	var old, props map[string]string
	if isMarkerName(name) {
		folder, _, err := s.findMarker(ctx, name)
		if err != nil {
			return err
		}
		if folder == nil {
			return notExist(name)
		}
		id, old, props = folder.Id, folder.AppProperties, markerProperties(folder.AppProperties[markerTypeKey], metadata)
	} else {
		loc, err := s.locate(ctx, name)
		if err != nil {
			return err
		}
		if loc.file == nil {
			return notExist(name)
		}
		if isWorkspace(loc.file) {
			return unsupportedFile(name)
		}
		id, old, props = loc.file.Id, loc.file.AppProperties, metadata
	}
	if err := checkProperties(props); err != nil {
		return fmt.Errorf("gdrive: put metadata %s: %w", name, err)
	}
	patch := &drive.File{}
	setProperties(patch, old, props)
	if _, err := s.client.update(ctx, id, patch, "", "", nil); err != nil {
		return mapNotFound(fmt.Errorf("gdrive: put metadata %s: %w", name, err), name)
	}
	return nil
}

// Copy copies src with files.copy; a marker on either side is copied as a body instead.
// An object already at dst is removed after the copy lands, which is not atomic.
func (s *storage) Copy(ctx context.Context, src, dst string) error {
	for _, name := range []string{src, dst} {
		if err := s2.ValidateName(name); err != nil {
			return err
		}
	}
	if src == dst {
		_, err := s.Get(ctx, src)
		return err
	}
	if isMarkerName(src) || isMarkerName(dst) {
		return s.copyBody(ctx, src, dst)
	}
	loc, err := s.locate(ctx, src)
	if err != nil {
		return err
	}
	if loc.file == nil {
		return notExist(src)
	}
	if isWorkspace(loc.file) {
		return unsupportedFile(src)
	}
	chain, created, err := s.copyFile(ctx, loc.file, dst)
	if err != nil && created {
		_ = s.prune(context.WithoutCancel(ctx), chain)
	}
	return err
}

func (s *storage) copyFile(ctx context.Context, src *drive.File, dst string) ([]*drive.File, bool, error) {
	treeMu.RLock()
	defer treeMu.RUnlock()

	segs := s.segs(dst)
	dirSegs, base := segs[:len(segs)-1], segs[len(segs)-1]
	chain, created, err := s.ensure(ctx, dirSegs)
	if err != nil {
		return chain, created, err
	}
	parentID := s.parentID(chain)
	unlock := lockName(parentID, base)
	defer unlock()

	existing, _, err := s.lookup(ctx, parentID, base)
	if err != nil {
		return chain, created, err
	}
	if existing != nil && isWorkspace(existing) {
		return chain, created, unsupportedFile(dst)
	}
	// appProperties are sent along rather than trusted to travel with the copy.
	f := &drive.File{Name: base, Parents: []string{parentID}, MimeType: src.MimeType, AppProperties: src.AppProperties}
	if _, err := s.client.copy(ctx, src.Id, f); err != nil {
		return chain, created, mapNotFound(fmt.Errorf("gdrive: copy to %s: %w", dst, err), dst)
	}
	if existing != nil {
		if err := s.remove(ctx, existing.Id); err != nil {
			return chain, created, fmt.Errorf("gdrive: copy to %s: remove the replaced file: %w", dst, err)
		}
	}
	return chain, created, nil
}

// copyBody copies src by reading it, for a marker on either side.
func (s *storage) copyBody(ctx context.Context, src, dst string) error {
	o, err := s.Get(ctx, src)
	if err != nil {
		return err
	}
	rc, err := o.Open()
	if err != nil {
		return err
	}
	obj := s2.NewObjectReader(dst, rc, o.Length(), s2.WithContentType(o.ContentType()), s2.WithMetadata(o.Metadata()))
	_, err = s.Upload(ctx, obj, s2.UploadOptions{})
	return err
}

// Move renames and reparents src in one files.update, keeping its ID; a marker on either side is copied and deleted instead.
func (s *storage) Move(ctx context.Context, src, dst string) error {
	for _, name := range []string{src, dst} {
		if err := s2.ValidateName(name); err != nil {
			return err
		}
	}
	if src == dst {
		_, err := s.Get(ctx, src)
		return err
	}
	if isMarkerName(src) || isMarkerName(dst) {
		if err := s.Copy(ctx, src, dst); err != nil {
			return err
		}
		return s.Delete(ctx, src)
	}
	loc, err := s.locate(ctx, src)
	if err != nil {
		return err
	}
	if loc.file == nil {
		return notExist(src)
	}
	if isWorkspace(loc.file) {
		return unsupportedFile(src)
	}
	chain, created, err := s.moveFile(ctx, loc, dst)
	if err != nil {
		if created {
			_ = s.prune(context.WithoutCancel(ctx), chain)
		}
		return err
	}
	return s.prune(ctx, loc.chain)
}

func (s *storage) moveFile(ctx context.Context, src located, dst string) ([]*drive.File, bool, error) {
	treeMu.RLock()
	defer treeMu.RUnlock()

	segs := s.segs(dst)
	dirSegs, base := segs[:len(segs)-1], segs[len(segs)-1]
	chain, created, err := s.ensure(ctx, dirSegs)
	if err != nil {
		return chain, created, err
	}
	parentID := s.parentID(chain)
	unlock := lockName(parentID, base)
	defer unlock()

	existing, _, err := s.lookup(ctx, parentID, base)
	if err != nil {
		return chain, created, err
	}
	if existing != nil && isWorkspace(existing) {
		return chain, created, unsupportedFile(dst)
	}
	var add, rm string
	if parentID != src.parentID {
		add, rm = parentID, src.parentID
	}
	if _, err := s.client.update(ctx, src.file.Id, &drive.File{Name: base}, add, rm, nil); err != nil {
		return chain, created, mapNotFound(fmt.Errorf("gdrive: move to %s: %w", dst, err), src.base)
	}
	if existing != nil {
		if err := s.remove(ctx, existing.Id); err != nil {
			return chain, created, fmt.Errorf("gdrive: move to %s: remove the replaced file: %w", dst, err)
		}
	}
	return chain, created, nil
}

// --- deletes ---

// Delete trashes the file at name, or deletes it when PermanentDelete is set; a folder alone at name is left alone.
// Folders it leaves empty go with it, as a prefix does on S3, unless they hold a marker.
func (s *storage) Delete(ctx context.Context, name string) error {
	if err := s2.ValidateName(name); err != nil {
		return err
	}
	if isMarkerName(name) {
		folder, chain, err := s.findMarker(ctx, name)
		if err != nil || folder == nil {
			return err
		}
		patch := &drive.File{}
		setProperties(patch, folder.AppProperties, nil)
		if _, err := s.client.update(ctx, folder.Id, patch, "", "", nil); err != nil && !isNotFound(err) {
			return fmt.Errorf("gdrive: delete %s: %w", name, err)
		}
		return s.prune(ctx, chain)
	}
	loc, err := s.locate(ctx, name)
	if err != nil || loc.file == nil {
		return err
	}
	if err := s.remove(ctx, loc.file.Id); err != nil {
		return fmt.Errorf("gdrive: delete %s: %w", name, err)
	}
	return s.prune(ctx, loc.chain)
}

// DeleteRecursive removes a folder in one call when prefix names one, else every child of its parent whose name starts with it.
func (s *storage) DeleteRecursive(ctx context.Context, prefix string) error {
	if err := s2.ValidatePrefix(prefix); err != nil {
		return err
	}
	full := s2.Key(s.prefix, prefix)
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		segs := splitPath(full)
		if len(segs) == 0 {
			// The configured root is kept: only what is in it goes.
			return s.removeChildren(ctx, s.rootID, "")
		}
		chain, ok, err := s.walk(ctx, segs)
		if err != nil || !ok {
			return err
		}
		if err := s.remove(ctx, lastFolder(chain).Id); err != nil {
			return fmt.Errorf("gdrive: delete %s: %w", prefix, err)
		}
		return s.prune(ctx, chain[:len(chain)-1])
	}
	segs := splitPath(full)
	chain, ok, err := s.walk(ctx, segs[:len(segs)-1])
	if err != nil || !ok {
		return err
	}
	if err := s.removeChildren(ctx, s.parentID(chain), segs[len(segs)-1]); err != nil {
		return err
	}
	return s.prune(ctx, chain)
}

// removeChildren removes every child of folderID whose key, a folder's ending in "/", starts with leaf.
func (s *storage) removeChildren(ctx context.Context, folderID, leaf string) error {
	kids, err := s.client.list(ctx, folderID, "", 0)
	if err != nil {
		return err
	}
	for _, f := range kids {
		if !validSegment(f.Name) {
			continue
		}
		key := f.Name
		if isFolder(f) {
			key += "/"
		}
		if !strings.HasPrefix(key, leaf) {
			continue
		}
		if err := s.remove(ctx, f.Id); err != nil {
			return fmt.Errorf("gdrive: delete %s: %w", f.Name, err)
		}
	}
	return nil
}

// remove trashes or deletes id; one already gone is not an error.
func (s *storage) remove(ctx context.Context, id string) error {
	if err := s.client.remove(ctx, id, s.permanent); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

// prune removes the folders of chain, deepest first, while each is empty and holds no marker.
func (s *storage) prune(ctx context.Context, chain []*drive.File) error {
	treeMu.Lock()
	defer treeMu.Unlock()

	for i := len(chain) - 1; i >= 0; i-- {
		id := chain[i].Id
		kids, err := s.client.list(ctx, id, "", 1)
		if err != nil {
			return fmt.Errorf("gdrive: remove empty folder %s: %w", chain[i].Name, err)
		}
		if len(kids) > 0 {
			return nil
		}
		// Re-read: the marker may have been written since the walk.
		f, err := s.client.get(ctx, id)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("gdrive: remove empty folder %s: %w", chain[i].Name, err)
		}
		if isMarker(f) {
			return nil
		}
		if !f.Trashed {
			if err := s.remove(ctx, id); err != nil {
				return fmt.Errorf("gdrive: remove empty folder %s: %w", chain[i].Name, err)
			}
		}
	}
	return nil
}

// SignedURL is unsupported: Drive has no presigned URLs.
func (s *storage) SignedURL(_ context.Context, opts s2.SignedURLOptions) (string, error) {
	if err := s2.ValidateName(opts.Name); err != nil {
		return "", err
	}
	return "", fmt.Errorf("gdrive: signed URL: %w", errors.ErrUnsupported)
}

// --- tree walking ---

// segs splits the path of name under the root folder, dropping a marker's trailing "/".
func (s *storage) segs(name string) []string {
	return splitPath(s2.Key(s.prefix, name))
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// parentID is the ID of the last folder of chain, or the root's.
func (s *storage) parentID(chain []*drive.File) string {
	if f := lastFolder(chain); f != nil {
		return f.Id
	}
	return s.rootID
}

func lastFolder(chain []*drive.File) *drive.File {
	if len(chain) == 0 {
		return nil
	}
	return chain[len(chain)-1]
}

// lookup returns the file and the folder named name in parentID; either may be nil.
func (s *storage) lookup(ctx context.Context, parentID, name string) (file, folder *drive.File, err error) {
	found, err := s.client.list(ctx, parentID, name, 0)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range found {
		// The name term's case rules are undocumented; s2 names are case-sensitive.
		if f.Name != name {
			continue
		}
		if isFolder(f) {
			if folder != nil {
				return nil, nil, fmt.Errorf("%w: more than one folder %q in folder %s", ErrDuplicate, name, parentID)
			}
			folder = f
		} else {
			if file != nil {
				return nil, nil, fmt.Errorf("%w: more than one file %q in folder %s", ErrDuplicate, name, parentID)
			}
			file = f
		}
	}
	return file, folder, nil
}

// walk resolves segs to folders from the root; ok is false at the first one missing.
func (s *storage) walk(ctx context.Context, segs []string) (chain []*drive.File, ok bool, err error) {
	parentID := s.rootID
	for _, seg := range segs {
		_, folder, err := s.lookup(ctx, parentID, seg)
		if err != nil {
			return nil, false, err
		}
		if folder == nil {
			return chain, false, nil
		}
		chain = append(chain, folder)
		parentID = folder.Id
	}
	return chain, true, nil
}

// ensure is walk that creates the missing folders, reporting whether it created any.
func (s *storage) ensure(ctx context.Context, segs []string) ([]*drive.File, bool, error) {
	var chain []*drive.File
	created := false
	parentID := s.rootID
	for _, seg := range segs {
		folder, made, err := s.ensureFolder(ctx, parentID, seg)
		created = created || made
		if err != nil {
			return chain, created, err
		}
		chain = append(chain, folder)
		parentID = folder.Id
	}
	return chain, created, nil
}

// ensureFolder returns folder name in parentID, creating it under the name's lock when missing.
func (s *storage) ensureFolder(ctx context.Context, parentID, name string) (*drive.File, bool, error) {
	unlock := lockName(parentID, name)
	defer unlock()

	_, folder, err := s.lookup(ctx, parentID, name)
	if err != nil || folder != nil {
		return folder, false, err
	}
	folder, err = s.client.create(ctx, &drive.File{Name: name, MimeType: folderMimeType, Parents: []string{parentID}}, nil)
	if err != nil {
		return nil, false, fmt.Errorf("gdrive: create folder %q: %w", name, err)
	}
	return folder, true, nil
}

// located is a name resolved to its parent folder and what that folder holds under the name.
type located struct {
	// chain holds the folders from the root to the parent; nil when the parent is the root.
	chain        []*drive.File
	parentID     string
	base         string
	file, folder *drive.File
}

// locate resolves name, which does not end in "/"; a missing parent leaves file and folder nil.
func (s *storage) locate(ctx context.Context, name string) (located, error) {
	segs := s.segs(name)
	chain, ok, err := s.walk(ctx, segs[:len(segs)-1])
	if err != nil || !ok {
		return located{}, err
	}
	loc := located{chain: chain, parentID: s.parentID(chain), base: segs[len(segs)-1]}
	loc.file, loc.folder, err = s.lookup(ctx, loc.parentID, loc.base)
	return loc, err
}

// findMarker returns the folder holding the marker name, or nil, and the folders leading to it.
func (s *storage) findMarker(ctx context.Context, name string) (*drive.File, []*drive.File, error) {
	chain, ok, err := s.walk(ctx, s.segs(name))
	if err != nil || !ok || !isMarker(lastFolder(chain)) {
		return nil, chain, err
	}
	return lastFolder(chain), chain, nil
}

// --- helpers ---

func isMarkerName(name string) bool {
	return strings.HasSuffix(name, "/")
}

// validSegment reports a Drive name that can be one segment of an s2 name.
func validSegment(name string) bool {
	// fs.ValidPath accepts "." as the root of an FS.
	return name != "." && !strings.Contains(name, "/") && fs.ValidPath(name)
}

func isFolder(f *drive.File) bool {
	return f.MimeType == folderMimeType
}

// isWorkspace reports a Docs, Sheets or other Workspace file, or a shortcut: nothing stored to download.
func isWorkspace(f *drive.File) bool {
	return strings.HasPrefix(f.MimeType, workspaceMimeType) && !isFolder(f)
}

func isMarker(f *drive.File) bool {
	return f != nil && isFolder(f) && f.AppProperties[markerKey] == "1"
}

func markerProperties(contentType string, md map[string]string) map[string]string {
	if contentType == "" {
		contentType = defaultContentType
	}
	props := map[string]string{markerKey: "1", markerTypeKey: contentType}
	for k, v := range md {
		props[markerMetaPrefix+k] = v
	}
	return props
}

func markerMetadata(props map[string]string) s2.Metadata {
	md := make(s2.Metadata)
	for k, v := range props {
		if after, ok := strings.CutPrefix(k, markerMetaPrefix); ok {
			md[after] = v
		}
	}
	return md
}

// checkProperties enforces Drive's appProperties limits rather than letting a write truncate.
func checkProperties(props map[string]string) error {
	if len(props) > maxProperties {
		return fmt.Errorf("%w: %d entries, at most %d", ErrMetadataLimit, len(props), maxProperties)
	}
	for k, v := range props {
		if len(k)+len(v) > maxPropertyBytes {
			return fmt.Errorf("%w: %q and its value take %d bytes, at most %d", ErrMetadataLimit, k, len(k)+len(v), maxPropertyBytes)
		}
	}
	return nil
}

// setProperties makes f replace the appProperties old with props: Drive merges them, so each dropped key is sent as null.
func setProperties(f *drive.File, old, props map[string]string) {
	f.AppProperties = make(map[string]string, len(props))
	maps.Copy(f.AppProperties, props)
	for k := range old {
		if _, ok := props[k]; !ok {
			f.NullFields = append(f.NullFields, "AppProperties."+k)
		}
	}
	// An empty map is left out of the request unless forced, and the nulls with it.
	f.ForceSendFields = append(f.ForceSendFields, "AppProperties")
}

func quoteMD5(sum string) string {
	if sum == "" {
		return ""
	}
	return `"` + sum + `"`
}

func notExist(name string) error {
	return fmt.Errorf("%w: %s", s2.ErrNotExist, name)
}

func unsupportedFile(name string) error {
	return fmt.Errorf("gdrive: %s is a Google Workspace file or shortcut with no stored content: %w", name, errors.ErrUnsupported)
}

// mapNotFound wraps Drive's 404, a file removed since it was looked up, as s2.ErrNotExist.
func mapNotFound(err error, name string) error {
	if isNotFound(err) {
		return fmt.Errorf("%w: %s: %w", s2.ErrNotExist, name, err)
	}
	return err
}

// trackingReader keeps the first error the body returned, which the client may not wrap.
type trackingReader struct {
	r   io.Reader
	err error
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && t.err == nil {
		t.err = err
	}
	return n, err
}
