// Licensed to Apache Software Foundation (ASF) under one or more contributor
// license agreements. See the NOTICE file distributed with this work for
// additional information regarding copyright ownership. Apache Software
// Foundation (ASF) licenses this file to you under the Apache License, Version
// 2.0 (the "License"); you may not use this file except in compliance with
// the License. You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
// WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
// License for the specific language governing permissions and limitations
// under the License.

package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// recordingMetrics is an OwnerMetrics that remembers every event.
type recordingMetrics struct {
	state          OwnerState
	mu             sync.Mutex
	admittedDocs   int
	admittedDels   int
	batches        int
	refused        int
	acquired       int
	released       int
	mergeStarted   int
	mergeFinished  int
	mergeFailed    int
	mergeAborted   int
	persisted      int
	persistTime    time.Duration
	hits           int
	misses         int
	stored         int
	evicted        int
	closed         int
	stateAfterShut OwnerState
}

func (r *recordingMetrics) Admitted(documents, deletes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.admittedDocs += documents
	r.admittedDels += deletes
	r.batches++
}
func (r *recordingMetrics) Refused()      { r.mu.Lock(); r.refused++; r.mu.Unlock() }
func (r *recordingMetrics) ViewAcquired() { r.mu.Lock(); r.acquired++; r.mu.Unlock() }
func (r *recordingMetrics) ViewReleased() { r.mu.Lock(); r.released++; r.mu.Unlock() }
func (r *recordingMetrics) MergeStarted() { r.mu.Lock(); r.mergeStarted++; r.mu.Unlock() }
func (r *recordingMetrics) MergeFinished(time.Duration) {
	r.mu.Lock()
	r.mergeFinished++
	r.mu.Unlock()
}
func (r *recordingMetrics) MergeFailed()  { r.mu.Lock(); r.mergeFailed++; r.mu.Unlock() }
func (r *recordingMetrics) MergeAborted() { r.mu.Lock(); r.mergeAborted++; r.mu.Unlock() }
func (r *recordingMetrics) Persisted(elapsed time.Duration) {
	r.mu.Lock()
	r.persisted++
	r.persistTime += elapsed
	r.mu.Unlock()
}

func (r *recordingMetrics) PresenceLookup(hit bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if hit {
		r.hits++
	} else {
		r.misses++
	}
}
func (r *recordingMetrics) PresenceStored() { r.mu.Lock(); r.stored++; r.mu.Unlock() }
func (r *recordingMetrics) PresenceEvicted(entries int) {
	r.mu.Lock()
	r.evicted += entries
	r.mu.Unlock()
}

func (r *recordingMetrics) StateChanged(delta OwnerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = OwnerState{
		Documents: r.state.Documents + delta.Documents, SnapshotBytes: r.state.SnapshotBytes + delta.SnapshotBytes,
		HeapSegments: r.state.HeapSegments + delta.HeapSegments, FileSegments: r.state.FileSegments + delta.FileSegments,
		PendingGenerations: r.state.PendingGenerations + delta.PendingGenerations,
		DiskBytes:          r.state.DiskBytes + delta.DiskBytes, DiskFiles: r.state.DiskFiles + delta.DiskFiles,
		PresenceEntries: r.state.PresenceEntries + delta.PresenceEntries, PresenceBytes: r.state.PresenceBytes + delta.PresenceBytes,
		PresenceMaxBytes: r.state.PresenceMaxBytes + delta.PresenceMaxBytes,
	}
}

func (r *recordingMetrics) Closed() {
	r.mu.Lock()
	r.closed++
	r.stateAfterShut = r.state
	r.mu.Unlock()
}

func (r *recordingMetrics) snapshot() OwnerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func observedOwner(t *testing.T, options OwnerOptions) (*Owner, *recordingMetrics) {
	t.Helper()
	recorder := &recordingMetrics{}
	options.Lease = testLease{}
	options.Metrics = recorder
	owner, err := NewOwner(options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close() })
	return owner, recorder
}

func observedDoc(id string) Document {
	return Document{Identifier: []byte(id), Fields: []Field{{Name: "k", Value: []byte(id), Index: true, Store: true}}}
}

