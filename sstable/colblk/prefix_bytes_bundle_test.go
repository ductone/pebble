// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package colblk

import (
	"fmt"
	"math/bits"
	"slices"
	"sort"
	"testing"

	"github.com/cockroachdb/crlib/crbytes"
	"github.com/cockroachdb/pebble/v2/internal/binfmt"
	"github.com/cockroachdb/pebble/v2/internal/treeprinter"
	"github.com/stretchr/testify/require"
)

// bundleBoundaryKeys are sorted keys whose runs of duplicates cross bundle
// boundaries for bundle sizes 1, 2 and 16.
var bundleBoundaryKeys = []string{
	"apple", "apple", "apricot", "banana", "banana", "banana", "banana", "banana",
	"band", "bandana", "cherry", "cherry", "cherry", "cherry", "cherry", "cherry",
	"cherry", "date", "date",
}

// buildPrefixBytes encodes keys with the given bundle size and finishes the
// first rows of them. The buffer has one trailing byte, standing in for a
// columnar block's padding byte; the column ends at len(buf)-1.
func buildPrefixBytes(t *testing.T, bundleSize int, keys []string, rows int) []byte {
	t.Helper()
	var b PrefixBytesBuilder
	b.Init(bundleSize)
	for i, k := range keys {
		shared := 0
		if i > 0 {
			shared = crbytes.CommonPrefix([]byte(keys[i-1]), []byte(k))
		}
		b.Put([]byte(k), shared)
	}
	size := b.Size(rows, 0)
	buf := make([]byte, size+1)
	require.Equal(t, size, b.Finish(0, rows, 0, buf))
	return buf
}

// requirePrefixBytesKeys checks every accessor of pb against keys, including
// SetAt followed by SetNext to the last row from every row.
func requirePrefixBytesKeys(t *testing.T, pb *PrefixBytes, bundleSize uint64, keys []string) {
	t.Helper()
	n := len(keys)
	require.Equal(t, n, pb.Rows())
	require.Equal(t, 1+uint64(n-1)/bundleSize, uint64(pb.BundleCount()))
	require.Equal(t, keys[0], string(pb.UnsafeFirstSlice()))
	var it PrefixBytesIter
	it.Init(len(slices.MaxFunc(keys, func(a, b string) int { return len(a) - len(b) })), nil)
	for i := range n {
		if got := string(pb.At(i)); got != keys[i] {
			t.Fatalf("At(%d) = %q, want %q", i, got, keys[i])
		}
		pb.SetAt(&it, i)
		for j := i; j < n; j++ {
			if j > i {
				pb.SetNext(&it)
			}
			if got := string(it.Buf); got != keys[j] {
				t.Fatalf("SetAt(%d) then SetNext to row %d = %q, want %q", i, j, got, keys[j])
			}
		}
	}
	// Search returns the first row whose key is >= the search key.
	probes := []string{"", "zzz"}
	for _, k := range keys {
		probes = append(probes, k, k+"\x00", k[:len(k)-1])
	}
	for _, k := range probes {
		wantIdx := sort.SearchStrings(keys, k)
		wantEq := wantIdx < n && keys[wantIdx] == k
		if idx, eq := pb.Search([]byte(k)); idx != wantIdx || eq != wantEq {
			t.Fatalf("Search(%q) = (%d, %t), want (%d, %t)", k, idx, eq, wantIdx, wantEq)
		}
	}
}

// TestPrefixBytesWriterBundleSizes round-trips writer output with single, full
// and partial bundles, exercising the bundle boundaries SetAt, SetNext and
// Search derive (bundleEndOffsetIndex). On 64-bit platforms
// PrefixBytesBuilder.Init encodes a bundle size of 1<<32 as shift 32. Ported
// from ductone/pebble#10; v2's shift-31/32 decode compatibility is covered by
// prefix_bytes_test.go.
func TestPrefixBytesWriterBundleSizes(t *testing.T) {
	bundleSizes := []int{1, 2, 16}
	if bits.UintSize == 64 {
		for _, shift := range []uint{31, 32} {
			bundleSizes = append(bundleSizes, 1<<shift)
		}
	}
	for _, bundleSize := range bundleSizes {
		t.Run(fmt.Sprintf("bundle=%d", bundleSize), func(t *testing.T) {
			shift := bits.TrailingZeros64(uint64(bundleSize))
			for n := 1; n <= len(bundleBoundaryKeys); n++ {
				for _, rows := range []int{n, n - 1} {
					if rows == 0 {
						continue
					}
					buf := buildPrefixBytes(t, bundleSize, bundleBoundaryKeys[:n], rows)
					require.Equal(t, byte(shift), buf[0])
					f := binfmt.New(buf)
					tp := treeprinter.New()
					prefixBytesToBinFormatter(f, tp.Child("prefix-bytes"), rows, nil)
					require.Contains(t, tp.String(), fmt.Sprintf("bundle size: %d\n", bundleSize))

					pb, endOffset := DecodePrefixBytes(buf, 0, rows)
					require.Equal(t, uint32(len(buf)-1), endOffset)
					requirePrefixBytesKeys(t, &pb, uint64(bundleSize), bundleBoundaryKeys[:rows])
				}
			}
		})
	}
}
