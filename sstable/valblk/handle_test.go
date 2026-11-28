// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package valblk

import (
	"bytes"
	"context"
	"math"
	"testing"

	"github.com/cockroachdb/crlib/testutils/leaktest"
	"github.com/cockroachdb/errors"
	"github.com/cockroachdb/pebble/internal/base"
	"github.com/cockroachdb/pebble/sstable/block"
	"github.com/stretchr/testify/require"
)

// withCanary returns a copy of b with len == cap, backed by bytes that would
// complete any varint b truncates, so an out-of-bounds read is observable.
func withCanary(b []byte) []byte {
	backing := bytes.Repeat([]byte{0x01}, len(b)+8)
	copy(backing, b)
	return backing[:len(b):len(b)]
}

// decodeHandle decodes src with DecodeHandle, returning the error it panics
// with on corrupt input.
func decodeHandle(src []byte) (vh Handle, err error) {
	err = base.CatchErrorPanic(func() error {
		vh = DecodeHandle(src)
		return nil
	})
	return vh, err
}

func requireCorrupt(t *testing.T, err error, reason string) {
	t.Helper()
	// errors.Is from the standard library does not see cockroachdb/errors
	// marks, so use base.IsCorruptionError.
	require.True(t, base.IsCorruptionError(err), "expected corruption error: %v", err)
	require.ErrorContains(t, err, reason)
}

// requireDecodes checks that the encoding of h decodes to h, and that every
// strict prefix of it is rejected as truncated, both by DecodeHandle (panic)
// and, past the value length, by decodeRemainingHandle (error).
func requireDecodes(t *testing.T, h Handle) {
	t.Helper()
	var buf [HandleMaxLen]byte
	n := EncodeHandle(buf[:], h)
	vh, err := decodeHandle(withCanary(buf[:n]))
	require.NoError(t, err)
	require.Equal(t, h, vh)
	for i := range n {
		_, err := decodeHandle(withCanary(buf[:i]))
		requireCorrupt(t, err, "truncated varint")
	}
	_, rem := DecodeLenFromHandle(buf[:n])
	for i := range rem {
		_, err := decodeRemainingHandle(withCanary(rem[:i]))
		requireCorrupt(t, err, "truncated varint")
	}
}

func TestDecodeHandleBounds(t *testing.T) {
	defer leaktest.AfterTest(t)()
	// The largest value of each varint length, 1 through 5 bytes, in each
	// field position.
	for _, v := range []uint32{1<<7 - 1, 1<<14 - 1, 1<<21 - 1, 1<<28 - 1, math.MaxUint32} {
		requireDecodes(t, Handle{ValueLen: v, BlockNum: 1, OffsetInBlock: 2})
		requireDecodes(t, Handle{ValueLen: 1, BlockNum: v, OffsetInBlock: 2})
		requireDecodes(t, Handle{ValueLen: 1, BlockNum: 2, OffsetInBlock: v})
	}

	// Non-minimal (overlong) encodings that fit in a uint32 are accepted, as
	// before, and consume exactly their own bytes. The writer never produces
	// them, so the round trips above cannot show this.
	src := []byte{
		0x85, 0x80, 0x00, // ValueLen 5 in three bytes
		0x01,                         // BlockNum 1
		0x80, 0x80, 0x80, 0x80, 0x00, // OffsetInBlock 0 in five bytes
	}
	valLen, rem := DecodeLenFromHandle(withCanary(src))
	require.Equal(t, uint32(5), valLen)
	require.Equal(t, src[3:], rem)
	require.Equal(t, Handle{BlockNum: 1, OffsetInBlock: 0}, DecodeRemainingHandle(rem))
	vh, err := decodeRemainingHandle(rem)
	require.NoError(t, err)
	require.Equal(t, Handle{BlockNum: 1, OffsetInBlock: 0}, vh)
	require.Equal(t, Handle{ValueLen: 5, BlockNum: 1, OffsetInBlock: 0}, DecodeHandle(withCanary(src)))

	// A fifth byte above 0x0f carries bits beyond a uint32, or a continuation
	// bit; either is rejected in every field position.
	for _, last := range []byte{0x10, 0x80} {
		for field := range 3 {
			src := []byte{0x01, 0x01, 0x01}
			src = append(src[:field], append([]byte{0xff, 0xff, 0xff, 0xff, last}, src[field+1:]...)...)
			_, err := decodeHandle(withCanary(src))
			requireCorrupt(t, err, "varint overflows uint32")
			if field > 0 {
				_, err = decodeRemainingHandle(withCanary(src[1:]))
				requireCorrupt(t, err, "varint overflows uint32")
			}
		}
	}
}

// TestDecodeWriterProducedHandles round trips the handles a Writer returns
// across several value blocks.
func TestDecodeWriterProducedHandles(t *testing.T) {
	defer leaktest.AfterTest(t)()
	var physBlockMaker block.PhysicalBlockMaker
	physBlockMaker.Init(block.NoCompression, block.ChecksumTypeCRC32c, nil)
	defer physBlockMaker.Close()
	w := NewWriter(block.MakeFlushGovernor(128, 90, 0, nil), &physBlockMaker, func(int) {})
	defer w.Release()

	var handles []Handle
	for i := range 200 {
		h, err := w.AddValue(bytes.Repeat([]byte{'v'}, 1+i))
		require.NoError(t, err)
		handles = append(handles, h)
	}
	require.Greater(t, handles[len(handles)-1].BlockNum, uint32(1))
	for _, h := range handles {
		requireDecodes(t, h)
	}
}

