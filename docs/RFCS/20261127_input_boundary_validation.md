- Feature Name: Input-boundary validation for Pebble's encoded formats
- Status: draft for discussion
- Start Date: 2026-11-27
- Authors: TBD
- RFC PR: TBD
- Pebble Issues: TBD

# Summary

Every unchecked access to encoded bytes needs a proof of its physical extent,
logical index and buffer lifetime before the access. Use the cheapest proof at
the owning decoder: eagerly for a small fixed header, lazily for optional
payloads, or at an access point when scanning first would cost more. Reuse the
proof rather than adding bounds checks to every hot-path operation.

On invalid input, fail at the first proved boundary through the existing
corruption or assertion path (which may terminate the engine); never expose
a partial view or read beyond its buffer. This stack addresses malformed
encodings and unsafe access, not the size of otherwise valid data. It uses
Pebble's `Init`/`Decode` structure without changing the on-disk format or
introducing a general decoder framework.

# Motivation and scope

Pebble reads SSTables produced by its own writers, older writers, external
storage and ingestion, and bytes whose checksum may be valid despite malformed
contents. Some decoded columns deliberately use unchecked pointer arithmetic
for speed. Their correctness currently depends on several distributed facts:
page offsets in the common header, each column's physical width, byte-offset
ordering, relationships between columns, and the capacity of synthesized keys.
A check at only one of those layers does not establish the others.

At the source snapshot used for this draft (`cockroachdb/pebble` master
`f546ea1473b6003e1269b145a31d9506c586ff3e`),
[`BlockDecoder.Init`](../../sstable/colblk/block.go) stores the block and
decodes its fixed header; `DecodeColumn` passes the whole block to a column
decoder and compares its returned end with the next page start *afterward*.
Neither operation proves page confinement before the callback runs.
[`sstable.Reader`](../../sstable/reader.go) initializes metadata for the main
data/index/keyspan paths on a block read before caching it; optional tiering
columns decode lazily from either directly borrowed bytes or a retained block
handle. Inner payloads (for example tiered histogram values) have their own
validation boundary. These are distinct proof owners, not a single
once-before-cache guarantee for all subformats.