func TestOwnerMetricsAdmissionViewsAndRefusals(t *testing.T) {
	owner, rec := observedOwner(t, OwnerOptions{})
	ctx := context.Background()
	require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc("a"), observedDoc("b")}}))
	require.NoError(t, owner.Batch(ctx, Batch{Deletes: [][]byte{[]byte("a"), []byte("missing")}}))
	require.Equal(t, 2, rec.admittedDocs)
	require.Equal(t, 2, rec.admittedDels, "explicit delete identifiers, whether or not they matched")
	require.Equal(t, 2, rec.batches)
	require.Equal(t, int64(1), rec.snapshot().Documents, "the live document count follows the delete")

	view, err := owner.Acquire(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, rec.acquired)
	require.NoError(t, view.Close())
	require.NoError(t, view.Close(), "closing twice releases once")
	require.Equal(t, 1, rec.released)

	require.ErrorIs(t, owner.Batch(ctx, Batch{Documents: []Document{{}}}), ErrInvalidDocument)
	require.Equal(t, 1, rec.refused)
	require.Equal(t, 2, rec.batches, "a refused batch is not admitted")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, owner.Batch(canceled, Batch{Documents: []Document{observedDoc("c")}}), context.Canceled)
	require.Equal(t, 1, rec.refused, "a caller that gave up is not a failure")
}

func TestOwnerMetricsStateTracksPublishedRootExactly(t *testing.T) {
	// The long interval holds the worker after its first flush, so what is
	// admitted next stays in the heap and pending.
	owner, rec := observedOwner(t, OwnerOptions{Path: t.TempDir(), CompactionThreshold: -1, PersistInterval: time.Hour})
	require.Equal(t, OwnerState{}, rec.snapshot(), "an empty owner holds nothing")

	ctx := context.Background()
	require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc("warm")}}))
	require.Eventually(t, func() bool { return owner.DurableGeneration() > 0 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc("a")}}))
	admitted := rec.snapshot()
	require.Equal(t, int64(2), admitted.Documents)
	require.Equal(t, int64(1), admitted.HeapSegments, "admitted, not yet promoted to a file")
	require.Equal(t, int64(1), admitted.PendingGenerations, "admitted is not durable")
	require.Positive(t, admitted.SnapshotBytes)

	// The running totals equal what a fresh derivation of the owner gives.
	owner.mu.Lock()
	derived := owner.stateLocked()
	owner.mu.Unlock()
	require.Equal(t, derived.Documents, admitted.Documents)
	require.Equal(t, derived.SnapshotBytes, admitted.SnapshotBytes)
	require.Equal(t, derived.HeapSegments+derived.FileSegments, admitted.HeapSegments+admitted.FileSegments)

	require.NoError(t, owner.Reset())
	require.Zero(t, rec.snapshot().Documents)
	require.Zero(t, rec.snapshot().FileSegments+rec.snapshot().HeapSegments, "a reset empties the published root")
}

func TestOwnerMetricsDurableSegmentsAreServedFromFiles(t *testing.T) {
	owner, rec := observedOwner(t, OwnerOptions{Path: t.TempDir(), CompactionThreshold: -1})
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		done := make(chan error, 1)
		require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc(id)}, PersistentCallback: func(err error) { done <- err }}))
		require.NoError(t, <-done)
	}
	require.Eventually(t, func() bool {
		state := rec.snapshot()
		return state.PendingGenerations == 0 && state.HeapSegments == 0 && state.FileSegments == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { rec.mu.Lock(); defer rec.mu.Unlock(); return rec.persisted >= 2 }, 5*time.Second, 10*time.Millisecond)
	require.Positive(t, rec.snapshot().DiskBytes)
	require.Positive(t, rec.snapshot().DiskFiles)
}

func TestOwnerMetricsCloseRemovesTheOwnersShare(t *testing.T) {
	owner, rec := observedOwner(t, OwnerOptions{Path: t.TempDir(), PresenceCacheBytes: 1 << 16})
	done := make(chan error, 1)
	require.NoError(t, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc("a")}, PersistentCallback: func(err error) { done <- err }}))
	require.NoError(t, <-done)
	require.NoError(t, owner.Close())
	require.Equal(t, 1, rec.closed)
	require.Equal(t, OwnerState{}, rec.stateAfterShut, "everything the owner added is taken back before Closed")
	require.NoError(t, owner.Close())
	require.Equal(t, 1, rec.closed, "a second Close does not report again")
}

