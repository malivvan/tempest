package fstree

import (
	"encoding/binary"
	"errors"
	"fmt"

	bolt "go.etcd.io/bbolt"
)

// contentLayoutKey is the state-bucket record that says where a filesystem's
// content lives. It sits next to the format version, so the layout travels with
// the filesystem it describes.
const contentLayoutKey = "contentTargets"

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

// ErrContentOutsourced reports an operation the store cannot perform while
// content lives outside the database, such as re-keying: the objects are sealed
// before they reach the target, so a rotation here would leave them behind.
var ErrContentOutsourced = errors.New("fstree: filesystem outsources its content")

// refuseOutsourcedRotation fails a rotation when any filesystem stores its
// content outside the database. Refusing is the safe choice: rotating anyway
// would re-key the database and strand the target objects under the old key.
func (s *Store) refuseOutsourcedRotation() error {
	names, err := s.FileSystems()
	if err != nil {
		return err
	}
	for _, name := range names {
		fs, err := newFSReadOnly(s.db, s.bucketPath(name), s.encState(), s.obs)
		if err != nil {
			return err
		}
		raw, err := fs.readContentLayout()
		if err != nil {
			return err
		}
		if raw != nil {
			return fmt.Errorf("%w: filesystem %q; re-key the target separately before rotating", ErrContentOutsourced, name)
		}
	}
	return nil
}