var errStubRead = errors.New("stub value block read")

// recordingBlockReader counts value block reads and fails them.
type recordingBlockReader struct {
	reads int
}

func (r *recordingBlockReader) ReadValueBlock(block.Handle) (block.BufferHandle, error) {
	r.reads++
	return block.BufferHandle{}, errStubRead
}

// recordingReaderProvider counts reader opens, used once the Reader that
// created a LazyValue has been closed, and fails them.
type recordingReaderProvider struct {
	opens int
}

func (p *recordingReaderProvider) GetReader(
	context.Context, block.InitFileReadStats,
) (ExternalBlockReader, error) {
	p.opens++
	return nil, errStubRead
}

func (p *recordingReaderProvider) Close() {}

// TestReaderCorruptHandle checks the eager (InternalValue construction) and
// lazy (fetch) Reader paths. A corrupt value length panics with a corruption
// error from DecodeLenFromHandle. A corrupt remainder is returned as a
// corruption error on fetch, before any value block is read while the Reader
// is open, and before any reader is opened after the Reader is closed.
func TestReaderCorruptHandle(t *testing.T) {
	defer leaktest.AfterTest(t)()
	prefix := byte(block.ValueBlockHandlePrefix(false /* setHasSameKeyPrefix */, 5))

	var br recordingBlockReader
	var rp recordingReaderProvider
	r := MakeReader(&br, &rp, IndexHandle{}, nil, nil)
	defer r.Close()
	for _, enc := range [][]byte{{}, {0xff, 0xff}, {0xff, 0xff, 0xff, 0xff, 0x10, 0x01, 0x01}} {
		err := base.CatchErrorPanic(func() error {
			r.GetInternalValueForPrefixAndValueHandle(withCanary(append([]byte{prefix}, enc...)))
			return nil
		})
		require.True(t, base.IsCorruptionError(err), "%x: %v", enc, err)
		require.ErrorContains(t, err, "corrupt value handle")
	}

	for _, tc := range []struct {
		remaining []byte
		reason    string
	}{
		{remaining: []byte{0x05}, reason: "truncated varint"},
		{remaining: []byte{0x05, 0xff, 0xff}, reason: "truncated varint"},
		{remaining: []byte{0x01, 0xff, 0xff, 0xff, 0xff, 0x80}, reason: "varint overflows uint32"},
	} {
		for _, closeReader := range []bool{false, true} {
			r := MakeReader(&br, &rp, IndexHandle{}, nil, nil)
			// A valid value length of 300 followed by the remaining bytes.
			iv := r.GetInternalValueForPrefixAndValueHandle(withCanary(append([]byte{prefix, 0xac, 0x02}, tc.remaining...)))
			lv := iv.LazyValue()
			require.Equal(t, 300, lv.Len())
			if closeReader {
				r.Close()
			}
			_, _, err := lv.Value(nil)
			requireCorrupt(t, err, tc.reason)
			r.Close()
		}
	}
	require.Zero(t, br.reads)
	require.Zero(t, rp.opens)

	// A valid handle proceeds to read the value blocks index while the Reader
	// is open, and to open a reader once it is closed.
	for _, closeReader := range []bool{false, true} {
		r := MakeReader(&br, &rp, IndexHandle{}, nil, nil)
		iv := r.GetInternalValueForPrefixAndValueHandle([]byte{prefix, 0xac, 0x02, 0x03, 0x04})
		lv := iv.LazyValue()
		if closeReader {
			r.Close()
		}
		_, _, err := lv.Value(nil)
		require.ErrorIs(t, err, errStubRead)
		r.Close()
	}
	require.Equal(t, 1, br.reads)
	require.Equal(t, 1, rp.opens)
}

// BenchmarkDecodeHandle measures the value length and remaining handle
// decoders on a mix of valid handles.
func BenchmarkDecodeHandle(b *testing.B) {
	const numHandles = 1024
	var encoded, remaining [numHandles][]byte
	for i := range encoded {
		h := Handle{ValueLen: uint32(1 + i*37%4096), BlockNum: uint32(i * 7 % 512), OffsetInBlock: uint32(i * 131 % (32 << 10))}
		var buf [HandleMaxLen]byte
		encoded[i] = append([]byte(nil), buf[:EncodeHandle(buf[:], h)]...)
		_, remaining[i] = DecodeLenFromHandle(encoded[i])
	}
	b.Run("len", func(b *testing.B) {
		var sink uint32
		for i := range b.N {
			v, _ := DecodeLenFromHandle(encoded[i%numHandles])
			sink += v
		}
		_ = sink
	})
	b.Run("remaining", func(b *testing.B) {
		var sink uint32
		for i := range b.N {
			sink += DecodeRemainingHandle(remaining[i%numHandles]).OffsetInBlock
		}
		_ = sink
	})
}