func TestOwnerMetricsMergeLifecycle(t *testing.T) {
	var failWith error
	owner, rec := observedOwner(t, OwnerOptions{
		Path: t.TempDir(), CompactionThreshold: -1,
		PrepareMergeCallback: func(context.Context, MergeDocument) (bool, error) { return false, failWith },
	})
	ctx := context.Background()
	require.NoError(t, owner.Compact(ctx))
	require.Zero(t, rec.mergeStarted, "a merge that planned nothing is not reported")

	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc(id)}}))
	}
	require.NoError(t, owner.forceMergeAll(ctx))
	require.Equal(t, 1, rec.mergeStarted)
	require.Equal(t, 1, rec.mergeFinished)
	require.Equal(t, int64(1), rec.snapshot().HeapSegments+rec.snapshot().FileSegments, "the merge published one segment")

	require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc("d")}}))
	failWith = errors.New("expiry callback failed")
	require.ErrorIs(t, owner.forceMergeAll(ctx), failWith)
	require.Equal(t, 1, rec.mergeFailed)
	require.Zero(t, rec.refused, "a merge failure is not a refused write")

	failWith = context.Canceled
	require.ErrorIs(t, owner.forceMergeAll(ctx), context.Canceled)
	require.Equal(t, 1, rec.mergeAborted, "a canceled merge is aborted, not failed")
	require.Equal(t, 3, rec.mergeStarted)
	require.Equal(t, rec.mergeStarted, rec.mergeFinished+rec.mergeFailed+rec.mergeAborted, "every started merge is closed exactly once")
}

func TestOwnerMetricsPersistenceFaultCountsOnceThenRefusals(t *testing.T) {
	path := t.TempDir() + "/idx"
	owner, rec := observedOwner(t, OwnerOptions{Path: path})
	require.NoError(t, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc("seed")}}))
	require.Eventually(t, func() bool { return owner.DurableGeneration() > 0 }, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, rec.refused)

	// A file where the directory was makes every later persist fail.
	require.NoError(t, removeAllForTest(path))
	require.NoError(t, writeEmptyForTest(path))
	callback := make(chan error, 1)
	require.NoError(t, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc("lost")}, PersistentCallback: func(err error) { callback <- err }}))
	require.ErrorIs(t, <-callback, ErrPersistenceFailed)
	require.Equal(t, 1, rec.refused, "the persistence fault counts once")
	require.ErrorIs(t, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc("x")}}), ErrPersistenceFailed)
	require.Equal(t, 2, rec.refused, "then each refused write")
}

func TestOwnerMetricsPresenceCache(t *testing.T) {
	owner, rec := observedOwner(t, OwnerOptions{PresenceCacheBytes: 1 << 16})
	require.Equal(t, int64(1<<16), rec.snapshot().PresenceMaxBytes, "the bound is reported when the cache is created")
	insert := Batch{Mode: BatchInsertIfAbsent, Documents: []Document{observedDoc("a")}}
	for range 3 {
		require.NoError(t, owner.Batch(context.Background(), insert))
	}
	require.Positive(t, rec.stored)
	require.Positive(t, rec.hits)
	require.Positive(t, rec.misses)
	require.Equal(t, int64(1), rec.snapshot().PresenceEntries)
	require.Positive(t, rec.snapshot().PresenceBytes)
	owner.ResetPresenceCache()
	require.Zero(t, rec.snapshot().PresenceEntries)
	require.Zero(t, rec.snapshot().PresenceBytes, "a reset gives the bytes back")

	small, smallRec := observedOwner(t, OwnerOptions{PresenceCacheBytes: 200})
	for _, id := range []string{"aaaaaaaa", "bbbbbbbb", "cccccccc", "dddddddd"} {
		require.NoError(t, small.Batch(context.Background(), Batch{Mode: BatchInsertIfAbsent, Documents: []Document{observedDoc(id)}}))
		require.NoError(t, small.Batch(context.Background(), Batch{Mode: BatchInsertIfAbsent, Documents: []Document{observedDoc(id)}}))
	}
	require.Positive(t, smallRec.evicted, "entries dropped to stay inside the bound are reported")
	require.LessOrEqual(t, smallRec.snapshot().PresenceBytes, int64(200))

	disabled, disabledRec := observedOwner(t, OwnerOptions{})
	require.NoError(t, disabled.Batch(context.Background(), Batch{Mode: BatchInsertIfAbsent, Documents: []Document{observedDoc("a")}}))
	require.Zero(t, disabledRec.snapshot().PresenceMaxBytes, "a disabled cache reports a zero bound")
}

