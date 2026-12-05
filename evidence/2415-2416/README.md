# Reproduce #2415 and #2416 structural checks

The patches were run against `7c5510d1573dfb80ddc636a8e93de526f80a41ab`, the published head of [#2462](https://github.com/anaregdesign/lantern/pull/2462), with the Go toolchain pinned by that source. Each patch contains a paired test using deterministic fixture records. Apply one patch to a clean exact-source worktree.

```sh
git fetch origin work/2415-structural-evidence
evidence=$(git rev-parse FETCH_HEAD)
git worktree add --detach lantern-structural 7c5510d1573dfb80ddc636a8e93de526f80a41ab
git show "${evidence}:evidence/2415-2416/source-axis.patch" | git -C lantern-structural apply
cd lantern-structural
go test -race -shuffle=on ./server/provider -run '^TestGraphStoreStructuralSourceAxis$' -count=1 -v
```

For the other checks, use a clean worktree at the same commit and substitute the patch and test listed below. The Source and degree fixtures both touch the provider test file, so run them in separate clean worktrees.

| Patch | Go package | Test name |
| --- | --- | --- |
| `source-axis.patch` | `./server/provider` | `TestGraphStoreStructuralSourceAxis` |
| `degree-axis.patch` | `./server/provider` | `TestGraphStoreStructuralDegreeAxis` |
| `receipt-axis.patch` | `./server/internal/dataruntime` | `TestTarpReceiptRetentionIndependentGrowth` |
| `origin-axis.patch` | `./server/internal/dataruntime` | `TestHistoricalOriginStructuralAnchors` |
| `vertex-d4-axis.patch` | `./core/graphcache` | `TestVertexD4StructuralAnchors` |
| `search-axis.patch` | `./server/internal/dataruntime` | `TestTarpSearchUnrelatedIndexGrowthKeepsCertifiedBoundedPages` |
| `backup-writer-overlap.patch` | `./core/graphstore` | `TestHeldNativeBackupAndStagedWriterShareVolume` |

All seven passed under the race detector and shuffle. The selected scopes and observed counts are in the linked issue evidence. Aggregate memory qualification and performance comparison have separate completion conditions.

The existing `TestNativeTarpPhysicalENOSPC` in `server/internal/dataruntime/staged_publication_test.go` also passed for this app tree on Linux arm64. It requires an empty disposable filesystem on a separate mount and device of at most 256 MiB. Set `LANTERN_TEST_PHYSICAL_ENOSPC_DIR` to that mount and `LANTERN_TEST_PHYSICAL_ENOSPC_CONFIRM=disposable-fs-only`, then run `go test ./server/internal/dataruntime -run '^TestNativeTarpPhysicalENOSPC$' -count=1 -v`. The original test used a 192 MiB temporary filesystem and verified real ENOSPC plus `NotApplied` for startup expiry and retained peer Original. Both recovered after releasing capacity.

[#2415 verification](https://github.com/anaregdesign/lantern/issues/2415#issuecomment-7381021822) · [#2416 verification](https://github.com/anaregdesign/lantern/issues/2416#issuecomment-7409566079) · [implementation handoff](https://github.com/anaregdesign/lantern/issues/2415#issuecomment-7434765460)

## LGS6 and independent settled Vertices

The independent Vertex fixture passed on the published [#2463](https://github.com/anaregdesign/lantern/pull/2463) head `d0153c282fc4b170124ccdfa84a59e19230bb961`. Keep this exact source for the new patch.

```sh
git fetch origin work/2415-structural-evidence
evidence=$(git rev-parse FETCH_HEAD)
git worktree add --detach lantern-vertex-structural d0153c282fc4b170124ccdfa84a59e19230bb961
git show "${evidence}:evidence/2415-2416/vertex-axis-lgs6.patch" | git -C lantern-vertex-structural apply
cd lantern-vertex-structural
go test -p=1 -race -shuffle=on ./server/provider -run '^TestGraphStoreStructuralVertexAxis$' -count=1 -v
```

The case grows settled Vertices from 258 to 4,098 with a fixed 1:1 permanent/finite mix, zero Edges and Sources, two fixed hot rows, and the same caps and admitted concurrency. Both Full Receipt reopens retain zero resident Vertex and Edge descriptors. The first and retained-value continuation pages charge 11,091 B and 11,109 B respectively in each cell, under 16,384 B. The oversized request returns ResourceExhausted before it returns a response. Old point reads remain exact across growth, and the provider releases its read pins.

The original Source and degree fixtures also passed on the LGS6 production tree at `c56bee9e5aeb225d8eb42dbe0bd4babbcf2f68bb`. Apply the same named patches to that commit. Each touched only its paired test file. These checks cover the finite applied structures and requested work charges; process-wide memory and delayed partial masks retain separate worklist entries.

## LGS6 and independent settled Edges

Use the same exact `d0153c282fc4b170124ccdfa84a59e19230bb961` source and commands as the Vertex case above, substituting `edge-axis-lgs6.patch` and `TestGraphStoreStructuralEdgeAxis`. Apply it on its own clean checkout.

The separate Edge test fixes 4,096 permanent Vertex endpoints and both maximum and hot in/out degree at one. It grows disjoint Edges from 128 to 2,048, with one permanent explicit Source per Edge. Both actual Full Receipt reopens retain zero resident Vertex descriptors and Edge buckets. The fixed hot point read and one-step BFS return the same values. Both admitted traversals charge 7,468 B under 16,384 B; the refused query returns no response or retained pin, and the old pin sees the original exact count. Source total necessarily follows Edge count in this case; the earlier Source axis independently varies count inside one Edge.

## LGS6 and independent Contribution D4, Edge D3, and Edge D4

Use the same exact `d0153c282fc4b170124ccdfa84a59e19230bb961` source and commands as the Vertex case. For Contribution D4, substitute `contribution-d4-axis-lgs6.patch` and `TestGraphStoreStructuralContributionD4Axis`. For Edge D3 and D4, use `edge-floor-axes-lgs6.patch` and `TestGraphStoreStructuralEdgeFloorAxes`. Apply each patch in its own clean checkout.

Actual namespaced GraphOnly Full reopens grow each historical floor family independently from 128 to 2,048 selected rows with two fixed Vertices, one live Edge, one live Source, and the same causal cap of 2,048. The Contribution D4 heap and both Edge D4 heaps have zero length and capacity, position indexes are nil and the Edge D3 map is nil. All floor cells have zero retained read pins and the fixed Edge result remains exact. Selected point reads, D4 deadline companions and minima, and the old pin agree with each fixture. The Contribution D4 case also exercises a below-cap staged abort and a distinct ID refusal at capacity. The Edge D3 and D4 cases keep the alternate causal family empty and both verify zero pending edits after reopen. These results identify structural ownership at the selected cuts.

## LGS6 and active Receipt Original result width

Use the same exact `d0153c282fc4b170124ccdfa84a59e19230bb961` source in a clean checkout with `receipt-width-axis-lgs6.patch`.

```sh
go test -p=1 -race -count=1 -shuffle=on ./server/internal/dataruntime -run '^TestTarpReceiptOriginalResultWidthAtFixedCount$' -v
```

The certified namespaced Receipt profile holds 64 active Originals and a fixed Graph with 34 Vertices, one Edge, one Source and the same Origin and bounded relay shape. A 1-byte DeleteEdge result and a 4-byte AddEdge result produce 64 and 256 persisted result bytes. Total logical Receipt charges are 8,320 and 13,184 B. The remaining 4,672 B difference belongs to Add reverse bindings. The byte-over-limit Original is rejected before publication. Fixed eight-item status pages, the request item ceiling, native Snapshot Original bytes, exact duplicate results through Full reopen, zero resident Receipt entries and no leaked pins were verified. The case covers active results and in-process status/producer budgets. Current OIDC authorization and transport response accounting retain separate worklist conditions.

## LGS6 and Search matching set

Use the same exact source in its own clean checkout with `search-matching-set-lgs6.patch`.

```sh
go test -p=1 -race -count=3 -shuffle=on ./server/internal/dataruntime -run '^TestTarpDiskSearchMatchingSetAcrossSelectedCut$' -v
```

The GraphOnly namespaced corpus keeps 128 documents, 12 analyzed terms, 768 postings, one admitted search and fixed page, session and storage budgets. A selected native Snapshot changes the matching set from 8 to 120 with the initial hot rows unchanged. The query moves from 96 posting visits to a typed ResourceExhausted at visit 129 under a 128-visit limit, without a partial response. The old Graph pin and full-Vertex cursor preserve exact results. A complementary query succeeds after refusal and all Graph pins and disk-reader ownership are released. This case changes per-term document frequency while holding corpus and index size fixed. It exercises the native in-process Snapshot path.

## LGS6 and retired Receipt Original result width

Apply `receipt-width-axis-lgs6.patch` first and then `retired-receipt-width-axis-lgs6.patch` to the same exact source. Reuse the active Receipt test command above. The incremental patch adds the retired subcases.

The native selected retired baseline uses Originals from the active fixture and holds zero active receipts, 64 retired receipts in one epoch, and an empty selected Graph and Origin set. It preserves 64 and 256 result bytes and the fixed-cap logical charges across Full reopen, status, and the Snapshot producer. The persisted deadline makes the status NO_LONGER_PROVABLE, omits expired evidence from Snapshot, and a subsequent baseline removes the physical rows and epoch from the newly selected generation. An old pin keeps its exact copy. The input baseline uses the paired test codec.

The negative status-budget fixture finds that a handler call at the 10,000-item ceiling produces 1,740,000 or 1,770,000 protobuf bytes without invoking the existing work-byte reservation hook. Preserve this exact checkpoint when reproducing the gap. The transport has independent output admission, and the functional worklist still requires admission before status materialization.

## LGS6 and selected Vertex D3

Apply `vertex-d3-axis-lgs6.patch` in its own clean checkout at exact [#2463](https://github.com/anaregdesign/lantern/pull/2463) merge `f9c750e3c18ee94b0ae5c88a9cea085b40d244a5` (tree `7edece140c92656cbfd61b11e243adb8a37179f7`).

```sh
go test -p=1 -race -count=1 -shuffle=on ./server/provider -run '^TestGraphStoreSelectedVertexD3AtFixedBudget$' -v
```

The namespaced GraphOnly Full reopens select 128 and 2,048 permanent Vertex D3 floors with two fixed Vertices, one live Edge, one live Source, empty other causal families and the same causal/storage caps. Ordered and point reads stay exact, a stale Put cannot bypass the selected floor, and the fixed hot Edge is unchanged. An old pin sees 128 rows after native generation selection, while a current pin sees 2,048. Reopen leaves the resident D3 map and pending overlay empty, with no retained replay overlay or leaked read pin. The case uses the supported hidden generation builder and tests selection, ordinary causal admission and Full reopen.
