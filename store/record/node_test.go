package record

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNode(t *testing.T) {
	db, cleanup := createDB(t, testRoot("a"))
	defer cleanup()

	n1 := db.From("b", "c")
	node1, ok := n1.(*node)
	require.True(t, ok)
	require.Equal(t, db, node1.s)
	require.NotEqual(t, db.Node, n1)
	require.Equal(t, bpath("a"), db.Node.(*node).root)
	require.Equal(t, bpath("a", "b", "c"), node1.root)
	n2 := n1.From("d", "e")
	node2, ok := n2.(*node)
	require.True(t, ok)
	require.Equal(t, bpath("a", "b", "c", "d", "e"), node2.root)
}

func TestNodeWithTransaction(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()

	ctx := context.Background()

	var user User
	db.bolt.Update(func(tx *bolt.Tx) error {
		dbx := db.Node.(*node).withTransaction(tx)
		err := dbx.Save(ctx, &User{ID: 10, Name: "John"})
		require.NoError(t, err)
		err = dbx.One(ctx, "ID", 10, &user)
		require.NoError(t, err)
		require.Equal(t, "John", user.Name)
		return nil
	})

	err := db.One(ctx, "ID", 10, &user)
	require.NoError(t, err)
}

func TestNodeWithCodec(t *testing.T) {
	t.Run("Inheritance", func(t *testing.T) {
		db, cleanup := createDB(t)
		defer cleanup()

		n := db.From("a").(*node)
		require.Nil(t, n.ser.hook)
		n = n.From("b", "c", "d").(*node)
		require.Nil(t, n.ser.hook)
		n = withCodec(db, altCodec).(*node)
		n = n.From("e").(*node)
		require.Equal(t, altCodec, n.ser.hook)
		o := withCodec(n.From("f"), testFallbackCodec).(*node)
		require.Equal(t, altCodec, n.ser.hook)
		require.Equal(t, testFallbackCodec, o.ser.hook)
	})

	t.Run("CodecCall", func(t *testing.T) {
		db, cleanup := createDB(t)
		defer cleanup()

		ctx := context.Background()

		type User struct {
			ID   int
			Name string `tempest:"index"`
		}

		requireBytesEqual := func(raw []byte, expected interface{}) {
			var u User
			err := altCodec.Unmarshal(raw, &u)
			require.NoError(t, err)
			require.Equal(t, expected, u)
		}

		n := withCodec(db.From("a"), altCodec)
		err := n.Set(ctx, "gobBucket", "key", &User{ID: 10, Name: "John"})
		require.NoError(t, err)
		b, err := n.GetBytes(ctx, "gobBucket", "key")
		require.NoError(t, err)
		requireBytesEqual(b, User{ID: 10, Name: "John"})

		id, err := toBytes(10, n.(*node).ser)
		require.NoError(t, err)

		err = n.Save(ctx, &User{ID: 10, Name: "John"})
		require.NoError(t, err)
		b, err = n.GetBytes(ctx, "User", id)
		require.NoError(t, err)
		requireBytesEqual(b, User{ID: 10, Name: "John"})

		err = n.Update(ctx, &User{ID: 10, Name: "Jack"})
		require.NoError(t, err)
		b, err = n.GetBytes(ctx, "User", id)
		require.NoError(t, err)
		requireBytesEqual(b, User{ID: 10, Name: "Jack"})

		err = n.UpdateField(ctx, &User{ID: 10}, "Name", "John")
		require.NoError(t, err)
		b, err = n.GetBytes(ctx, "User", id)
		require.NoError(t, err)
		requireBytesEqual(b, User{ID: 10, Name: "John"})

		var users []User
		err = n.Find(ctx, "Name", "John", &users)
		require.NoError(t, err)

		var user User
		err = n.One(ctx, "Name", "John", &user)
		require.NoError(t, err)

		err = n.AllByIndex(ctx, "Name", &users)
		require.NoError(t, err)

		err = n.All(ctx, &users)
		require.NoError(t, err)

		err = n.Range(ctx, "Name", "J", "K", &users)
		require.NoError(t, err)

		err = n.Prefix(ctx, "Name", "J", &users)
		require.NoError(t, err)

		_, err = n.Count(ctx, new(User))
		require.NoError(t, err)

		err = n.Select().Find(ctx, &users)
		require.NoError(t, err)
	})
}

// testOpenOption configures createDB. It mirrors the removed Open options for
// test convenience only.
type testOpenOption func(*testOpenOptions)

type testOpenOptions struct {
	root        []string
	codec       testCodecAPI
	mode        os.FileMode
	boltOptions *bolt.Options
}

// testRoot selects a root bucket path for tests. The whole path is passed to
// Open through Config.Root.
func testRoot(root ...string) testOpenOption {
	path := append([]string(nil), root...)
	return func(opts *testOpenOptions) {
		opts.root = append([]string(nil), path...)
	}
}

// testSerializerOption selects the serializers for tests.
func testSerializerOption(c testCodecAPI) testOpenOption {
	return func(opts *testOpenOptions) {
		opts.codec = c
	}
}

func defaultTestOpenOptions() testOpenOptions {
	return testOpenOptions{
		mode:        0600,
		boltOptions: &bolt.Options{Timeout: time.Second},
	}
}

// testUser is used in external-package consumer tests.
type testUser struct {
	ID   int    `tempest:"id"`
	Name string `tempest:"index"`
}