As prior art, the [fork's columnar hardening topic at `6df164f0`](https://github.com/ductone/pebble/commit/6df164f0a095144dcaf9924a61bbc6d635bdfab3)
adds earlier page-header and column bounds checks, plus materialization
repairs; none is in the pinned upstream master. A writer-produced excluded-key
case shows why `recorded maximum key length <= block length` can reject valid
blocks. The topic is a near-term fix, **not** proof that every format is safe.
Its v2.1.7-based [consumer integration line](https://github.com/ductone/pebble/tree/c1-integration-v2)
is separate from the upstream-master PR sequence below: that port must account
for master's `offset uint64, rows uint32` decoder signatures.

Merged changes illustrate a local style, not agreement on a new policy:
[#5856](https://github.com/cockroachdb/pebble/pull/5856) widened decoder
offsets and added two production bounds checks;
[#4664](https://github.com/cockroachdb/pebble/pull/4664) added
invariants-only caller checks; [#5093](https://github.com/cockroachdb/pebble/pull/5093)
removed a pointer to save per-block metadata; and
[#4346](https://github.com/cockroachdb/pebble/pull/4346) improved
corruption reporting with file context. Invariants checks catch programmer
misuse, but do not prove encoded extents in production. The proposed checks
extend the existing decoder idiom without changing global reporting.

## First proof matrix: unsigned columns

This matrix describes the pinned master baseline, not the separate hotfix.
Each implementation PR should extend it only for the consumers it migrates.

| Boundary and immediate caller | Baseline at `f546ea14` | Proposed proof owner |
| --- | --- | --- |
| [`BlockDecoder.Init`](../../sstable/colblk/block.go), called by data/index/keyspan metadata initializers or a direct decoder | Stores a slice and decodes the fixed header; it does not validate all page starts. | Check header size, version, column count and monotone page starts once, preserving alignment to the original block. |
| `DecodeColumn` calling `DecodeUnsafeUints` | Passes the whole block, then compares the returned offset with the next page. A decoder can construct an unsafe view before that comparison. | Pass a proved page extent to the decoder, allow only an explicitly non-dereferenced sentinel byte, and require an exact decoded end. |
| [`DecodeUnsafeUints`](../../sstable/colblk/unsafe_uints.go) constructing its pointer | A Go bounds check for `&b[off]` does not prove `rows * width` bytes are present; a delta base and alignment also advance the cursor. | Prove base/alignment/width and whole physical span before pointer construction; width zero checks the constant once and needs no row scan. |
| `UnsafeUints.At` and `UnsafeOffsets.At2`, reached by seeks/iteration and dependent columns | Indexing uses unchecked pointer arithmetic; a valid encoded span alone does not prove caller indexes. | Owning iterator or dependent decoder establishes row/adjacent-index range; pin an immutable block while the view remains live. |
| `RawBytes` consuming `UnsafeOffsets` | It bounds only the final offset; intermediate offsets can be unordered, and accessors use unchecked addresses. | Scan relevant offsets once if justified, or bounds-check dependent consumers, including per-row value reads and key materialization; compare warm per-row cost with cold scan cost. Width-zero offsets need no scan. |

The metadata callbacks recover initialization panics as corruption, but they
cannot undo an unsafe access. An optional lazily decoded column has its own
first-use proof even when the surrounding block was cached successfully.

# Boundary contract

A format review records three distinct quantities for each field: its encoded
byte extent, its logical count, and the buffer an accessor may address.
Allocations for otherwise valid values are a separate concern. The following
rules apply to a *validated view*, not to an arbitrary `[]byte`:

- **Physical extent.** Validate `start <= len(buf)` and
  `size <= len(buf)-start` before computing an exclusive `end` or narrowing
  to `int` or `uint32`. Prove the complete page and element extents, including
  alignment relative to the original block. The page's exclusive end may be
  used to form an empty Go slice, but `&buf[end]` needs a *real addressable
  byte*; an adjacent-page or trailing byte borrowed solely as a sentinel
  must never be dereferenced as page content. Avoid forming an unsafe pointer
  before its address is proved to lie within the underlying allocation.
  A direct exact-sized buffer can end in an empty value: form that empty view
  from an address within the allocation, not a one-past pointer.
- **Logical extent.** Check row/count conversions, including independent
  counts in custom headers, and `count+1` before use. Positive-width
  `count <= available/width` bounds the physical column; a dependent-offset
  scan, when chosen, is O(rows) per initialization. Width zero has no per-row
  bytes: check the constant (including a delta base) once, never loop over
  an unencoded logical count. `At(row)` still requires `0 <= row < count`;
  adjacent reads need both indexes valid without overflowing the addition.
  A width-zero column may still claim a count that does not fit the accessor's
  `int` row representation; reject it before narrowing or decoding a dependent
  column, without scanning the unencoded rows.
- **Cross-column extent.** Validate offset monotonicity, summary-bit targets,
  bundle/prefix relationships and keyspan boundary indices against the
  columns they will index before exposing their unchecked accessors. A final
  offset does not establish that intermediate offsets are ordered. For
  remapped values, distinguish the physical block's rows from the virtual
  block's interval; a neighbouring mapping may imply the latter bound.
- **Output extent.** Prove `start <= end` before subtracting untrusted
  offsets, then sum component lengths without narrowing or overflow. Slice
  the actual destination before every built-in unsafe store, including
  synthetic bytes and `SetNext` transitions. A header maximum is an
  allocation hint, not evidence that a store fits. Registered `KeySchema`
  implementations are trusted code acting on untrusted block fields; Pebble
  currently promises their `KeySeeker` a sufficiently large caller buffer.
  Do not shrink that buffer below its recorded maximum for a valid custom
  schema without a proved schema-specific expansion bound. Built-ins must
  check actual writes, but arbitrary custom unsafe code is not covered until
  a compatible capacity contract and migration path are agreed. Do not claim
  engine-wide safety for those schemas yet.
- **Lifetime and mutability.** Cached decoder metadata shares its block's
  allocation and is live only while the handle is retained; direct `Init`
  borrows the caller's bytes until the last view is discarded. For example,
  the uncompressed aligned suffix-rewriter path can decode a block aliasing
  its caller's slice. Neither a handle nor a checked constructor prevents
  mutation through another alias. Require immutability while a view is live;
  an entry point that cannot enforce this may need an owned copy. Mutation
  requires exclusive access and invalidation of *all* old views before
  revalidation. Do not put pointers to separate allocations into opaque
  metadata that the GC cannot trace, and measure cache size classes if
  metadata grows.

The proof lives in the `Decode*`/`Init` constructor shared by cached, direct,
and lazy callers; it cannot rely on a metadata callback having run. An
optional or nested decoder proves its own fields before first use. A failed
constructor must not publish a cache value, set a lazy-ready flag, or let
callers reuse a partial view. Keep the current decoder assertion style;
convert panics to contextual corruption errors at applicable API boundaries,
auditing direct call sites separately. Recovery cannot undo an unsafe access,
and a Go bounds panic is preferable to one but not a reason to keep reading.

## Choosing a validation tool

| Field/use | Default tool | When to choose another |
| --- | --- | --- |
| Fixed header and page table | Eager checked arithmetic in `BlockDecoder.Init`, O(columns). | None if the fields select later pointer addresses. |
| Physical column | Check its complete extent in its `Decode*` constructor, once per constructed view. | A lazy column runs the same constructor at first use, not on every iterator step. |
| Dependent offsets or indexes | Prefer a one-time scan before unchecked consumers; zero-width constants stay O(1). | Only if cold-read cost is unacceptable, benchmark complete checked-consumer coverage against the scan; per-row checks can hurt hot iteration. |
| Optional nested payload | Decode at first use under the owning handle/borrow; publish sibling views together only after all succeed. Tiering currently memoizes per iterator, not cache entry. | Warm iterator first use may repeat page validation; benchmark before adding cached metadata or an unchecked reuse path. |
| Materialized output | Check the real destination before each unsafe write, with length arithmetic checked first. | Use a safe slice/copy when a proof is harder to maintain than its measured cost. |

For each migrated family, record the first unchecked use, owning constructor
or consumer, validation timing, lifetime, failure path, and cold/warm cost.
For each new rejection, show why the writer (including a partial `Finish`) and
supported older formats cannot emit it. Prove any bound derived from encoded
bytes in production; retain invariants-only checks for programmer misuse.
This is a review rule, not a runtime descriptor or global recovery mechanism.
Preserve exported constructor signatures when existing callers may use them
as method values. If a reader needs an error where `Init` historically
panicked, a small checked entry point can return contextual corruption while
the original `Init` safely panics on malformed bytes.

## Proposed factoring, without per-row overhead

Start with a small package-local range check: compare offset with the slice
length, then size with the remaining bytes, before adding or narrowing.
The proved slice bounds also establish that the result fits `int`. Use
existing decoder assertions rather than an error-returning wrapper around
every hot operation. An exclusive end permits an empty slice, but not
`&buf[end]` without an actual padding or adjacent sentinel byte; alignment
remains relative to the original block.

Keep checks in existing `Init`/`Decode*` constructors and the dependent
consumer that owns the invariant. Keep proven `UnsafeUints.At` and
`RawBytes.At` fast, but make row-index preconditions explicit at their
callers. Do not add a cached descriptor or per-column allocation by default:
opaque metadata cannot trace separate pointers and even a larger inline
descriptor can change cache allocation size classes. If a shared helper
obscures a format-specific proof or costs more, retain a few direct checks.
Comments belong on non-obvious contracts (sentinel, lifetime, width-zero,
unchecked accessor), with tests carrying the malformed-input examples.

## Scope boundary: malformed data, not resource limits

This stack rejects inconsistent encoded extents, overflowing address
arithmetic, out-of-range dependent indexes, unordered offsets and unsafe
output stores *before* their unchecked use. Reject an input extent that
cannot fit the encoded buffer before constructing its view or allocating
solely to decode that known-impossible extent. Grow the output buffer or
fail before an unsafe store that would exceed its actual capacity. A panic
or error at that boundary is preferable to reading or writing outside the
allocation.

Large is not by itself malformed. A very large value (even 5 GiB if its
format supports that length), a format-valid large block handle, or a
width-zero column representing many logical rows is not rejected merely
for its size. Decoding valid data may exhaust memory or CPU under existing
behavior; preventing that is a separate resource-budget and
availability effort, not a success criterion for this stack. This does
not excuse integer overflow or out-of-bounds access, and new validation
must not loop over an unencoded logical count just to prove it safe.
Avoid inventing a compressed-size-to-row-count cap.

Any future policy for large decompressed output, handles or materialized
spans needs its own compatibility evidence, limits and failure semantics.
It should not be hidden in a bounds helper or gate these input-safety PRs.

Keep new validation work on valid inputs distinct from resource limits:
measure it against representative reads and disclose outliers. A pathological
slowdown may warrant a separate optimization without weakening the bounds
proof or adding an arbitrary size cap.

The fork's [RawBytes offsets PR #9](https://github.com/ductone/pebble/pull/9)
measured metadata initialization at 122 ns before versus 4.84 µs after
for a 3,400-row block; warm iteration was within noise. On an in-memory
copy/checksum/decompress/init/seek miss, the same block changed from 7.32 to
12.40 µs with MinLZ and 10.61 to 15.31 µs with Snappy on arm64. A
237-row miss was within decompression noise. This is a material dense-block
CPU trade-off, not a reason to leave unchecked offsets or assume I/O hides it.
The specialized scan measured 0.46 ns/offset versus 0.64 for a plain loop;
keep the fast path measurable rather than promising universal neutrality.

# Proposed upstream PR stack

This fork RFC is a design and tracking aid, not an upstream policy prerequisite.
Submit small, independently useful implementation PRs, each with malformed
and valid-writer tests and a benchmark where a hot path changes. Port only
the relevant fork-topic changes onto master, adapting its decoder signatures;
do not ask reviewers to accept the whole architecture before the first fix.

| PR | Independently useful change | Required check |
| --- | --- | --- |
| 1. Output capacity | Match the existing built-in untyped-suffix idiom: slice the destination before the MVCC suffix stores. Widen synthetic prefix/recorded-max/suffix arithmetic before narrowing, without shrinking valid custom-schema capacity or adding a clamp. | In default builds, test wall-only (+10) and wall+logical (+14) output with exact-fit and restricted-capacity canaries; exercise length overflow in both iterator initializers without huge allocations. |
| 2. Page and uint extents | Complete the physical checks begun in #5856: validate page starts in `BlockDecoder.Init`, confine `DecodeColumn` before its callback, and bound `DecodeUnsafeUints` before returning an unsafe view. Adapt shared callers; assign lazy tiering views together after both decode, in a small companion commit. | A malformed-block table failing on master, valid writer/old block fixtures, zero-row padding, width-zero/delta base, direct/cached reads, a tiering-second-column failure followed by reinit, `GOARCH=386` build, decoder and warm-tiering first-use benchmarks. |
| 3. RawBytes offsets | Check monotonicity once in the `RawBytes` constructor before returning unchecked accessors; skip the scan for width-zero constants. A per-row checked-consumer design is fallback only if measured cold misses make the scan unacceptable and *every* dependent path is covered. | Compare a cold block load plus sparse seek with warm `BenchmarkDataBlockIter` reads on the same writer blocks; test nonmonotone offsets, decoded values and contextual cached corruption. |

If the hotfix lands upstream first, reuse its tested checks. The master module
is `github.com/cockroachdb/pebble`, while C1 consumes
`github.com/cockroachdb/pebble/v2`: master cannot replace the v2 module as a
drop-in. The existing v2 fork already covers some columnar and bitmap checks;
port only missing, relevant fixes onto its integration line and test that port
independently. Track the fork's release delta and exit separately. Code review
and technical CI never grant merge authority.

For the C1 replace, include every applicable safety slice in one tested v2
integration revision rather than copying the master module. Existing v2
patches already cover portions of the master stack; port missing behavior
without re-implementing an equivalent check. C1's Baton SDK does not override
`ValueSeparationPolicy`: although its default disables writing separated
values, it does not set `TargetGarbageRatio >= 1`, the condition that disables
rewrites. A supplied database with blob files may therefore reach the
liveness decoder through blob-file rewrite. Keep that v2-specific path in the
integration test plan, while omitting master-only tiering and nonexistent v2
ingest/level-checker liveness callers. The integration revision is a candidate
until its v2 tests and C1 consumers pass; neither a master PR nor a source
diff proves the C1 vendor pin works.

The fork's `c1-integration-input-boundaries-v2-next` branch is a tested v2
integration candidate, not a substitute for the independent master PRs. Its
new checks preserve v2 signatures, but master benchmarks do not measure the
combined v2 hot paths; characterize those separately. On 386, the inherited
v2 PrefixBytes constructor still rejects sufficiently large single bundles
with encoded shifts 31/32 even though a 64-bit writer can emit them. The
new saturating bundle arithmetic does not remove that compatibility gate.
Treat this as a separate valid-input portability follow-up requiring 386
runtime tests, not as proof of a memory-bounds failure or a reason to weaken
the checks already exercised on arm64.

## Source-backed follow-up slices

These are candidate fork PRs, not claims that source inspection has reproduced
each failure. Start each with a malformed fixture reaching the named boundary,
then preserve valid writer output. The fork's default branch is `master`, not
`main`: independent PRs target it; genuinely dependent reviews target the
previous topic branch until the series is assembled. Do not duplicate earlier
patches, open upstream PRs or merge PRs as part of this work. PRs 1–3 above
remain the columnar foundation.

1. **Block handles (independent, tiny).** `sstable/block.DecodeHandle`
   slices `src[n:]` before checking whether `binary.Uvarint` returned a
   negative count for an overflowing first varint. Check both counts before
   using them and retain the documented `(Handle{}, 0)` invalid-input
   contract. Test an overflowing first and second varint plus a writer
   round trip; existing callers should still report corruption. No hot-path
   benchmark is needed for this change.
2. **Blob remapping (independent, small).** The writer's
   `indexBlockEncoder.AddVirtualBlockMapping` puts the gap sentinel in the
   *low* 32 bits; `cachedReader.GetUnsafeValue` compares the decoded
   *high* half, so that check never catches a referenced gap. Preserve
   writer-produced gap entries but reject a reference to one before using
   `indexBlockDecoder.BlockHandle`. Prove virtual/physical block indexes and
   adjacent offset order before their unchecked reads or subtraction.
   Check `ValueID + valueIDOffset` in widened arithmetic against both the
   loaded physical row count and the virtual interval implied by the next
   non-gap mapping within that block. Cache the resolved bound with the
   current virtual ID; measure alternating IDs across long gaps as well as
   same-ID warm hits before accepting a per-switch gap scan. Exercise a
   rewritten file with gaps and two live virtual blocks in one physical
   block, valid repeat fetches and invalid virtual/value IDs; require
   contextual fetch errors.
3. **Blob and value-block handle bytes (two independent PRs).** In
   `sstable/blob/handle.go` and `sstable/valblk/valblk.go`, the respective
   preface and suffix decoders load up to four continuation bytes via
   `unsafe.Add` without checking `len(src)`. Preserve the short valid
   fast path; fall back to checked decode for truncated encodings, or prove
   each byte before use. Test truncation at each varint position with a
   restricted-capacity canary, both eager handle creation and lazy
   `ValueFetcher.FetchHandle` / `valblk` fetch, and existing writer round
   trips. Preserve exported signatures by default; use a checked entry point
   where a caller must return corruption instead of a safe panic. Benchmark
   valid handle-heavy iteration, not just an isolated cold decoder.
4. **Row-block framing (staged).** First bound the independent `RawIter`
   metadata/properties path: trailer, restarts, entry varints and key/value
   spans, including empty `First`/`Last`/`SeekGE`, reverse iteration and
   direct reader error conversion. It need not change data-block iterators or
   cache metadata. Then cover `Iter`'s entry and restart-seek paths, including
   `nextPrefixV3`, before claiming row data/index/keyspan protection. A
   one-pass block-load proof could preserve hot loops, but requires evidence
   for direct initialization, legacy full-key sharing, v3 value-prefix
   *data* blocks, and the provenance of any cached validation marker across
   block kinds and pooled buffers. Do not trust an untyped marker merely
   because a cache hit returned it. Keep external value-handle decoding a
   separate nested proof; a bounded row value does not bound its handle.
   Test writer blocks with multiple restarts and empty blocks, corrupted
   offsets and 1–5-byte varints; compare cold block load and warm
   `SeekGE`/`SeekLT`/`Next`/`Prev` before choosing a one-time scan over
   checked consumers. Safe panics may remain where no read escapes the block.
   Row blocks still serve older table formats.
5. **Prefix bundle arithmetic (after PRs 2–3).**
   `DecodePrefixBytes` reads an untrusted bundle shift; `bundleCalc` derives
   counts and indexes consumed by `PrefixBytes.SetAt`, `SetNext`,
   `UnsafeFirstSlice` and `Search`. Prove the derived offset indexes in
   representable arithmetic before unchecked access, preserving the
   block-wide shared prefix stored at offset zero. The writer's
   `TrailingZeros32` encodes shift 32 for a 64-bit bundle size of `1<<32`.
   The initial v2 hotfix rejected that writer-valid shift; the separate
   [fork v2 compatibility PR #8](https://github.com/ductone/pebble/pull/8)
   covers writer-valid shifts 31/32 with single-bundle normalization for
   representable 32-bit readers (386 runtime untested).
   Preserve shift 32 on master. On 32-bit, prove indexes actually
   dereferenced, not a final partial bundle's unused sentinel.
   Mutate shifts and index counts, test single/partial bundles and duplicate
   keys across boundaries against writer output; benchmark cold decode
   only if it gains more than an O(1) check.
6. **Bitmap summary targets (after PR 2).** `DecodeBitmap` proves the
   encoded nonzero bitmap's size, but `SeekSetBitGE/LE` can use a
   summary-selected primary word through unchecked `data.At`. Reject
   nonexistent targets and nonzero padding past `bitCount`; zero encoding
   remains O(1). Full summary equality also prevents a stale clear bit
   from hiding real rows. The fork PR uses a one-time equality scan rather
   than a per-seek check: measure that choice at decoder init and on actual
   cold block loads before treating its cost as negligible. Test writer
   zero/dense/sparse bitmaps at 63/64/65 bits, corrupt tail-summary and
   padding bits, and forward/reverse seeks.
7. **Keyspan boundary indexes (after PRs 2–3).**
   [Fork PR #11](https://github.com/ductone/pebble/pull/11) checks the
   logical indexes and five-column schema after decoding the columns.
   `keyspanIter.materializeSpan` uses boundary indexes to access trailers,
   suffixes and values; nondecreasing indexes within the key-row count
   permit equal-index gaps. Width-zero constants take O(1) validation.
   The PR is independently reviewable but not a complete malformed-block
   safety proof on master: physical page reads and RawBytes intermediate
   offsets still depend on PRs 2–3. A 1,000-span init measured 50.49 ns
   before versus 1.968 µs after; warm keyspan seeks stayed near baseline.
   Test the combined #7+#9+#11 tree and retain writer gapped/empty spans,
   bad indexes and `First/Last/SeekGE/SeekLT/Next/Prev` coverage.
   `Layout.Describe` also calls `KeyspanDecoder.Init` directly without
   recovering a corruption panic; converting that diagnostic call site's
   error is a separate follow-up, not a claim of PR #11.
8. **Direct and nested error boundaries (dependent on PR 3).**
   `ReferenceLivenessBlockDecoder.Init` executes after a no-op cache
   metadata initializer in ingest, blob rewrite, level checking and layout.
   Its own minimum-size check and PR #9's RawBytes offsets proof must
   precede any claim that an inflated row count or decreasing offset cannot
   cause an unchecked read; PR #7 adds generic page confinement. Stack the
   liveness PR on #9, test writer-built blocks with an inflated row count
   and intermediate offset inversion both directly and through ingest/rewrite,
   and verify the combined #7+#9+liveness tree before a C1 port.
   Check `refID < Rows()` before `LivenessAtReference` and validate bitmap
   size before slicing. On 386 a writer-valid final bit at `MaxInt32` uses
   `MaxInt32+1` as the exclusive bit count: keep cursor arithmetic widened
   and narrow only a proven yielded index. Ingest must close remaining
   readables when a nested record fails, with table/ref context.
   Bitmap validation may be O(encoded bytes) while iteration over encoded
   set bits remains proportional to those claimed bits; a separate resource
   policy must not be smuggled into this stack. A separate reader-open PR
   may wrap `decodePropertiesBlock` and columnar metaindex direct
   initialization if a malformed fixture proves an escaping assertion.
   The histogram describer is another conditional caller, not part of the
   liveness PR by default.

Seed constructor fuzz targets with writer-produced blocks and mutated
counts, shifts, offsets and truncated varints in their owning PRs once
the regression is fixed. Add row-block targets after its guards. WAL
`record.Reader` and MANIFEST `VersionEdit.Decode` did not show an `unsafe`
decoder in this initial source survey: audit their error contracts and
write a format-specific target only with a proved gap. MANIFEST variable
lengths may drive large allocations; constrain the *fuzz harness* without
adding a production size cap under this RFC. No fake no-op PR is needed
when an audit finds no relevant defect.

Error conversion is separate from the memory-safety proof:

| Entry path | Current reader behavior | Proposed policy |
| --- | --- | --- |
| Cached columnar data/index/keyspan | Metadata init runs at block load and recovers decoder panics as corruption. | Keep contextual errors; the constructors still prove bounds for direct callers. |
| Direct `Init`/`Decode*`, including suffix rewriting and liveness | Can run without a reader metadata callback or its recovery. | Establish proof in that same constructor; document/assert or wrap at the public call site, without continuing after failure. |
| Lazy tiering or nested key/value payload | Decodes after surrounding block initialization, sometimes from a direct borrow; the two tiering views are assigned separately and an assertion may escape during iteration. | Validate before first use; decode sibling views into locals and assign together, then handle failure at that caller's API boundary without treating a partial view as ready. |
| Metaindex, filter, value or blob-reference liveness block reads | Some block reads use a no-op metadata initializer. | Validate in each actual consumer; a checksum and successful cache insert are not a decoded-view proof. |

The existing corruption listener may terminate the process by default; an
error return or recovered assertion does not promise continued operation.

# Validation and performance plan

For each PR, pair valid writer and historical output with focused field
mutations. Distinguish constructor rejection, contextual reader error, and
successful writer round trip. For accepted fixtures compare decoded rows
with a safe reference and exercise seeks, synthetic transforms, and optional
first-use paths. A canary around a restricted output buffer catches a
store-before-slice regression that a later panic would conceal. Run those
tests in default as well as invariants builds; never print bytes outside
the fixture.

Reuse a package-local writer-fixture mutator or canary helper once multiple
tests need it; keep the encoded-format oracle visible at each test site. A
shared fixture helper is not a validated-block type or a substitute for a
real reader-open test.

- Cover empty/adjacent pages and real padding, width-zero uints and offsets
  with large logical counts, truncated positive widths, bitmap summaries,
  custom-header counts, nonmonotone offsets and dependent indexes. Check
  direct/handle paths and old writer output. Build the shared decoder
  signature changes for `GOARCH=386` as well as the normal target; cover
  both endian accessor implementations where supported.
- Upstream master at the pinned base has no Go `Fuzz*` targets. Add small
  fuzz targets at each constructor boundary (including direct/lazy paths),
  seeded with writer-produced blocks and mutated widths, counts, offsets and
  nested fields. Follow the first three PRs with format-specific targets for
  row blocks, blob/value handles, WAL, MANIFEST and batches. Agree on corpus
  ownership and CI time budget with maintainers. Bound materialization
  inside the fuzz harness to keep CI usable, not by changing the decoder's
  acceptance policy; `checkptr=2`, invariants and canaries complement, but
  cannot replace, a reviewable unsafe-access proof.
- Benchmark against a pinned base on the same runner, interleaving repeated
  runs with `benchstat`, `-benchmem` and profiles for material changes.
  Existing `BenchmarkDataBlockDecoderInit`, `BenchmarkDataBlockIter`,
  `BenchmarkRawBytes`, `BenchmarkUnsafeUints` and
  `BenchmarkKeyspanBlock_RangeDeletions` cover decoder and iterator microbenchmarks.
  Add a cold-cache block-load benchmark that forces metadata initialization:
  positive-width offset validation is O(rows) *per cache miss*, potentially
  the dominant new cost. Compare it with checked-consumer access and with a
  warm handle; isolate optional tiering first use and transforms. In the
  bitmap PR, full summary equality measured about 0.7 ns per primary word
  and +7.6% at in-memory `DataBlockDecoderInit`; in-memory reader cold seeks
  did not resolve an effect within roughly 10–14% noise. This does not
  measure the later RawBytes scan. Hold width-zero encoded bytes constant
  while varying claimed rows to catch accidental O(rows) initialization.
  Record ns/op, B/op, allocs/op, throughput and cache bytes/block or size
  class, with sample size/noise.
  A writer-produced v2 rewritten blob file with two live virtual IDs in one
  physical block exposes an additional case: alternating IDs replays the
  next-live gap scan on each switch. In a warm-cache benchmark, 4,096 gaps
  raised fetch time from about 85 ns to 4.5 µs; 65,536 gaps took about
  70.6 µs. Ordinary fetches were within 0–3% of baseline; disk cost and
  the master-branch implementation were not measured. Keep the bounds proof
  and disclose this case; a bounded per-fetcher memo may be a separate
  optimization. Do not build a dense per-file table from the untrusted virtual
  count: a zero-width mapping can claim billions of IDs in a small block.
  Any one-time index must first derive its count from encoded bytes and
  account for its retained heap. Neither optimization gates the bounds fix.
  The combined v2 candidate was also compared against its preceding `e9ad`
  pin in eight interleaved arm64 benchmark rounds. Warm sequential iteration,
  `RawBytes.At`, and PrefixBytes iteration were within noise and allocation
  counts did not change. Low-noise column-block seeks rose 3.4–5.5%, keyspan
  `Next` 2.9–4.1%, and metadata `PropertiesLoad` 3.8%. This is not a C1
  workload or cold-load measurement. Keep the seek cost visible for a focused
  follow-up; require a source-backed, measured alternative before making the
  unsafe-bounds checks more complex solely to chase a few percent.
  First isolate the `RawBytes.Slice` guard in a one-change benchmark; lost
  inlining alone does not attribute the seek cost. Keep its exact-end empty
  slice anchor. A start-zero-only accessor could retain the general contract;
  moving the guard into `DecodeRawBytes` instead would reject exact-size
  direct buffers and requires a full caller audit and explicit contract change.
  Neither speculative change gates the bounds fix or C1 review.
- Preserve iteration speed and avoid extra steady-state allocations. Prefer
  one-time constructor validation; use per-row checks only after measuring
  a cold-read regression and proving every dependent path. No initialization
  loop may scale with an unencoded width-zero logical count. Treat a
  repeatable slowdown as a design checkpoint, not automatic acceptance.

# Compatibility, rollout, and alternatives

No on-disk version bump is proposed. Checks may reject malformed blocks sooner;
existing writer-produced and supported old files must still decode. Stage each
implementation PR with its writer-compatibility tests, benchmark deltas and
recorded error-surface changes. Keep the consumer fork pin reproducible; sync
only the landed upstream fixes needed by that consumer, and do not confuse
technical CI with approval, merge or a deployed runtime exercise.

Fuzzing alone discovers cases but does not establish a reusable proof.
Checksums and writer output do not validate encoded extents; a blanket
`rows <= len(block)` check rejects valid width-zero columns. Global panic
recovery cannot undo an unsafe read. Prefer local checks in the existing
constructors, with checked dependent consumers only when a measured
constructor scan costs too much and every consumer is covered.

# Open questions for reviewers

1. When do eager offset scans beat checked consumers on representative
   cache-miss workloads? Which exact callers can be proved safe either way?
2. What compatible contract can require custom `KeySeeker` implementations
   to check real output capacity before unsafe stores? Could an optional
   expansion bound or test-only conformance helper help? Until resolved,
   preserve at least the existing recorded capacity for valid custom files
   and exclude arbitrary unsafe schema code from the engine-wide claim.
3. May lazy tiering reuse a cached page-table proof, or must it re-prove
   on each iterator's first use? An inline metadata change may enlarge every
   cached block; measure that against first-use cost.
4. Which direct borrowed-slice paths, beginning with suffix rewriting, can
   guarantee immutability for the lifetime of every view?
5. Who owns the first constructor fuzz corpus and CI budget? Which small
   benchmark set can detect cold-read, lazy-first-use and warm-iterator costs?
