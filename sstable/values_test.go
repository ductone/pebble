// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package sstable

import (
	"bytes"
	"context"
	"testing"

	"github.com/cockroachdb/crlib/testutils/leaktest"
	"github.com/cockroachdb/errors"
	"github.com/cockroachdb/pebble/internal/base"
	"github.com/cockroachdb/pebble/sstable/blob"
	"github.com/cockroachdb/pebble/sstable/block"
	"github.com/stretchr/testify/require"
)

type singleBlobReference base.BlobFileID

func (r singleBlobReference) BlobFileIDByID(base.BlobReferenceID) base.BlobFileID {
	return base.BlobFileID(r)
}

func (r singleBlobReference) IDByBlobFileID(base.BlobFileID) (base.BlobReferenceID, bool) {
	return 0, true
}

type identityBlobFileMapping struct{}

func (identityBlobFileMapping) Lookup(id base.BlobFileID) (base.ObjectInfo, bool) {
	return base.ObjectInfoLiteral{FileType: base.FileTypeBlob, DiskFileNum: base.DiskFileNum(id)}, true
}

// recordingBlobReaderProvider counts blob file opens and fails them.
type recordingBlobReaderProvider struct {
	opens int
}

var errStubBlobOpen = errors.New("stub blob file open")

func (p *recordingBlobReaderProvider) GetValueReader(
	context.Context, base.ObjectInfo, block.InitFileReadStats,
) (blob.ValueReader, func(), error) {
	p.opens++
	return nil, nil, errStubBlobOpen
}

// withCanary returns a copy of b with len == cap, backed by bytes that would
// complete any varint b truncates, so an out-of-bounds read is observable.
func withCanary(b []byte) []byte {
	backing := bytes.Repeat([]byte{0x01}, len(b)+8)
	copy(backing, b)
	return backing[:len(b):len(b)]
}

// TestBlobHandleCorruptDecode checks the eager (InternalValue construction)
// and lazy (ValueFetcher.FetchHandle) paths for inline blob handles. A corrupt
// preface panics with a corruption error from blob.DecodeInlineHandlePreface;
// a corrupt suffix is returned as a corruption error on fetch, before the blob
// file is opened.
func TestBlobHandleCorruptDecode(t *testing.T) {
	defer leaktest.AfterTest(t)()
	prefix := byte(block.BlobValueHandlePrefix(false /* setHasSameKeyPrefix */, 3))
	rp := &recordingBlobReaderProvider{}
	vf := &blob.ValueFetcher{}
	vf.Init(identityBlobFileMapping{}, rp, block.ReadEnv{}, 1)
	defer func() { require.NoError(t, vf.Close()) }()
	c := &defaultInternalValueConstructor{
		blobContext: TableBlobContext{ValueFetcher: vf, References: singleBlobReference(9)},
		env:         &block.ReadEnv{},
	}

	for _, enc := range [][]byte{{}, {0x01}, {0x01, 0xff, 0xff}, {0xff, 0xff, 0xff, 0xff, 0x10, 0x01, 0x01, 0x01}} {
		err := base.CatchErrorPanic(func() error {
			c.GetInternalValueForPrefixAndValueHandle(withCanary(append([]byte{prefix}, enc...)))
			return nil
		})
		require.True(t, base.IsCorruptionError(err), "%x: %v", enc, err)
		require.ErrorContains(t, err, "corrupt blob handle")
	}

	for _, suffix := range [][]byte{{}, {0x05, 0xff, 0xff}, {0x01, 0xff, 0xff, 0xff, 0xff, 0x80}} {
		// Reference ID 0 and a valid value length of 300.
		iv := c.GetInternalValueForPrefixAndValueHandle(withCanary(append([]byte{prefix, 0x00, 0xac, 0x02}, suffix...)))
		lv := iv.LazyValue()
		require.Equal(t, 300, lv.Len())
		_, _, err := lv.Value(nil)
		require.True(t, base.IsCorruptionError(err), "%x: %v", suffix, err)
		require.ErrorContains(t, err, "blob file B000009: pebble: corrupt blob handle")
	}
	require.Zero(t, rp.opens)

	// A valid handle proceeds to open the blob file.
	iv := c.GetInternalValueForPrefixAndValueHandle([]byte{prefix, 0x00, 0xac, 0x02, 0x03, 0x04})
	lv := iv.LazyValue()
	_, _, err := lv.Value(nil)
	require.ErrorIs(t, err, errStubBlobOpen)
	require.Equal(t, 1, rp.opens)
}
