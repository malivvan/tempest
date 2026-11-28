package fstree

import (
	"context"
	"fmt"
	"os"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// contentRekey records one filesystem whose outsourced content was copied under
// a new generation. The generation and the database keys are flipped together
// afterwards, so the previous generation stays readable until that commit.
type contentRekey struct {
	name    string
	target  ContentFS
	oldGen  string
	gen     string
	inos    []uint64
	tracked *FS
}

// rekeyOutsourcedContent copies every outsourced content object under the next
// generation, sealed with next. Neither the live generation nor the database is
// touched, so a failure or a crash at any point leaves the filesystem readable
// under its current key: the new generation is written beside the old one and
// only the commit below makes it live.
func (s *Store) rekeyOutsourcedContent(ctx context.Context, next *encState) ([]contentRekey, error) {
	names, err := s.FileSystems()
	if err != nil {
		return nil, err
	}
	old := s.encState()
	var out []contentRekey
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, outsourced, err := s.contentRekeyFor(ctx, name, old, next)
		if err != nil {
			return nil, err
		}
		if outsourced {
			out = append(out, entry)
		}
	}
	return out, nil
}

// contentRekeyFor re-keys one filesystem and reports whether it outsources its
// content at all. A filesystem that keeps its content in bbolt is skipped.
func (s *Store) contentRekeyFor(ctx context.Context, name string, old, next *encState) (contentRekey, bool, error) {
	tracked := s.trackedFS(name)

	fs, err := newFSReadOnly(s.db, s.bucketPath(name), old, s.obs)
	if err != nil {
		return contentRekey{}, false, err
	}
	raw, err := fs.readContentLayout()
	if err != nil {
		return contentRekey{}, false, err
	}
	oldGen, err := fs.readContentGen()
	if err != nil {
		return contentRekey{}, false, err
	}

	var target ContentFS
	switch {
	case tracked != nil && tracked.contentFS != nil:
		// A caller-supplied backend has no stored layout, so the live wrapper is
		// the only way to reach it.
		target = tracked.contentFS
	case raw != nil:
		cfg, err := DecodeContentConfig(raw)
		if err != nil {
			return contentRekey{}, false, fmt.Errorf("fstree: %s: %w", name, err)
		}
		content, err := cfg.ContentFS()
		if err != nil {
			return contentRekey{}, false, fmt.Errorf("fstree: %s: %w", name, err)
		}
		target = content
	default:
		return contentRekey{}, false, nil
	}

	inos, err := s.contentInodes(name, old)
	if err != nil {
		return contentRekey{}, false, err
	}
	if len(inos) == 0 {
		return contentRekey{}, false, nil
	}

	gen, err := nextContentGen(oldGen)
	if err != nil {
		return contentRekey{}, false, fmt.Errorf("fstree: %s: %w", name, err)
	}

	written := make([]uint64, 0, len(inos))
	for _, ino := range inos {
		if err := ctx.Err(); err != nil {
			return contentRekey{}, false, err
		}
		sealed, err := target.ReadFile(contentPathIn(oldGen, ino))
		if err != nil {
			if os.IsNotExist(err) {
				// Symlinks and sparse holes have no object of their own.
				continue
			}
			return contentRekey{}, false, fmt.Errorf("fstree: %s: read content for inode %d: %w", name, ino, err)
		}
		plain, err := old.openContent(sealed)
		if err != nil {
			return contentRekey{}, false, fmt.Errorf("fstree: %s: content for inode %d: %w", name, ino, err)
		}
		resealed, err := next.sealContent(plain)
		if err != nil {
			return contentRekey{}, false, err
		}
		if err := target.WriteFile(contentPathIn(gen, ino), resealed, 0o644); err != nil {
			return contentRekey{}, false, fmt.Errorf("fstree: %s: write content for inode %d: %w", name, ino, err)
		}
		written = append(written, ino)
	}
	if len(written) == 0 {
		return contentRekey{}, false, nil
	}
	return contentRekey{name: name, target: target, oldGen: oldGen, gen: gen, inos: written, tracked: tracked}, true, nil
}

// contentInodes lists the inodes that may own an object in a content target.
// Directories never do, and a symlink or a sparse hole has no object, which the
// caller discovers by reading it.
func (s *Store) contentInodes(name string, enc *encState) ([]uint64, error) {
	var inos []uint64
	err := s.view(func(tx *bolt.Tx) error {
		bb, err := openBucket(tx, s.bucketPath(name))
		if err != nil {
			return err
		}
		b := newFsBucket(bb)
		if b == nil {
			return os.ErrNotExist
		}
		b.enc = enc
		keys, err := crypto.KeysOf(b.inodes)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if len(key) != 8 {
				continue
			}
			node := new(iNode)
			if err := b.decodeNode(b2i(key), node); err != nil {
				return err
			}
			if node.IsDir() {
				continue
			}
			inos = append(inos, node.Ino)
		}
		return nil
	})
	return inos, err
}

// commitContentGen writes the live generation of one filesystem inside the
// rotation transaction, so the generation and the re-keyed values take effect
// together.
func commitContentGen(tx *bolt.Tx, bucketPath, gen string) error {
	bb, err := openBucket(tx, bucketPath)
	if err != nil {
		return err
	}
	if bb == nil {
		return fmt.Errorf("%w: filesystem bucket missing", ErrInvalidConfig)
	}
	b := newFsBucket(bb)
	if b == nil {
		return fmt.Errorf("%w: filesystem bucket missing", ErrInvalidConfig)
	}
	return b.state.Put([]byte(contentGenKey), []byte(gen))
}

// adoptContentGen installs the new generation on the live wrappers and drops the
// previous one. Removing an old generation is best effort: the new generation is
// already live and the database already points at it, so a leftover object is
// unreferenced garbage rather than a correctness problem. A later rotation
// rewrites the same paths.
func (s *Store) adoptContentGen(ctx context.Context, rekeys []contentRekey) {
	for _, r := range rekeys {
		if r.tracked != nil {
			r.tracked.contentGen.Store(r.gen)
		}
	}
	for _, r := range rekeys {
		for _, ino := range r.inos {
			if ctx.Err() != nil {
				return
			}
			_ = r.target.Remove(contentPathIn(r.oldGen, ino))
		}
	}
}
