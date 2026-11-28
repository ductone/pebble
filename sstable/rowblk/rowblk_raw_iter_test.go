// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package rowblk

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/internal/base"
	"github.com/cockroachdb/pebble/internal/treeprinter"
	"github.com/stretchr/testify/require"
)

// makeRawTestBlock writes keys with AddRaw and returns the block and the offset
// of each entry.
func makeRawTestBlock(t *testing.T, restartInterval int, keys ...string) ([]byte, []int) {
	w := &Writer{RestartInterval: restartInterval}
	for _, k := range keys {
		require.NoError(t, w.AddRawString(k, []byte("value")))
	}
	blk := slices.Clone(w.Finish())
	it, err := NewRawIter(bytes.Compare, blk)
	require.NoError(t, err)
	var offsets []int
	for valid := it.First(); valid; valid = it.Next() {
		offsets = append(offsets, int(it.offset))
	}
	require.Len(t, offsets, len(keys))
	return blk, offsets
}

// exerciseRawIter runs every RawIter positioning method, returning the keys
// produced by a forward and a backward scan.
func exerciseRawIter(it *RawIter) (forward, backward []string) {
	for valid := it.First(); valid; valid = it.Next() {
		forward = append(forward, string(it.Key().UserKey))
	}
	for valid := it.Last(); valid; valid = it.Prev() {
		backward = append(backward, string(it.Key().UserKey))
	}
	it.SeekGE([]byte("key"))
	it.Prev()
	it.Next()
	it.Next()
	it.Describe(treeprinter.New().Child("block"), func(io.Writer, *base.InternalKey, []byte, KVEncoding) {})
	return forward, backward
}

func TestRawIterMalformed(t *testing.T) {
	keys := []string{"key00", "key01", "key02", "key03", "key04", "key05", "key06", "key07", "key08", "key09"}
	valid, offsets := makeRawTestBlock(t, 4, keys...)
	numRestarts := int(binary.LittleEndian.Uint32(valid[len(valid)-4:]))
	require.Equal(t, 3, numRestarts)
	restartsOff := len(valid) - 4*(1+numRestarts)
	putRestart := func(b []byte, idx int, v uint32) {
		binary.LittleEndian.PutUint32(b[restartsOff+4*idx:], v)
	}
	putNumRestarts := func(b []byte, v uint32) {
		binary.LittleEndian.PutUint32(b[len(b)-4:], v)
	}

	it, err := NewRawIter(bytes.Compare, valid)
	require.NoError(t, err)
	forward, backward := exerciseRawIter(it)
	require.Equal(t, keys, forward)
	slices.Reverse(backward)
	require.Equal(t, keys, backward)

	testCases := []struct {
		name   string
		mutate func(b []byte) []byte
	}{
		{"nil", func([]byte) []byte { return nil }},
		{"short", func(b []byte) []byte { return b[:3] }},
		{"zero-restarts", func(b []byte) []byte { putNumRestarts(b, 0); return b }},
		{"negative-restarts", func(b []byte) []byte { putNumRestarts(b, 1<<31); return b }},
		{"too-many-restarts", func(b []byte) []byte { putNumRestarts(b, uint32(len(b)/4)); return b }},
		{"restart-high-bit", func(b []byte) []byte { putRestart(b, 1, uint32(offsets[4])|1<<31); return b }},
		{"restart-mid-entry", func(b []byte) []byte { putRestart(b, 1, uint32(offsets[4]+1)); return b }},
		{"restart-past-entries", func(b []byte) []byte { putRestart(b, 2, uint32(restartsOff)); return b }},
		{"restart-out-of-order", func(b []byte) []byte { putRestart(b, 2, uint32(offsets[4])); return b }},
		{"restart-huge", func(b []byte) []byte { putRestart(b, 2, math.MaxUint32); return b }},
		{"restart-shared", func(b []byte) []byte { b[offsets[4]] = 1; return b }},
		{"shared-too-long", func(b []byte) []byte { b[offsets[1]] = 0x7f; return b }},
		{"value-past-end", func(b []byte) []byte { b[offsets[9]+2] = 0x7f; return b }},
		{"entries-gap", func(b []byte) []byte { b[offsets[9]+2]--; return b }},
		{"truncated-varint", func([]byte) []byte { return []byte{0x80, 0, 0, 0, 0, 1, 0, 0, 0} }},
		{"overflowing-varint", func([]byte) []byte {
			return []byte{0x00, 0xff, 0xff, 0xff, 0xff, 0x1f, 0x00, 0, 0, 0, 0, 1, 0, 0, 0}
		}},
		{"empty-two-restarts", func([]byte) []byte { return []byte{0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0, 0} }},
		{"empty-nonzero-restart", func([]byte) []byte { return []byte{4, 0, 0, 0, 1, 0, 0, 0} }},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.mutate(slices.Clone(valid))
			it, err := NewRawIter(bytes.Compare, b)
			require.True(t, base.IsCorruptionError(err), "%v", err)
			t.Log(err)
			// The iterator is left empty.
			forward, backward := exerciseRawIter(it)
			require.Empty(t, forward)
			require.Empty(t, backward)
		})
	}
}

