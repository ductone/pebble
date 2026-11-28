// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package colblk

import (
	"bytes"
	"math"
	"testing"
	"unsafe"

	"github.com/cockroachdb/crlib/crbytes"
	"github.com/stretchr/testify/require"
)

// TestRawBytesExactBufferEmptyLastSlice decodes RawBytesBuilder output from a
// buffer of exactly the encoded size, whose final slice is empty, so that the
// data section ends at the end of the buffer. Empty slices, including the
// final one, must be non-nil and must not point past the buffer.
func TestRawBytesExactBufferEmptyLastSlice(t *testing.T) {
	for _, vals := range [][][]byte{
		{[]byte("abc"), nil},
		{[]byte("abc"), {}, []byte("de"), nil},
		{[]byte("abc"), {}, {}},
	} {
		var w RawBytesBuilder
		w.Init()
		for _, v := range vals {
			w.Put(v)
		}
		n := len(vals)
		size := int(w.Size(n, 0))
		buf := crbytes.AllocAligned(size)[:size:size]
		require.Equal(t, uint32(size), w.Finish(0, n, 0, buf))
		rb, end := DecodeRawBytes(buf, 0, n)
		// The data section ends exactly at the end of the buffer.
		require.Equal(t, uint32(len(buf)), end)
		require.Equal(t, n, rb.Slices())
		lo := uintptr(unsafe.Pointer(unsafe.SliceData(buf)))
		hi := lo + uintptr(len(buf))
		for i, v := range vals {
			got := rb.At(i)
			require.NotNil(t, got)
			require.Equal(t, len(v), len(got))
			require.Equal(t, len(v), cap(got))
			require.True(t, bytes.Equal(v, got))
			p := uintptr(unsafe.Pointer(unsafe.SliceData(got)))
			require.True(t, lo <= p && p < hi, "slice %d points outside the buffer", i)
			start, end := rb.Offsets(i)
			require.Equal(t, got, rb.Slice(start, end))
		}
	}
}

// TestRawBytesCountOverflow verifies that DecodeRawBytes rejects a count
// whose offsets table length (count+1) is not representable as an int, and
// continues to reject negative counts.
func TestRawBytesCountOverflow(t *testing.T) {
	var w RawBytesBuilder
	w.Init()
	w.Put([]byte("a"))
	b := FinishBlock(1, []ColumnWriter{&w})
	d := DecodeBlock(b, 0)
	for _, count := range []int{-1, math.MinInt, math.MaxInt} {
		expectCorruptBlock(t, func() { DecodeRawBytes(b, d.pageStart(0), count) })
	}
}
