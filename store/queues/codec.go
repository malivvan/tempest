package queues

import (
	"math"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// A job state carries zero time.Time values (a job that never ran, no lease),
// which the binco time codecs cannot represent in nanoseconds. The sentinel maps
// the zero time to a UnixNano value no real instant can take.
const zeroTime = math.MinInt64

func encodeTime(t time.Time) int64 {
	if t.IsZero() {
		return zeroTime
	}
	return t.UnixNano()
}

func decodeTime(n int64) time.Time {
	if n == zeroTime {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// stateBinco serializes one job record.
var stateBinco binco.Serializer[State] = stateCodec{}

type stateCodec struct{}

func (stateCodec) Size(v State) int {
	return values.String.Size(v.Name) + varint.Int64.Size(v.Interval) +
		varint.Int64.Size(encodeTime(v.LastRun)) + varint.Int64.Size(encodeTime(v.NextDue)) +
		values.String.Size(v.LeaseOwner) + varint.Int64.Size(encodeTime(v.LeaseUntil)) +
		varint.Uint64.Size(v.Runs) + varint.Uint64.Size(v.Failures)
}

func (stateCodec) Marshal(v State, bs []byte) int {
	n := values.String.Marshal(v.Name, bs)
	n += varint.Int64.Marshal(v.Interval, bs[n:])
	n += varint.Int64.Marshal(encodeTime(v.LastRun), bs[n:])
	n += varint.Int64.Marshal(encodeTime(v.NextDue), bs[n:])
	n += values.String.Marshal(v.LeaseOwner, bs[n:])
	n += varint.Int64.Marshal(encodeTime(v.LeaseUntil), bs[n:])
	n += varint.Uint64.Marshal(v.Runs, bs[n:])
	n += varint.Uint64.Marshal(v.Failures, bs[n:])
	return n
}

func (stateCodec) Unmarshal(bs []byte) (v State, n int, err error) {
	var n1 int
	if v.Name, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Interval, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var lastRun int64
	if lastRun, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.LastRun = decodeTime(lastRun)
	var nextDue int64
	if nextDue, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.NextDue = decodeTime(nextDue)
	if v.LeaseOwner, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var leaseUntil int64
	if leaseUntil, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.LeaseUntil = decodeTime(leaseUntil)
	if v.Runs, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Failures, n1, err = varint.Uint64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c stateCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

func encodeState(st *State) ([]byte, error) { return binco2.Encode(stateBinco, *st) }

func decodeState(raw []byte, st *State) error { return binco2.DecodeInto(stateBinco, raw, st) }
