package gdrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/auth"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
)

// ErrSignInExpired is returned when Google refuses the saved sign-in: it expired, as it does after 7 days for an app in Testing, or was revoked.
var ErrSignInExpired = errors.New("gdrive: the Google sign-in has expired or was revoked; run `s2-gdrive auth` to sign in again")

// mapAuthError wraps a token refresh Google answers with invalid_grant as ErrSignInExpired.
func mapAuthError(err error) error {
	var authErr *auth.Error
	if errors.As(err, &authErr) && bytes.Contains(authErr.Body, []byte("invalid_grant")) {
		return fmt.Errorf("%w: %w", ErrSignInExpired, err)
	}
	return err
}

// fileFields are the File fields every request reads back.
const fileFields = "id,name,mimeType,size,modifiedTime,md5Checksum,appProperties"

// maxPageSize is the largest page files.list serves.
const maxPageSize = 1000

// driveClient abstracts the Drive API so that tests can swap in a mock.
type driveClient interface {
	// get returns the file with id, trashed or not.
	get(ctx context.Context, id string) (*drive.File, error)
	// list returns up to limit untrashed children of parentID (all when limit is 0), only those named name when name is non-empty.
	list(ctx context.Context, parentID, name string, limit int) ([]*drive.File, error)
	// create creates f, with media as its content unless media is nil.
	create(ctx context.Context, f *drive.File, media io.Reader) (*drive.File, error)
	// update patches the file with id from f, moves it from removeParent to addParent when both are set, and replaces its content unless media is nil.
	update(ctx context.Context, id string, f *drive.File, addParent, removeParent string, media io.Reader) (*drive.File, error)
	// copy copies the file with id as f.
	copy(ctx context.Context, id string, f *drive.File) (*drive.File, error)
	// remove trashes the file with id, or deletes it with its descendants when permanent.
	remove(ctx context.Context, id string, permanent bool) error
	// download reads length bytes of the file with id from offset, or to the end when length is negative.
	download(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error)
}

// sdkClient is driveClient over the generated Drive v3 client.
type sdkClient struct {
	svc *drive.Service
	// driveID is the shared drive holding the root; empty on My Drive.
	driveID string
	retry   retrier
}

func (c *sdkClient) get(ctx context.Context, id string) (*drive.File, error) {
	var f *drive.File
	err := c.retry.do(ctx, true, func() error {
		var err error
		f, err = c.svc.Files.Get(id).SupportsAllDrives(true).Fields(fileFields + ",trashed,driveId").Context(ctx).Do()
		return err
	})
	return f, err
}