// TestNode_ConsumerCanUseNode verifies that an external consumer can declare
// and use a Node.
func TestNode_ConsumerCanUseNode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tempest.db")
	bDB, err := bolt.Open(path, 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, bDB.Close())
	})

	db, err := Open(context.Background(), bDB, Config{Serializers: serializerSetWithHook(altCodec)})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	ctx := context.Background()

	// Exercise Node interface: From, Bucket, testCodecAPI, withTestCodec.
	var n Node = db.From("tenant", "ns")
	require.Equal(t, []string{"tenant", "ns"}, n.Bucket())

	n2 := n.From("child")
	require.Equal(t, []string{"tenant", "ns", "child"}, n2.Bucket())

	require.Equal(t, altCodec, codecOf(n))

	nWithCodec := withCodec(n, altCodec)
	require.Equal(t, altCodec, codecOf(nWithCodec))

	// Perform a public operation through the Node.
	err = n.Save(ctx, &testUser{ID: 1, Name: "test"})
	require.NoError(t, err)

	// Read back using the same nested node.
	var result testUser
	err = n.One(ctx, "ID", 1, &result)
	require.NoError(t, err)
	require.Equal(t, "test", result.Name)
}

// ---------------------------------------------------------------------------
// Reflection helpers
// ---------------------------------------------------------------------------

// containsBboltType recursively checks whether typ contains a type from bboltPkg.
func containsBboltType(typ reflect.Type, bboltPkg string) bool {
	seen := make(map[reflect.Type]bool)
	var visit func(reflect.Type) bool
	visit = func(typ reflect.Type) bool {
		if typ == nil || seen[typ] {
			return false
		}
		seen[typ] = true
		if typ.PkgPath() == bboltPkg {
			return true
		}
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
			return visit(typ.Elem())
		case reflect.Map:
			return visit(typ.Key()) || visit(typ.Elem())
		case reflect.Func:
			for i := 0; i < typ.NumIn(); i++ {
				if visit(typ.In(i)) {
					return true
				}
			}
			for i := 0; i < typ.NumOut(); i++ {
				if visit(typ.Out(i)) {
					return true
				}
			}
		case reflect.Interface:
			for i := 0; i < typ.NumMethod(); i++ {
				if visit(typ.Method(i).Type) {
					return true
				}
			}
		case reflect.Struct:
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				// Unexported fields are not part of the public surface. An
				// anonymous unexported field still promotes its exported
				// fields, so it is inspected.
				if !f.IsExported() && !f.Anonymous {
					continue
				}
				if visit(f.Type) {
					return true
				}
			}
		}
		return false
	}
	return visit(typ)
}

// TestNodeInterface_NoBboltExposure uses reflection on the public Node interface
// to prove that no method parameter or return type exposes a bbolt type.
func TestNodeInterface_NoBboltExposure(t *testing.T) {
	iface := reflect.TypeOf((*Node)(nil)).Elem()

	bboltPkg := "go.etcd.io/bbolt"

	forbiddenMethods := map[string]bool{
		"Begin":                   true,
		"Commit":                  true,
		"Rollback":                true,
		"WithTransaction":         true,
		"GetBucket":               true,
		"CreateBucketIfNotExists": true,
	}

	for i := 0; i < iface.NumMethod(); i++ {
		m := iface.Method(i)

		// Assert no forbidden method names.
		require.False(t, forbiddenMethods[m.Name],
			"forbidden method %q found in Node interface", m.Name)

		// Inspect parameters for bbolt types.
		for j := 0; j < m.Type.NumIn(); j++ {
			paramType := m.Type.In(j)
			require.False(t, containsBboltType(paramType, bboltPkg),
				"method %q parameter %d exposes bbolt type %v", m.Name, j, paramType)
		}

		// Inspect return types for bbolt types.
		for j := 0; j < m.Type.NumOut(); j++ {
			outType := m.Type.Out(j)
			require.False(t, containsBboltType(outType, bboltPkg),
				"method %q return %d exposes bbolt type %v", m.Name, j, outType)
		}
	}
}

// TestDBInterface_NoBboltExposure uses reflection on the Store type to prove:
// - Store has no exported field named Bolt;
// - Store has no exported field recursively containing a bbolt type;
// - no method returns a bbolt type.
func TestDBInterface_NoBboltExposure(t *testing.T) {
	dbType := reflect.TypeOf((*Store)(nil)).Elem()
	dbPtrType := reflect.TypeOf((*Store)(nil))
	bboltPkg := "go.etcd.io/bbolt"

	// Store has no exported field named Bolt.
	for i := 0; i < dbType.NumField(); i++ {
		f := dbType.Field(i)
		// Only check exported (public) fields.
		if !f.IsExported() {
			continue
		}
		require.NotEqual(t, "Bolt", f.Name,
			"Store must not have an exported field named Bolt (found %q)", f.Name)

		// Store has no exported field whose type exposes a bbolt type.
		require.False(t, containsBboltType(f.Type, bboltPkg),
			"Store field %q exposes bbolt type %v", f.Name, f.Type)
	}

	// No method on *Store exposes a bbolt type.
	for i := 0; i < dbPtrType.NumMethod(); i++ {
		m := dbPtrType.Method(i)
		for j := 0; j < m.Type.NumOut(); j++ {
			outType := m.Type.Out(j)
			require.False(t, containsBboltType(outType, bboltPkg),
				"Store method %q return %d exposes bbolt type %v", m.Name, j, outType)
		}
	}
}
