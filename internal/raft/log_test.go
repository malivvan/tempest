// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	metrics "github.com/malivvan/tempest/store/series"
	bolt "go.etcd.io/bbolt"
)

func TestOldestLog(t *testing.T) {
	cases := []struct {
		Name    string
		Logs    []*Log
		WantIdx uint64
		WantErr bool
	}{
		{
			Name:    "empty logs",
			Logs:    nil,
			WantIdx: 0,
			WantErr: true,
		},
		{
			Name: "simple case",
			Logs: []*Log{
				{
					Index: 1234,
					Term:  1,
				},
				{
					Index: 1235,
					Term:  1,
				},
				{
					Index: 1236,
					Term:  2,
				},
			},
			WantIdx: 1234,
			WantErr: false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.Name, func(t *testing.T) {
			s := NewInmemStore()
			if err := s.StoreLogs(tc.Logs); err != nil {
				t.Fatalf("expected store logs not to fail: %s", err)
			}

			got, err := oldestLog(s)
			switch {
			case tc.WantErr && err == nil:
				t.Fatalf("wanted error got nil")
			case !tc.WantErr && err != nil:
				t.Fatalf("wanted no error got: %s", err)
			}

			if got.Index != tc.WantIdx {
				t.Fatalf("got index %v, want %v", got.Index, tc.WantIdx)
			}
		})
	}
}

func TestEmitsLogStoreMetrics(t *testing.T) {
	store, sink := testSetupMetrics(t)

	start := time.Now()

	s := NewInmemStore()
	logs := []*Log{
		{
			Index:      1234,
			Term:       1,
			AppendedAt: time.Now(),
		},
		{
			Index: 1235,
			Term:  1,
		},
		{
			Index: 1236,
			Term:  2,
		},
	}
	if err := s.StoreLogs(logs); err != nil {
		t.Fatalf("expected store logs not to fail: %s", err)
	}

	stopCh := make(chan struct{})
	defer close(stopCh)

	go emitLogStoreMetrics(s, []string{"foo"}, time.Millisecond, stopCh)

	got := getCurrentGaugeValue(t, store, sink, "raft.test.foo.oldestLogAge")

	// Assert the age is in a reasonable range.
	if got > float32(time.Since(start).Milliseconds()) {
		t.Fatalf("max age before test start: %v", got)
	}

	if got < 1 {
		t.Fatalf("max age less than interval: %v", got)
	}
}

func testSetupMetrics(t *testing.T) (*metrics.Store, *metrics.SeriesSink) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "metrics.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("open metrics database: %v", err)
	}
	store, err := metrics.Open(context.Background(), bdb, metrics.Config{})
	if err != nil {
		_ = bdb.Close()
		t.Fatalf("open metrics store: %v", err)
	}
	sink, err := metrics.NewSeriesSink(metrics.SeriesSinkConfig{
		Store:         store,
		FlushInterval: time.Millisecond,
		MaxBatch:      1,
	})
	if err != nil {
		_ = store.Close()
		_ = bdb.Close()
		t.Fatalf("open metrics sink: %v", err)
	}
	cfg := metrics.DefaultMetricsConfig("raft.test")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	m, err := metrics.NewGlobalMetrics(cfg, sink)
	if err != nil {
		sink.Shutdown()
		_ = store.Close()
		_ = bdb.Close()
		t.Fatalf("configure metrics: %v", err)
	}
	t.Cleanup(func() {
		m.Shutdown()
		metrics.ResetGlobal()
		_ = store.Close()
		_ = bdb.Close()
	})
	return store, sink
}

func getCurrentGaugeValue(t *testing.T, store *metrics.Store, sink *metrics.SeriesSink, name string) float32 {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if err := sink.Flush(); err != nil {
			t.Fatalf("flush metrics: %v", err)
		}
		point, err := store.Series(name).Last(context.Background())
		if err == nil {
			return float32(point.Value)
		}
		if time.Now().After(deadline) {
			t.Fatalf("read gauge %q: %v", name, err)
		}
		time.Sleep(time.Millisecond)
	}
}