func (c *sdkClient) list(ctx context.Context, parentID, name string, limit int) ([]*drive.File, error) {
	q := fmt.Sprintf("'%s' in parents and trashed = false", escapeQuery(parentID))
	if name != "" {
		q += fmt.Sprintf(" and name = '%s'", escapeQuery(name))
	}
	pageSize := maxPageSize
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var out []*drive.File
	for token := ""; ; {
		call := c.svc.Files.List().Q(q).PageSize(int64(pageSize)).
			SupportsAllDrives(true).IncludeItemsFromAllDrives(true).
			Fields(googleapi.Field("nextPageToken,files(" + fileFields + ")")).Context(ctx)
		if c.driveID != "" {
			call = call.Corpora("drive").DriveId(c.driveID)
		}
		if token != "" {
			call = call.PageToken(token)
		}
		var page *drive.FileList
		err := c.retry.do(ctx, true, func() error {
			var err error
			page, err = call.Do()
			return err
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page.Files...)
		if page.NextPageToken == "" || (limit > 0 && len(out) >= limit) {
			return out, nil
		}
		if page.NextPageToken == token {
			return nil, fmt.Errorf("gdrive: list %s: page token %q does not advance", parentID, token)
		}
		token = page.NextPageToken
	}
}

func (c *sdkClient) create(ctx context.Context, f *drive.File, media io.Reader) (*drive.File, error) {
	call := c.svc.Files.Create(f).SupportsAllDrives(true).Fields(fileFields).Context(ctx)
	if media != nil {
		// Without the option the client sniffs the type from the body.
		f, err := call.Media(media, googleapi.ContentType(f.MimeType)).Do()
		return f, mapAuthError(err)
	}
	var out *drive.File
	// A rejected request created nothing, so only a rate limit is retried.
	err := c.retry.do(ctx, false, func() error {
		var err error
		out, err = call.Do()
		return err
	})
	return out, err
}

func (c *sdkClient) update(ctx context.Context, id string, f *drive.File, addParent, removeParent string, media io.Reader) (*drive.File, error) {
	call := c.svc.Files.Update(id, f).SupportsAllDrives(true).Fields(fileFields).Context(ctx)
	if addParent != "" && removeParent != "" {
		call = call.AddParents(addParent).RemoveParents(removeParent)
	}
	if media != nil {
		f, err := call.Media(media, googleapi.ContentType(f.MimeType)).Do()
		return f, mapAuthError(err)
	}
	var out *drive.File
	err := c.retry.do(ctx, false, func() error {
		var err error
		out, err = call.Do()
		return err
	})
	return out, err
}

func (c *sdkClient) copy(ctx context.Context, id string, f *drive.File) (*drive.File, error) {
	var out *drive.File
	err := c.retry.do(ctx, false, func() error {
		var err error
		out, err = c.svc.Files.Copy(id, f).SupportsAllDrives(true).Fields(fileFields).Context(ctx).Do()
		return err
	})
	return out, err
}

func (c *sdkClient) remove(ctx context.Context, id string, permanent bool) error {
	return c.retry.do(ctx, true, func() error {
		if permanent {
			return c.svc.Files.Delete(id).SupportsAllDrives(true).Context(ctx).Do()
		}
		_, err := c.svc.Files.Update(id, &drive.File{Trashed: true}).SupportsAllDrives(true).Fields("id").Context(ctx).Do()
		return err
	})
}

func (c *sdkClient) download(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	var res *http.Response
	err := c.retry.do(ctx, true, func() error {
		call := c.svc.Files.Get(id).SupportsAllDrives(true).Context(ctx)
		if offset > 0 || length >= 0 {
			r := fmt.Sprintf("bytes=%d-", offset)
			if length >= 0 {
				r += fmt.Sprintf("%d", offset+length-1)
			}
			call.Header().Set("Range", r)
		}
		var err error
		res, err = call.Download()
		return err
	})
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

// escapeQuery escapes s for a single-quoted string in a files.list query.
func escapeQuery(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}

// retrier retries requests Drive rejected for a rate limit, with truncated exponential backoff.
type retrier struct {
	// attempts is how many times a request is sent at most.
	attempts int
	// base is the first delay; each retry doubles it up to maxDelay.
	base, maxDelay time.Duration
	// sleep waits for d unless ctx ends first; nil uses a timer.
	sleep func(ctx context.Context, d time.Duration) error
}

func defaultRetrier() retrier {
	return retrier{attempts: 6, base: time.Second, maxDelay: 32 * time.Second}
}

// do runs fn until it succeeds, fails for a reason other than a rate limit
// (or a server error when idempotent), or runs out of attempts.
func (r retrier) do(ctx context.Context, idempotent bool, fn func() error) error {
	delay := r.base
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || attempt >= r.attempts || !retryable(err, idempotent) {
			return mapAuthError(err)
		}
		// Up to a second of jitter spreads clients that failed together.
		wait := delay + time.Duration(rand.Int64N(int64(time.Second))) // #nosec G404 -- jitter, not a secret
		if err := r.wait(ctx, wait); err != nil {
			return err
		}
		delay = min(delay*2, r.maxDelay)
	}
}

func (r retrier) wait(ctx context.Context, d time.Duration) error {
	if r.sleep != nil {
		return r.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryable reports a rate limit, or a server error when the request is safe to send twice.
func retryable(err error, idempotent bool) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	switch {
	case apiErr.Code == http.StatusTooManyRequests:
		return true
	case apiErr.Code == http.StatusForbidden:
		for _, e := range apiErr.Errors {
			if e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded" {
				return true
			}
		}
		return false
	case apiErr.Code >= 500:
		return idempotent
	}
	return false
}

// isNotFound reports Drive's 404.
func isNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}