func TestOwnerMetricsDiskFootprintFollowsGarbageCollection(t *testing.T) {
	owner, rec := observedOwner(t, OwnerOptions{Path: t.TempDir(), CompactionThreshold: -1})
	ctx := context.Background()
	for _, id := range []string{"a", "b", "c"} {
		done := make(chan error, 1)
		require.NoError(t, owner.Batch(ctx, Batch{Documents: []Document{observedDoc(id)}, PersistentCallback: func(err error) { done <- err }}))
		require.NoError(t, <-done)
	}
	require.Eventually(t, func() bool { return rec.snapshot().DiskFiles >= 4 }, 5*time.Second, 10*time.Millisecond)
	before := rec.snapshot()
	require.NoError(t, owner.forceMergeAll(ctx))
	require.Eventually(t, func() bool { return owner.DurableGeneration() >= 4 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		if err := owner.CollectGarbage(ctx); err != nil && !errors.Is(err, ErrPersistenceBusy) {
			return false
		}
		return rec.snapshot().DiskFiles < before.DiskFiles
	}, 5*time.Second, 20*time.Millisecond, "collecting obsolete files lowers the reported footprint")
}

func TestOwnerWithoutMetricsReportsNothing(t *testing.T) {
	owner := newTestOwner(t, nil)
	require.NoError(t, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc("a")}}))
	view, err := owner.Acquire(context.Background())
	require.NoError(t, err)
	require.NoError(t, view.Close())
}

func removeAllForTest(path string) error  { return os.RemoveAll(path) }
func writeEmptyForTest(path string) error { return os.WriteFile(path, nil, 0o600) }

type noopMetrics struct{ recordingMetrics }

// BenchmarkBatchAdmission compares an admission with and without an
// OwnerMetrics; the difference is the cost of syncing the state at publication.
func BenchmarkBatchAdmission(b *testing.B) {
	for _, withMetrics := range []bool{false, true} {
		name := "without"
		if withMetrics {
			name = "with"
		}
		b.Run(name, func(b *testing.B) {
			options := OwnerOptions{Lease: testLease{}, Path: b.TempDir()}
			if withMetrics {
				options.Metrics = &noopMetrics{}
			}
			owner, err := NewOwner(options)
			require.NoError(b, err)
			b.Cleanup(func() { _ = owner.Close() })
			batch := Batch{Documents: []Document{observedDoc("benchmark-document")}}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				require.NoError(b, owner.Batch(context.Background(), batch))
			}
		})
	}
}

// BenchmarkSyncState measures the O(segments) walk done once per publication.
func BenchmarkSyncState(b *testing.B) {
	for _, segments := range []int{16, 64, 256} {
		b.Run(fmt.Sprintf("segments=%d", segments), func(b *testing.B) {
			owner, err := NewOwner(OwnerOptions{Lease: testLease{}, CompactionThreshold: -1, Metrics: &noopMetrics{}})
			require.NoError(b, err)
			b.Cleanup(func() { _ = owner.Close() })
			for i := range segments {
				require.NoError(b, owner.Batch(context.Background(), Batch{Documents: []Document{observedDoc(fmt.Sprintf("doc-%d", i))}}))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				owner.mu.Lock()
				owner.syncStateLocked()
				owner.mu.Unlock()
			}
		})
	}
}

// BenchmarkRefreshDisk measures the directory listing done after each persist.
func BenchmarkRefreshDisk(b *testing.B) {
	for _, files := range []int{8, 64} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			path := b.TempDir()
			owner, err := NewOwner(OwnerOptions{Lease: testLease{}, Path: path, Metrics: &noopMetrics{}})
			require.NoError(b, err)
			b.Cleanup(func() { _ = owner.Close() })
			for i := range files {
				require.NoError(b, os.WriteFile(filepath.Join(path, fmt.Sprintf("%012x.seg", 1000+i)), make([]byte, 4096), 0o600))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				owner.refreshDisk()
			}
		})
	}
}