func TestRawIterEmpty(t *testing.T) {
	var w Writer
	b := slices.Clone(w.Finish())
	require.Equal(t, []byte{0, 0, 0, 0, 1, 0, 0, 0}, b)
	it, err := NewRawIter(bytes.Compare, b)
	require.NoError(t, err)
	forward, backward := exerciseRawIter(it)
	require.Empty(t, forward)
	require.Empty(t, backward)
	require.False(t, it.SeekGE(nil))
	require.False(t, it.Last())
	require.False(t, it.Prev())
	require.False(t, it.Next())
}

// TestRawIterReverseThenForward tests switching from reverse to forward
// iteration, where the next key must be decoded relative to the current key
// rather than the last key decoded.
func TestRawIterReverseThenForward(t *testing.T) {
	blk, _ := makeRawTestBlock(t, 16, "ab1", "ab2", "b")
	it, err := NewRawIter(bytes.Compare, blk)
	require.NoError(t, err)
	require.True(t, it.Last())
	require.True(t, it.Prev())
	require.True(t, it.Prev())
	require.Equal(t, "ab1", string(it.Key().UserKey))
	require.True(t, it.Next())
	require.Equal(t, "ab2", string(it.Key().UserKey))
	require.True(t, it.Next())
	require.Equal(t, "b", string(it.Key().UserKey))
	require.False(t, it.Next())
}

// TestRawIterClipsBlock tests that RawIter does not access bytes beyond the
// provided block, even if the block is a subslice of a larger buffer and is
// modified after Init.
func TestRawIterClipsBlock(t *testing.T) {
	blk, offsets := makeRawTestBlock(t, 4, "key00", "key01", "key02")
	buf := append(slices.Clone(blk), bytes.Repeat([]byte{0xee}, 64)...)
	it, err := NewRawIter(bytes.Compare, buf[:len(blk)])
	require.NoError(t, err)
	require.Equal(t, len(blk), cap(it.data))
	// Grow the last entry's value length so that the value would extend past
	// the entries, through the restart points and into the tail of buf.
	buf[offsets[2]+2] += 20
	require.Panics(t, func() {
		for valid := it.First(); valid; valid = it.Next() {
		}
	})
}

// TestRawIterReinit tests reinitializing a RawIter after a failed Init, and
// vice versa.
func TestRawIterReinit(t *testing.T) {
	valid, _ := makeRawTestBlock(t, 4, "key00", "key01")
	it, err := NewRawIter(bytes.Compare, []byte{0x80, 0, 0, 0, 0, 1, 0, 0, 0})
	require.True(t, base.IsCorruptionError(err), "%v", err)
	require.NoError(t, it.Init(bytes.Compare, valid))
	forward, backward := exerciseRawIter(it)
	require.Equal(t, []string{"key00", "key01"}, forward)
	require.Equal(t, []string{"key01", "key00"}, backward)

	err = it.Init(bytes.Compare, valid[:3])
	require.True(t, base.IsCorruptionError(err), "%v", err)
	forward, backward = exerciseRawIter(it)
	require.Empty(t, forward)
	require.Empty(t, backward)
}

// TestRawIterReverseThenSeek tests seeking after reverse iteration, and
// switching directions afterwards, with keys of differing lengths.
func TestRawIterReverseThenSeek(t *testing.T) {
	blk, _ := makeRawTestBlock(t, 16, "ab1", "ab22", "b", "bcd")
	it, err := NewRawIter(bytes.Compare, blk)
	require.NoError(t, err)
	key := func() string { return string(it.Key().UserKey) }
	require.True(t, it.Last())
	require.Equal(t, "bcd", key())
	require.True(t, it.Prev())
	require.Equal(t, "b", key())
	require.True(t, it.SeekGE([]byte("ab2")))
	require.Equal(t, "ab22", key())
	require.True(t, it.Next())
	require.Equal(t, "b", key())
	require.True(t, it.Prev())
	require.Equal(t, "ab22", key())
	require.True(t, it.Prev())
	require.Equal(t, "ab1", key())
	require.True(t, it.Next())
	require.Equal(t, "ab22", key())
}

// BenchmarkRawIter measures initializing a RawIter over metadata-sized blocks
// (such as metaindex and properties blocks) and positioning it at the first
// entry or scanning all entries.
func BenchmarkRawIter(b *testing.B) {
	for _, n := range []int{8, 40, 256} {
		for _, restartInterval := range []int{math.MaxInt32, 16} {
			w := &Writer{RestartInterval: restartInterval}
			for i := range n {
				key := fmt.Sprintf("rocksdb.property.%04d", i)
				require.NoError(b, w.AddRawString(key, []byte("01234567")))
			}
			blk := slices.Clone(w.Finish())
			var it RawIter
			b.Run(fmt.Sprintf("entries=%d/restart=%d/init-first", n, restartInterval), func(b *testing.B) {
				b.SetBytes(int64(len(blk)))
				for range b.N {
					if err := it.Init(bytes.Compare, blk); err != nil || !it.First() {
						b.Fatal("unexpected empty block")
					}
				}
			})
			b.Run(fmt.Sprintf("entries=%d/restart=%d/scan", n, restartInterval), func(b *testing.B) {
				b.SetBytes(int64(len(blk)))
				for range b.N {
					if err := it.Init(bytes.Compare, blk); err != nil {
						b.Fatal(err)
					}
					for valid := it.First(); valid; valid = it.Next() {
					}
				}
			})
		}
	}
}
