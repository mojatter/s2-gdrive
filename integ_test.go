package gdrive

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/mojatter/s2"
	"github.com/mojatter/s2/s2test"
	"github.com/stretchr/testify/require"
)

// Environment for the tests against a real Drive folder; they skip when S2_GDRIVE_TEST_ROOT is unset.
const (
	// envTestRoot is the ID of a folder the credential may write to; each run works in a new subfolder of it.
	envTestRoot = "S2_GDRIVE_TEST_ROOT"
	// envTestExtra is the Config as JSON, such as {"credentials_file":"/path/key.json"}; empty uses Application Default Credentials.
	envTestExtra = "S2_GDRIVE_TEST_EXTRA"
)

// newIntegStorage opens a storage in a subfolder of its own and removes it when the test ends.
func newIntegStorage(t *testing.T) s2.Storage {
	t.Helper()
	root := os.Getenv(envTestRoot)
	if root == "" {
		t.Skipf("%s is not set", envTestRoot)
	}
	ctx := context.Background()
	run := fmt.Sprintf("s2-gdrive-integ-%d", time.Now().UnixNano())
	strg, err := s2.NewStorage(ctx, s2.Config{Type: Type, Root: root + "/" + run, Extra: json.RawMessage(os.Getenv(envTestExtra))})
	require.NoError(t, err)
	t.Cleanup(func() {
		parent, err := s2.NewStorage(ctx, s2.Config{Type: Type, Root: root, Extra: json.RawMessage(os.Getenv(envTestExtra))})
		if err == nil {
			err = parent.DeleteRecursive(ctx, run+"/")
		}
		if err != nil {
			t.Logf("cleanup of %s failed: %v", run, err)
		}
	})
	return strg
}

func TestIntegS2Test(t *testing.T) {
	ctx := context.Background()
	strg := newIntegStorage(t)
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
		{caseName: "Count", run: func(s s2.Storage) error { return s2test.TestStorageCount(ctx, s) }},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			sub, err := strg.Sub(ctx, tc.caseName)
			require.NoError(t, err)
			require.NoError(t, tc.run(sub))
		})
	}
}

// TestIntegNameCase records whether Drive's name term ignores case; lookups filter by exact name either way.
func TestIntegNameCase(t *testing.T) {
	ctx := context.Background()
	strg := newIntegStorage(t).(*storage)
	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("case.txt", []byte("lower"))))
	chain, ok, err := strg.walk(ctx, strg.segs(""))
	require.NoError(t, err)
	require.True(t, ok)
	found, err := strg.client.list(ctx, strg.parentID(chain), "CASE.txt", 0)
	require.NoError(t, err)
	t.Logf("name = 'CASE.txt' matched %d file(s) named case.txt; case-insensitive: %v", len(found), len(found) > 0)

	require.NoError(t, strg.Put(ctx, s2.NewObjectBytes("CASE.txt", []byte("upper"))))
	for name, want := range map[string]string{"case.txt": "lower", "CASE.txt": "upper"} {
		got, err := strg.Get(ctx, name)
		require.NoError(t, err)
		body, err := readAll(got)
		require.NoError(t, err)
		require.Equal(t, want, body)
	}
}

func readAll(obj s2.Object) (string, error) {
	rc, err := obj.Open()
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()

	b, err := io.ReadAll(rc)
	return string(b), err
}
