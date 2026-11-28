package gdrive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// fakeDrive serves canned responses and records what the client sent.
type fakeDrive struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	handle   func(w http.ResponseWriter, r *http.Request, n int)
}

func newFakeClient(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, n int)) (*sdkClient, *fakeDrive) {
	t.Helper()
	fd := &fakeDrive{handle: handle}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fd.mu.Lock()
		fd.requests = append(fd.requests, r)
		fd.bodies = append(fd.bodies, string(b))
		n := len(fd.requests)
		fd.mu.Unlock()
		fd.handle(w, r, n)
	}))
	t.Cleanup(srv.Close)
	svc, err := drive.NewService(context.Background(), option.WithEndpoint(srv.URL+"/drive/v3/"), option.WithoutAuthentication(), option.WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	r := defaultRetrier()
	r.sleep = func(context.Context, time.Duration) error { return nil }
	return &sdkClient{svc: svc, retry: r}, fd
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestSDKClientList(t *testing.T) {
	c, fd := newFakeClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n == 1 {
			writeJSON(w, map[string]any{"nextPageToken": "t2", "files": []map[string]string{{"id": "a", "name": "it's"}}})
			return
		}
		writeJSON(w, map[string]any{"files": []map[string]string{{"id": "b", "name": "it's"}}})
	})
	files, err := c.list(context.Background(), "parent", `it's`, 0)
	require.NoError(t, err)
	require.Len(t, files, 2)

	require.Len(t, fd.requests, 2)
	q := fd.requests[0].URL.Query()
	require.Equal(t, `'parent' in parents and trashed = false and name = 'it\'s'`, q.Get("q"))
	require.Equal(t, "true", q.Get("supportsAllDrives"))
	require.Equal(t, "true", q.Get("includeItemsFromAllDrives"))
	require.Equal(t, "1000", q.Get("pageSize"))
	require.Empty(t, q.Get("orderBy"))
	require.Equal(t, "t2", fd.requests[1].URL.Query().Get("pageToken"))
}

func TestSDKClientListSharedDrive(t *testing.T) {
	c, fd := newFakeClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		writeJSON(w, map[string]any{"files": []any{}})
	})
	c.driveID = "shared"
	_, err := c.list(context.Background(), "parent", "", 1)
	require.NoError(t, err)
	q := fd.requests[0].URL.Query()
	require.Equal(t, "drive", q.Get("corpora"))
	require.Equal(t, "shared", q.Get("driveId"))
	require.Equal(t, "1", q.Get("pageSize"))
}

func TestSDKClientDownloadRange(t *testing.T) {
	testCases := []struct {
		caseName       string
		offset, length int64
		wantRange      string
	}{
		{caseName: "whole", offset: 0, length: -1},
		{caseName: "range", offset: 2, length: 3, wantRange: "bytes=2-4"},
		{caseName: "to the end", offset: 5, length: -1, wantRange: "bytes=5-"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, fd := newFakeClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
				_, _ = w.Write([]byte("body"))
			})
			rc, err := c.download(context.Background(), "fid", tc.offset, tc.length)
			require.NoError(t, err)
			_ = rc.Close()
			r := fd.requests[0]
			require.Equal(t, "media", r.URL.Query().Get("alt"))
			require.True(t, strings.HasSuffix(r.URL.Path, "/files/fid"), r.URL.Path)
			require.Equal(t, tc.wantRange, r.Header.Get("Range"))
		})
	}
}

func TestSDKClientRemove(t *testing.T) {
	testCases := []struct {
		caseName   string
		permanent  bool
		wantMethod string
		wantBody   string
	}{
		{caseName: "trash", wantMethod: http.MethodPatch, wantBody: `{"trashed":true}`},
		{caseName: "permanent", permanent: true, wantMethod: http.MethodDelete},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, fd := newFakeClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				writeJSON(w, map[string]string{"id": "fid"})
			})
			require.NoError(t, c.remove(context.Background(), "fid", tc.permanent))
			require.Equal(t, tc.wantMethod, fd.requests[0].Method)
			if tc.wantBody != "" {
				require.JSONEq(t, tc.wantBody, fd.bodies[0])
			}
		})
	}
}

