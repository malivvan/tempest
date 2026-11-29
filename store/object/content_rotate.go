package object

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/malivvan/tempest/internal/compress"
	bolt "go.etcd.io/bbolt"
)

// contentGenKey is the plaintext record naming the live generation of the
// outsourced content tree. It sits next to the content-target layout, so a
// rotation can never overwrite the generation the records still point at.
const contentGenKey = "__content_gen__"

// contentRecordKey identifies one object record.
type contentRecordKey struct {
	bucket string
	key    string
}

// contentRekey is one object whose bytes moved to a new generation.
type contentRekey struct {
	record     contentRecordKey
	oldKey     string
	newKey     string
	generation string
}

// nextContentGen names the generation a rotation writes beside the live one.
func nextContentGen(gen string) (string, error) {
	if gen == "" {
		return "g1", nil
	}
	if !strings.HasPrefix(gen, "g") {
		return "", fmt.Errorf("%w: unknown content generation %q", ErrInvalidConfig, gen)
	}
	n, err := strconv.ParseUint(gen[1:], 10, 64)
	if err != nil || n == 0 {
		return "", fmt.Errorf("%w: unknown content generation %q", ErrInvalidConfig, gen)
	}
	return "g" + strconv.FormatUint(n+1, 10), nil
}

// contentKeyInGen returns the target-side name of key inside generation gen. A
// previous generation prefix is replaced rather than nested, so repeated
// rotations do not grow the key.
func contentKeyInGen(gen, key string) string {
	trimmed := key
	if first, rest, ok := strings.Cut(key, "/"); ok && isContentGen(first) {
		trimmed = rest
	}
	if gen == "" {
		return trimmed
	}
	return path.Join(gen, trimmed)
}

// isContentGen reports whether name has the shape of a content generation.
func isContentGen(name string) bool {
	if len(name) < 2 || name[0] != 'g' {
		return false
	}
	_, err := strconv.ParseUint(name[1:], 10, 64)
	return err == nil
}

// rekeyContent copies every outsourced object under the next content
// generation, sealed with next, and returns the mapping the records have to
// adopt plus the generation to record. The live objects and the records are
// untouched, so a failure or a crash at any point leaves the store readable
// under its current key.
func (s *Store) rekeyContent(ctx context.Context, old, next *encState) ([]contentRekey, string, error) {
	if s.content == nil {
		return nil, "", nil
	}

	var (
		liveGen string
		rekeys  []contentRekey
	)
	err := s.db.View(func(tx *bolt.Tx) error {
		root := s.rootBucket(tx)
		if root == nil {
			return nil
		}
		liveGen = string(root.Get([]byte(contentGenKey)))

		r := &rotation{ctx: ctx, store: s, old: old}
		names, err := r.bucketNames(tx)
		if err != nil {
			return err
		}
		for _, name := range names {
			b := root.Bucket([]byte(name))
			if b == nil {
				continue
			}
			if err := b.ForEach(func(k, v []byte) error {
				if v == nil {
					return nil
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				var rec record
				if err := s.recordFromRaw(v, &rec); err != nil {
					return fmt.Errorf("object: bucket %q: decode %q: %w", name, k, err)
				}
				if rec.Content == "" {
					return nil
				}
				rekeys = append(rekeys, contentRekey{
					record: contentRecordKey{bucket: name, key: string(k)},
					oldKey: rec.Content,
				})
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if len(rekeys) == 0 {
		return nil, "", nil
	}

	gen, err := nextContentGen(liveGen)
	if err != nil {
		return nil, "", err
	}
	for i := range rekeys {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		r := &rekeys[i]
		data, err := s.content.getObject(r.oldKey)
		if err != nil {
			return nil, "", fmt.Errorf("object: read outsourced content %q: %w", r.oldKey, err)
		}
		plain, err := openContentWith(old, data)
		if err != nil {
			return nil, "", fmt.Errorf("object: outsourced content %q: %w", r.oldKey, err)
		}
		sealed, err := sealContentWith(next, plain)
		if err != nil {
			return nil, "", err
		}
		r.newKey = contentKeyInGen(gen, r.oldKey)
		r.generation = gen
		if err := s.content.putObject(r.newKey, sealed); err != nil {
			return nil, "", fmt.Errorf("object: write outsourced content %q: %w", r.newKey, err)
		}
	}
	return rekeys, gen, nil
}

// commitContentGen records the live generation inside the rotation transaction,
// so the generation and the record rewrite take effect together.
func (s *Store) commitContentGen(tx *bolt.Tx, gen string) error {
	root := s.rootBucket(tx)
	if root == nil {
		return fmt.Errorf("%w: missing root bucket", ErrWrongMode)
	}
	return root.Put([]byte(contentGenKey), []byte(gen))
}

// dropOldContent removes the superseded generation. The new one is already live
// and the records already point at it, so a leftover object is unreferenced
// garbage rather than a correctness problem, which is why this is best effort.
func (s *Store) dropOldContent(ctx context.Context, rekeys []contentRekey) {
	for _, r := range rekeys {
		if ctx.Err() != nil {
			return
		}
		_ = s.content.deleteObject(r.oldKey)
	}
}

// contentRewrite maps a record to the content key it must adopt.
func (s *Store) contentRewrite(rekeys []contentRekey) map[contentRecordKey]string {
	if len(rekeys) == 0 {
		return nil
	}
	out := make(map[contentRecordKey]string, len(rekeys))
	for _, r := range rekeys {
		out[r.record] = r.newKey
	}
	return out
}

// patchContent rewrites the Content field of a record plaintext. The value is
// passed through the store's compression envelope, so the rotation keeps the
// on-disk shape of a compressed record.
func patchContent(plain []byte, content string, old *encState) ([]byte, error) {
	raw, err := compress.Decode(nil, plain)
	if err != nil {
		return nil, err
	}
	var rec record
	if err := decodeRecord(raw, &rec); err != nil {
		return nil, fmt.Errorf("%w: decode record: %v", ErrIncompatibleVersion, err)
	}
	rec.Content = content
	patch, err := encodeRecord(rec)
	if err != nil {
		return nil, err
	}
	if old != nil && old.comp != nil {
		return old.comp.Encode(nil, patch)
	}
	return patch, nil
}
