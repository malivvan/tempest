package fstree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// contentLayoutKey is the state-bucket record that says where a filesystem's
// content lives. It sits next to the format version, so the layout travels with
// the filesystem it describes.
const contentLayoutKey = "contentTargets"

// contentGenKey is the state-bucket record naming the live generation of the
// external content tree. It is absent for a filesystem whose content has never
// been rotated, which keeps the original "/XX/XXXX" layout readable.
const contentGenKey = "contentGen"

// contentPath returns the target-side name for ino's content.
func (fs *FS) contentPath(ino uint64) string {
	gen, _ := fs.contentGen.Load().(string)
	return contentPathIn(gen, ino)
}

// contentPathIn returns the target-side name for ino's content in generation
// gen. An empty generation is the un-rotated layout, so a filesystem keeps its
// original paths until its first rotation.
func contentPathIn(gen string, ino uint64) string {
	base := inoToPath(ino)
	if gen == "" {
		return base
	}
	return path.Join("/", gen, base)
}

// nextContentGen names the generation a rotation writes beside the live one. The
// previous generation stays untouched until the rotation commits, so a failure
// or a crash leaves the filesystem readable under its current key.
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

// readContentGen returns the live generation recorded in state, if any.
func (fs *FS) readContentGen() (string, error) {
	var gen string
	err := fs.view(func(tx *bolt.Tx) error {
		b, err := fs.openFsBucket(tx)
		if err != nil || b == nil {
			return err
		}
		gen = string(b.state.Get([]byte(contentGenKey)))
		return nil
	})
	return gen, err
}

// FormatVersionOutsourced is written when a filesystem keeps its content outside
// bbolt. A build that does not know it refuses the open instead of reading every
// file as empty.
const FormatVersionOutsourced uint64 = 2

// readContentLayout returns the stored layout, if any.
func (fs *FS) readContentLayout() (raw []byte, err error) {
	err = fs.view(func(tx *bolt.Tx) error {
		b, err := fs.openFsBucket(tx)
		if err != nil || b == nil {
			return err
		}
		if value := b.state.Get([]byte(contentLayoutKey)); value != nil {
			raw = append([]byte(nil), value...)
		}
		return nil
	})
	return raw, err
}

// writeContentLayout stores the layout and raises the format revision in one
// transaction, so a filesystem never claims to be outsourced without saying
// where its content is.
func (fs *FS) writeContentLayout(cfg ContentConfig) error {
	raw, err := cfg.Encode()
	if err != nil {
		return err
	}
	return fs.update(func(tx *bolt.Tx) error {
		b, err := fs.openFsBucket(tx)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: filesystem bucket missing", ErrInvalidConfig)
		}
		if err := b.state.Put([]byte(contentLayoutKey), raw); err != nil {
			return err
		}
		var version [8]byte
		binary.BigEndian.PutUint64(version[:], FormatVersionOutsourced)
		return b.state.Put([]byte(formatVersionKey), version[:])
	})
}

// applyContentLayout restores the stored backend on an open. A filesystem that
// declares the outsourced revision without a layout is refused rather than
// served as empty, and a layout that cannot be rebuilt fails the open.
func (s *Store) applyContentLayout(fs *FS) error {
	raw, err := fs.readContentLayout()
	if err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	cfg, err := DecodeContentConfig(raw)
	if err != nil {
		return fmt.Errorf("fstree: content layout: %w", err)
	}
	content, err := cfg.ContentFS()
	if err != nil {
		return fmt.Errorf("fstree: content layout: %w", err)
	}
	fs.contentFS = content
	return nil
}

// OpenWithContentTargets creates or opens the named filesystem with its content
// outsourced to the configured targets. The layout is written into the
// filesystem itself, so a later Open restores it; passing a different layout for
// an already-outsourced filesystem fails with ErrInvalidConfig.
func (s *Store) OpenWithContentTargets(name string, cfg ContentConfig) (*FS, error) {
	if !cfg.Enabled() {
		return s.Open(name)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	filesystem, err := s.Open(name)
	if err != nil {
		return nil, err
	}

	raw, err := filesystem.readContentLayout()
	if err != nil {
		return nil, err
	}
	if raw == nil {
		if err := filesystem.writeContentLayout(cfg); err != nil {
			return nil, err
		}
	} else {
		stored, err := DecodeContentConfig(raw)
		if err != nil {
			return nil, fmt.Errorf("fstree: %s: %w", name, err)
		}
		if !sameConfig(stored, cfg) {
			return nil, fmt.Errorf("%w: filesystem %q already outsources content to a different layout", ErrInvalidConfig, name)
		}
	}

	content, err := cfg.ContentFS()
	if err != nil {
		return nil, err
	}
	filesystem.contentFS = content
	return filesystem, nil
}

// ErrContentLayoutMissing reports a filesystem that claims the outsourced
// revision but carries no layout record.
var ErrContentLayoutMissing = errors.New("fstree: filesystem is outsourced but has no content layout")
