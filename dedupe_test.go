package tempest

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest/store/object"
)

func repeatedContent() string {
	return strings.Repeat("tempest compression payload that repeats; ", 200)
}

func TestOpenWithDedupe(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tempest.db")

	opts := testOptions("pw")
	opts.Dedupe = Dedupe{FSTree: true, Objects: true}
	s, err := Open(ctx, path, 0o600, opts)
	require.NoError(t, err)

	fsys, err := s.Fstree().Open("data")
	require.NoError(t, err)
	for _, name := range []string{"/a.txt", "/b.txt"} {
		f, err := fsys.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(repeatedContent()))
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	for _, key := range []string{"a", "b"} {
		_, err = s.Objects().Put(ctx, "tenant", key, strings.NewReader(repeatedContent()), int64(len(repeatedContent())), "")
		require.NoError(t, err)
	}
	require.NoError(t, s.Close())

	// The matching configuration reopens and reads every duplicate.
	s, err = Open(ctx, path, 0o600, opts)
	require.NoError(t, err)
	fsys, err = s.Fstree().Open("data")
	require.NoError(t, err)
	for _, name := range []string{"/a.txt", "/b.txt"} {
		data, err := fsys.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, repeatedContent(), string(data))
	}
	for _, key := range []string{"a", "b"} {
		data, err := s.Objects().ReadAll(ctx, "tenant", key)
		require.NoError(t, err)
		require.Equal(t, repeatedContent(), string(data))
	}
	require.NoError(t, s.Close())

	// Dropping the object dedupe setting fails closed on the persisted mode.
	_, err = Open(ctx, path, 0o600, testOptions("pw"))
	require.ErrorIs(t, err, object.ErrWrongMode)
}

func TestDedupeFilesRequiresEncryptedFiles(t *testing.T) {
	ctx := context.Background()
	opts := testOptions("pw")
	opts.Encrypt = EncryptNone
	opts.Dedupe = Dedupe{FSTree: true}
	_, err := Open(ctx, filepath.Join(t.TempDir(), "tempest.db"), 0o600, opts)
	require.True(t, errors.Is(err, ErrInvalidOptions), "want ErrInvalidOptions, got %v", err)
}
