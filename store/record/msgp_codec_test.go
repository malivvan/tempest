package record

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type codecFixture struct {
	ID   int       `tempest:"id,increment"`
	Name string    `json:"display_name"`
	Age  int       `json:"age"`
	At   time.Time `json:"at"`
	Tags []string  `json:"tags,omitempty"`
}

func (codecFixture) TempestBucketName() string { return "codec_fixtures" }

// TestMsgpCodecRoundTrip pins the default encoding: a value survives Marshal and
// Unmarshal, the recorded name is "msgp", and the bytes are not JSON.
func TestMsgpCodecRoundTrip(t *testing.T) {
	in := codecFixture{ID: 7, Name: "alice", Age: 30, At: time.Unix(1700000000, 0).UTC(), Tags: []string{"a", "b"}}

	raw, err := MsgpCodec.Marshal(&in)
	require.NoError(t, err)
	require.NotEqual(t, byte('{'), raw[0], "the default encoding must not be JSON")
	require.Equal(t, "msgp", MsgpCodec.Name())

	var out codecFixture
	require.NoError(t, MsgpCodec.Unmarshal(raw, &out))
	require.Equal(t, in.ID, out.ID)
	require.Equal(t, in.Name, out.Name)
	require.Equal(t, in.Age, out.Age)
	require.Equal(t, in.Tags, out.Tags)
	// time.Time is compared by instant: the decoded value carries no cached
	// zone data, so a struct comparison would fail on unexported fields.
	require.True(t, in.At.Equal(out.At), "At = %v, want %v", out.At, in.At)
}

// TestMsgpCodecUsesJSONTagName pins the tag fallback: with no msgpack tag, the
// json tag names the field on the wire.
func TestMsgpCodecUsesJSONTagName(t *testing.T) {
	raw, err := MsgpCodec.Marshal(&codecFixture{Name: "alice", Age: 30})
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, MsgpCodec.Unmarshal(raw, &decoded))
	require.Contains(t, decoded, "display_name")
	require.NotContains(t, decoded, "Name")
}

// TestMsgpCodecProjection decodes only the requested field, by Go name or by
// encoded key.
func TestMsgpCodecProjection(t *testing.T) {
	raw, err := MsgpCodec.Marshal(&codecFixture{ID: 1, Name: "alice", Age: 30})
	require.NoError(t, err)

	projected, ok := MsgpCodec.(ProjectedCodec)
	require.True(t, ok, "the default codec must support projection")

	for _, field := range []string{"Name", "display_name"} {
		var out codecFixture
		require.NoError(t, projected.UnmarshalProjected(raw, []string{field}, &out))
		require.Equal(t, "alice", out.Name, "projection by %q", field)
		require.Zero(t, out.Age, "unprojected fields stay zero")
		require.Zero(t, out.ID, "unprojected fields stay zero")
	}

	var out codecFixture
	err = projected.UnmarshalProjected(raw, []string{"does_not_exist"}, &out)
	require.Error(t, err)
}

// customCodec is a caller-supplied Codec: the default is replaceable, and the
// name it reports is what the store records.
type customCodec struct{}

func (customCodec) Marshal(v any) ([]byte, error) { return MsgpCodec.Marshal(v) }
func (customCodec) Unmarshal(b []byte, v any) error {
	return MsgpCodec.Unmarshal(b, v)
}
func (customCodec) Name() string { return "custom" }

func TestCustomCodecReplacesDefault(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "custom.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })

	st, err := Open(ctx, bdb, Config{Codec: customCodec{}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.Equal(t, "custom", st.Node.Codec().Name())

	require.NoError(t, st.Save(ctx, &codecFixture{ID: 1, Name: "alice"}))
	var got codecFixture
	require.NoError(t, st.One(ctx, "ID", 1, &got))
	require.Equal(t, "alice", got.Name)

	// The bucket records the caller's codec name, so a store that binds the same
	// entity to the default encoding fails closed instead of decoding the bytes
	// wrongly.
	fresh, err := Open(ctx, bdb, Config{Codec: MsgpCodec})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	require.ErrorIs(t, fresh.Init(ctx, &codecFixture{}), ErrDifferentCodec)
}
