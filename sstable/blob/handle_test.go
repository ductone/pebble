// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package blob

import (
	"bytes"
	"context"
	"math"
	"testing"

	"github.com/cockroachdb/crlib/testutils/leaktest"
	"github.com/cockroachdb/pebble/internal/base"
	"github.com/cockroachdb/pebble/objstorage"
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

// decodeInlineHandle decodes src with the exported decoders, returning the
// error they panic with on corrupt input.
func decodeInlineHandle(src []byte) (h InlineHandle, err error) {
	err = base.CatchErrorPanic(func() error {
		var rem []byte
		h.InlineHandlePreface, rem = DecodeInlineHandlePreface(src)
		h.HandleSuffix = DecodeHandleSuffix(rem)
		return nil
	})
	return h, err
}

func requireCorrupt(t *testing.T, err error, reason string) {
	t.Helper()
	// errors.Is from the standard library does not see cockroachdb/errors
	// marks, so use base.IsCorruptionError.
	require.True(t, base.IsCorruptionError(err), "expected corruption error: %v", err)
	require.ErrorContains(t, err, reason)
}

// requireDecodes checks that the encoding of h decodes to h, and that every
// strict prefix of it is rejected as truncated, both by the exported decoders
// (panic) and by decodeHandleSuffix (error).
func requireDecodes(t *testing.T, h InlineHandle) {
	t.Helper()
	var buf [MaxInlineHandleLength]byte
	n := h.Encode(buf[:])
	decoded, err := decodeInlineHandle(withCanary(buf[:n]))
	require.NoError(t, err)
	require.Equal(t, h, decoded)
	for i := range n {
		_, err := decodeInlineHandle(withCanary(buf[:i]))
		requireCorrupt(t, err, "truncated varint")
	}
	m := h.HandleSuffix.Encode(buf[:])
	for i := range m {
		_, err := decodeHandleSuffix(withCanary(buf[:i]))
		requireCorrupt(t, err, "truncated varint")
	}
}

func TestDecodeInlineHandle(t *testing.T) {
	defer leaktest.AfterTest(t)()
	// The largest value of each varint length, 1 through 5 bytes, in each
	// field position.
	for _, v := range []uint32{1<<7 - 1, 1<<14 - 1, 1<<21 - 1, 1<<28 - 1, math.MaxUint32} {
		requireDecodes(t, InlineHandle{InlineHandlePreface{base.BlobReferenceID(v), 1}, HandleSuffix{2, 3}})
		requireDecodes(t, InlineHandle{InlineHandlePreface{1, v}, HandleSuffix{2, 3}})
		requireDecodes(t, InlineHandle{InlineHandlePreface{1, 2}, HandleSuffix{BlockID(v), 3}})
		requireDecodes(t, InlineHandle{InlineHandlePreface{1, 2}, HandleSuffix{3, BlockValueID(v)}})
	}

	// Non-minimal (overlong) encodings that fit in a uint32 are accepted, as
	// before, and consume exactly their own bytes. The writer never produces
	// them, so the round trips above cannot show this.
	src := []byte{
		0x81, 0x80, 0x00, // ReferenceID 1 in three bytes
		0x05,       // ValueLen 5
		0x80, 0x00, // BlockID 0 in two bytes
		0x83, 0x80, 0x80, 0x80, 0x00, // ValueID 3 in five bytes
	}
	preface, rem := DecodeInlineHandlePreface(withCanary(src))
	require.Equal(t, InlineHandlePreface{ReferenceID: 1, ValueLen: 5}, preface)
	require.Equal(t, src[4:], rem)
	require.Equal(t, HandleSuffix{BlockID: 0, ValueID: 3}, DecodeHandleSuffix(rem))
	suffix, err := decodeHandleSuffix(rem)
	require.NoError(t, err)
	require.Equal(t, HandleSuffix{BlockID: 0, ValueID: 3}, suffix)

	// A fifth byte above 0x0f carries bits beyond a uint32, or a continuation
	// bit; either is rejected in every field position.
	for _, last := range []byte{0x10, 0x80} {
		for field := range 4 {
			src := []byte{0x01, 0x01, 0x01, 0x01}
			src = append(src[:field], append([]byte{0xff, 0xff, 0xff, 0xff, last}, src[field+1:]...)...)
			_, err := decodeInlineHandle(withCanary(src))
			requireCorrupt(t, err, "varint overflows uint32")
			if field >= 2 {
				_, err = decodeHandleSuffix(withCanary(src[2:]))
				requireCorrupt(t, err, "varint overflows uint32")
			}
		}
	}
}

// TestDecodeWriterProducedHandles round trips inline handles built from the
// handles a FileWriter returns across several blocks.
func TestDecodeWriterProducedHandles(t *testing.T) {
	defer leaktest.AfterTest(t)()
	w := NewFileWriter(1, &objstorage.MemObj{}, FileWriterOptions{
		FlushGovernor: block.MakeFlushGovernor(128, 90, 0, nil),
	})
	var handles []Handle
	for i := range 200 {
		handles = append(handles, w.AddValue(bytes.Repeat([]byte{'v'}, 1+i), false /* isLikelyMVCCGarbage */))
	}
	_, err := w.Close()
	require.NoError(t, err)
	require.Greater(t, handles[len(handles)-1].BlockID, BlockID(1))
	for i, h := range handles {
		requireDecodes(t, InlineHandle{
			InlineHandlePreface: InlineHandlePreface{ReferenceID: base.BlobReferenceID(i), ValueLen: h.ValueLen},
			HandleSuffix:        HandleSuffix{BlockID: h.BlockID, ValueID: h.ValueID},
		})
	}
}

// TestValueFetcherFetchHandleCorrupt checks that the lazy fetch path returns a
// corrupt suffix as an error, before the blob file is opened.
func TestValueFetcherFetchHandleCorrupt(t *testing.T) {
	defer leaktest.AfterTest(t)()
	var log bytes.Buffer
	var fetcher ValueFetcher
	fetcher.Init(identityFileMapping{}, &mockReaderProvider{w: &log}, block.ReadEnv{}, 1)
	defer func() { require.NoError(t, fetcher.Close()) }()

	for _, tc := range []struct {
		suffix []byte
		reason string
	}{
		{suffix: []byte{0x05}, reason: "truncated varint"},
		{suffix: []byte{0x05, 0xff, 0xff}, reason: "truncated varint"},
		{suffix: []byte{0x01, 0xff, 0xff, 0xff, 0xff, 0x80}, reason: "varint overflows uint32"},
	} {
		_, _, err := fetcher.FetchHandle(context.Background(), withCanary(tc.suffix), base.BlobFileID(7), 10, nil)
		requireCorrupt(t, err, tc.reason)
		require.Contains(t, err.Error(), "blob file B000007")
	}
	require.Empty(t, log.String())
	// A valid suffix proceeds to open the blob file.
	_, _, err := fetcher.FetchHandle(context.Background(), []byte{0x01, 0x02}, base.BlobFileID(7), 10, nil)
	require.False(t, base.IsCorruptionError(err), "%v", err)
	require.Contains(t, log.String(), "GetValueReader")
}

// BenchmarkDecodeInlineHandle measures the preface and suffix decoders on a
// mix of valid handles.
func BenchmarkDecodeInlineHandle(b *testing.B) {
	const numHandles = 1024
	var encoded, suffixes [numHandles][]byte
	for i := range encoded {
		ih := InlineHandle{
			InlineHandlePreface: InlineHandlePreface{ReferenceID: base.BlobReferenceID(i % 4), ValueLen: uint32(1 + i*37%4096)},
			HandleSuffix:        HandleSuffix{BlockID: BlockID(i * 7 % 512), ValueID: BlockValueID(i * 13 % 1024)},
		}
		var buf [MaxInlineHandleLength]byte
		encoded[i] = append([]byte(nil), buf[:ih.Encode(buf[:])]...)
		_, suffixes[i] = DecodeInlineHandlePreface(encoded[i])
	}
	b.Run("preface", func(b *testing.B) {
		var sink uint32
		for i := range b.N {
			p, _ := DecodeInlineHandlePreface(encoded[i%numHandles])
			sink += p.ValueLen
		}
		_ = sink
	})
	b.Run("suffix", func(b *testing.B) {
		var sink uint32
		for i := range b.N {
			sink += uint32(DecodeHandleSuffix(suffixes[i%numHandles]).ValueID)
		}
		_ = sink
	})
}