func TestSDKClientRetriesRateLimit(t *testing.T) {
	c, fd := newFakeClient(t, func(w http.ResponseWriter, r *http.Request, n int) {
		if n < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			writeJSON(w, map[string]any{"error": map[string]any{"code": 429, "message": "Rate limit exceeded"}})
			return
		}
		writeJSON(w, map[string]string{"id": "fid", "mimeType": folderMimeType})
	})
	f, err := c.get(context.Background(), "fid")
	require.NoError(t, err)
	require.Equal(t, "fid", f.Id)
	require.Len(t, fd.requests, 3)
}

func TestRetryable(t *testing.T) {
	rateLimit := &googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "userRateLimitExceeded"}}}
	testCases := []struct {
		caseName   string
		err        error
		idempotent bool
		want       bool
	}{
		{caseName: "429", err: &googleapi.Error{Code: http.StatusTooManyRequests}, want: true},
		{caseName: "403 rate limit", err: rateLimit, want: true},
		{caseName: "403 rate limit wrapped", err: errors.Join(errors.New("x"), rateLimit), want: true},
		{caseName: "403 permission", err: &googleapi.Error{Code: http.StatusForbidden, Errors: []googleapi.ErrorItem{{Reason: "insufficientFilePermissions"}}}},
		{caseName: "503 idempotent", err: &googleapi.Error{Code: http.StatusServiceUnavailable}, idempotent: true, want: true},
		{caseName: "503 create", err: &googleapi.Error{Code: http.StatusServiceUnavailable}},
		{caseName: "404", err: &googleapi.Error{Code: http.StatusNotFound}, idempotent: true},
		{caseName: "not an API error", err: errors.New("x"), idempotent: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			require.Equal(t, tc.want, retryable(tc.err, tc.idempotent))
		})
	}
}

func TestRetrierBacksOff(t *testing.T) {
	var waits []time.Duration
	r := retrier{attempts: 4, base: time.Second, maxDelay: 2 * time.Second, sleep: func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}}
	calls := 0
	err := r.do(context.Background(), true, func() error {
		calls++
		return &googleapi.Error{Code: http.StatusTooManyRequests}
	})
	require.Error(t, err)
	require.Equal(t, 4, calls)
	require.Len(t, waits, 3)
	// Doubling from base, truncated at maxDelay, each with under a second of jitter.
	for i, floor := range []time.Duration{time.Second, 2 * time.Second, 2 * time.Second} {
		require.GreaterOrEqual(t, waits[i], floor)
		require.Less(t, waits[i], floor+time.Second)
	}
}

func TestRetrierStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := retrier{attempts: 5, base: time.Hour, maxDelay: time.Hour}
	calls := 0
	err := r.do(ctx, true, func() error {
		calls++
		return &googleapi.Error{Code: http.StatusTooManyRequests}
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}

func TestEscapeQuery(t *testing.T) {
	require.Equal(t, `a\'b\\c`, escapeQuery(`a'b\c`))
}

func TestMapAuthError(t *testing.T) {
	expired := &auth.Error{Body: []byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)}
	testCases := []struct {
		caseName string
		err      error
		want     bool
	}{
		{caseName: "expired, through the transport", err: &url.Error{Op: "Get", URL: "https://www.googleapis.com/drive/v3/files", Err: expired}, want: true},
		{caseName: "another token error", err: &auth.Error{Body: []byte(`{"error":"invalid_client"}`)}},
		{caseName: "an API error", err: &googleapi.Error{Code: http.StatusForbidden}},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			got := mapAuthError(tc.err)
			require.Equal(t, tc.want, errors.Is(got, ErrSignInExpired))
			require.ErrorIs(t, got, tc.err)
		})
	}
	require.NoError(t, mapAuthError(nil))
}
