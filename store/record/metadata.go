package record

import (
	"fmt"
	"reflect"

	bolt "go.etcd.io/bbolt"
)

const (
	metaSchema = "schema"
)

func newMeta(b *bolt.Bucket, n Node, fingerprint string) (*meta, error) {
	m := b.Bucket([]byte(metadataBucket))
	if m != nil {
		if fingerprint != "" && m.Get([]byte(metaSchema)) != nil {
			if got := string(m.Get([]byte(metaSchema))); got != fingerprint {
				return nil, fmt.Errorf("%w: bucket schema %s, this build writes %s", ErrSchemaMismatch, got, fingerprint)
			}
		}
		if fingerprint != "" && m.Get([]byte(metaSchema)) == nil {
			if err := m.Put([]byte(metaSchema), []byte(fingerprint)); err != nil {
				return nil, err
			}
		}
		return &meta{
			node:   n,
			bucket: m,
			enc:    encFromNode(n),
		}, nil
	}

	m, err := b.CreateBucket([]byte(metadataBucket))
	if err != nil {
		return nil, err
	}

	if fingerprint != "" {
		if err := m.Put([]byte(metaSchema), []byte(fingerprint)); err != nil {
			return nil, err
		}
	}
	return &meta{
		node:   n,
		bucket: m,
		enc:    encFromNode(n),
	}, nil
}

type meta struct {
	node   Node
	bucket *bolt.Bucket

	// enc is the encryption state of the owning store. nil means plaintext,
	// in which case counters are stored exactly as before.
	enc *encState
}

func (m *meta) increment(field *fieldConfig) error {
	var err error
	counter := field.IncrementStart

	raw := m.bucket.Get([]byte(field.Name + "counter"))
	if raw != nil {
		plain, err := m.enc.openMetadata(raw)
		if err != nil {
			return err
		}
		counter, err = numberfromb(plain)
		if err != nil {
			return err
		}
		counter++
	}

	raw, err = numbertob(counter)
	if err != nil {
		return err
	}

	raw, err = m.enc.sealMetadata(raw)
	if err != nil {
		return err
	}

	err = m.bucket.Put([]byte(field.Name+"counter"), raw)
	if err != nil {
		return err
	}

	field.Value.Set(reflect.ValueOf(counter).Convert(field.Value.Type()))
	field.IsZero = false
	return nil
}
