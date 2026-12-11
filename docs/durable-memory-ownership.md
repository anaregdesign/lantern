# Durable data and memory ownership

This inventory records current state owners and implementation evidence for [#2415] and [#2416]. The [GraphStore specification](specification.md) defines the target. Its fixed working-set budget applies during startup, repair, Snapshot, Backup, restore and generation replacement as well as steady serving.

[#2415]: https://github.com/anaregdesign/lantern/issues/2415
[#2416]: https://github.com/anaregdesign/lantern/issues/2416

The process budget counts base state, all live and retiring Tarp and Lantern caches, admitted operation workspaces, bounded pending and service state, and measured overhead. Logical bytes, live Go heap, peak heap, RSS and cgroup anon/file memory are separate measurements. An entry transferred to a borrower remains part of the process footprint until the borrower releases it.

## Committed and accepted state

| State | Current authority and lifecycle | Resident cost and target owner |
| --- | --- | --- |
| Selected graph cut | The [GraphStore DB](../core/graphstore/db.go) owns the Tarp handle, selected manifest and physical revision. The [Executor](../server/internal/dataruntime/executor.go) admits the cut and certifies visibility. A ReadView owns a pin until Close. | GraphStore accounts for active and retired generation pins, database/engine resources and reclaim. The request or lifecycle workflow owns when a pin can be acquired and how long it is borrowed. |
| Vertex, Edge and Source | GraphStore holds physical rows. Namespaced GraphOnly and Receipt providers certify durable topology on fresh boot, reopen and supported native selection. Reopen normalizes expired rows on bounded writer cuts. [GraphCache](../core/graphcache/cache.go) owns accepted edits and applied occupancy counts. It checks selected degree and original membership before changing topology. | Tarp holds settled Edge headers, adjacency and eligible finite and permanent Vertex descriptors. The LGS8 Vertex header provides liveness and attachment metadata on the same cut as the primary row. The Edge header selects the Source incarnation. Release a touched descriptor after the exact publication or original repair confirms the required header and incidence. Core owns liveness, causal rules and ordered Source folding. |
| D3 and D4 causal metadata | Certified GraphStore rows own settled Vertex and Contribution D4 membership and deadlines. [GraphCache](../core/graphcache/causal_capacity.go) owns accepted edits and applied counts. The Edge witness binds D3/D4 to its durable census. | Core owns exact identities, byte counts and retirement semantics. Expiry revalidates the chosen rows on the writer cut. Compatibility Edge projections still serve some mutation and recovery paths. |
| Accepted graph and peer work | The [publication owner](../server/internal/dataruntime/publication.go) retains accepted effects, their original identity and repair evidence. Peer origin-gap admission has limits of 4,096 entries, 32 MiB of charged bytes and a sequence gap of 4,096. Future entries leave one slot for the next contiguous sequence. With a certified finite frame limit, they also leave enough bytes for one admissible predecessor, including the higher charge for a mixed Receipt mutation. | The Server owner retains the bounded overlay, original WAL/relay evidence, and repair reservation until reliable completion. Track actual decoded, encoded, and duplicated objects and waiters as well as charged bytes. Reserve work before acceptance and preserve accepted ownership on cancellation or failure. |
| Receipt | [Tarp publication](../server/internal/dataruntime/tarp_receipt.go) owns the exact original record, epoch, high-water and active reverse indexes. The serving [Store](../core/mutationreceipt/store.go) retains the admitted clock. Startup joins the active index families in order and verifies retired relationships with fixed-size staging. Larger retired histories can spill ordered keys beside the Graph database under the existing Receipt workspace owner. | Core owns identity and retention rules. The Server owns admission, current disclosure and the final combined outcome. Charge lookup borrows, pending results and startup scratch independently. Status and capability observation persist only the high-water. The GraphStore maintenance worker reclaims one bounded expired active prefix and visits one retired epoch per turn. It co-publishes retired row removal, any now-empty policy, and the retired witness. Native open and transfer require original resource provenance in both catalogs. Writers reserve against live usage and reclaim the expired rows necessary to fit their reservation under the physical cap. A reservation under pressure can span multiple bounded expiry turns. |
| Relay, Origin and CDC | Tarp co-publishes relay, Origin rows and the released frontier proof with the Graph commit. Native point reads borrow the certified cut. [Independent Origin recovery](../server/internal/dataruntime/tarp_origin_recovery.go) serves acknowledged cuts when the GraphStore cannot supply them. [MutationLog](../core/mutationlog/mutationlog.go) owns retained references, subscriber delivery and gap reporting. [FileWAL](../core/filewal/) owns standalone file framing and recovery. | Namespaced serving uses one bounded write delta and an ordered base, fileless when startup or Snapshot replacement fits entirely in the delta. Its owner reserves 84 logical bytes per certified row before opening a file-backed image, including overlapping active, rotating and staged images. A payload image starts without a name and stays charged until its last reader leaves and its descriptor closes. An aggregate admission limit still requires pre-effect coverage for recovery and historical Origin growth. Counted native Resume carries the local committed frontier in bounded chunks and owns the scratch files on each side. Ticketed subscriptions charge replay references and live queue positions separately. The [private mutation transport](../server/replication/peer_mutation_wire.go) shares data and terminal payload budgets across ordinary and counted Subscribe. It reserves from the header before Connect buffers the payload, including the configured decompressed allowance, and releases at Receive return. The decoded charge remains through Apply. Active buffer capacity and idle HTTP and Connect retention are accounted separately. Preserve replay order, deduplication and same-responder tail evidence. |
| Search journal | The [Tarp relay writer](../server/internal/dataruntime/tarp_relay.go) stages graph effects and the Graph-side Search journal in the operation transaction. The [Search refresher](../server/internal/dataruntime/tarp_search_refresh.go) consumes the journal for a separate derived index. | The latest Graph cut owns at most 8 MiB of encoded Search journal key and value bytes and 4,096 changed Vertex identities across usable and retiring rows. The same Graph commit publishes a rebuild boundary when the suffix cannot fit. Graph maintenance can retire its old rows while the sidecar is unavailable. Old pins keep their original suffixes under Tarp ownership. Search owns refresh work and partly built or pinned derived bases. The Graph Search source uses LNS2 and rejects other versions under the repository’s v0 format policy. |

`lantern_mutation_log_retained_storage_bytes` reports the exact application key and value width of the published relay suffix, including chain and union framing. With `LANTERN_MUTATION_LOG_RETAINED_BYTES` set, the selected suffix fits both the entry and byte limits and includes the newest legal record. Full reopen certifies current rows and publishes any tighter logical limit before serving. Old rows from a larger prior limit can remain through readiness. The durable reclaim cursor lets a mutation retire any number of obsolete rows logically while deleting at most 32 on that append. Each joined maintenance turn can delete up to 1,024 more, including debt carried into a count-only reopen. An append that leaves reclaim debt deletes 32 rows while adding one, so the physical row count cannot grow while that debt remains. Original replay pins, engine framing and old DATA awaiting reclamation have separate lifetimes.

The pending predecessor allowance is part of the global limit. With a certified frame limit of 32 MiB or higher, fresh gaps wait for contiguous delivery. An individual peer mutation still has to fit the 32 MiB pending charge. Ordinary mutations that arrive ahead of a gap share a 32 MiB logical allowance for retained protobuf message structure. Ordinary contiguous arrivals have a separate 32 MiB structure allowance and one additional frontier slot. The slot admits one message outside the remaining regular allowance, with at most one structural node per byte of its bounded encoded payload plus the root. Each pending mutation keeps its original charge through promotion, ambiguous outcomes and Original repair until release or certified discard. Previously admitted Originals can retry at capacity. An uncapped caller shares the existing encoded byte allowance across both kinds of delivery.

Finite native mutation Subscribe routes share wire and decoded-work owners across the Pump and anti-entropy, including both Snapshot tails. The wire owner reserves before Connect reads each payload. Data and terminal status each have a shared allowance of twice the configured frame limit, with a minimum allowance of 1 KiB. Each compressed frame also reserves the maximum decompressed payload. The decoded owner retains its charge from before protobuf unmarshalling through Apply. With a configured frame limit of F bytes, the regular decoded allowance is 8F bytes plus 1 MiB across at most 127 frames. A separate slot admits one structurally dense frame. Its checked charge includes 512 bytes per wire node and at most F+1 nodes, giving an upper bound of 520F bytes plus 1,049,088 bytes of logical charge. Capacity refusals return to the committed resume cursor. Fixed idle buffers, buffer pool retention and HTTP transport buffers remain part of measured overhead. The active charges account for workspace. Heap and RSS are tracked separately.

Expiry and compaction use the physical store, with [expiry discovery and writer-side revalidation](../core/graphstore/expiry.go) on separate cuts. During Full reopen, every selected page with effective expiry stores its cutoff at the same application revision. If the process stops between pages and the wall moves backward, the next startup reuses the cutoff on that same selected revision before examining Graph state. A subsequent application revision invalidates the cutoff. Recovery may use disk-backed, rewindable staging. The [bounded row sorter](../core/graphstore/internal/rowrun/sorter.go) caps one in-memory run by count and bytes, with progress for a valid large row. The optional mixed mutation scratch limit covers overlapping sorted runs on the selected writer preimage. Tarp's private input spool and replacement DATA have separate physical lifetimes. Use the selected physical generation and a verified cut as the common authority through cleanup.

**Startup incoming Edge backfill.** A namespaced GraphOnly or Receipt startup
with a nonzero revision and no IN completion marker
[builds the projection](../core/graphstore/incoming_index.go) under `DB.mu`
on one pinned primary-key range. Tarp returns one owned raw key at a time,
without reading Edge DATA. The decoded endpoint strings (including unescape
scratch) and the reversed key encoding are separate from that raw key and
from the key copy owned by `WriteBatch`. An ordinary batch may coexist with
the next key and its encoding while testing the 512-entry/1 MiB page targets
(charged row bytes include 48 bytes of record framing). The writer applies
that batch before copying a row that does not fit. A legal row over the byte
target is applied alone and its arena dropped before advancing the scan.
Ordinary pages reuse their arena; the fixed 10-byte marker can join the last
ordinary batch, but not a wide singleton. Only the completed projection earns
the marker. An interruption can leave derived rows to retry on the same
generation and revision. An independent old pin keeps its original cut.
These are application backing lifetimes, not bounds on Tarp's scan or Apply
internals, B+tree and value caches, pinned DATA files, reclaimed space, or RSS.

**Startup topology degree certification.** On a marked namespaced Full
reopen, the [degree fold](../core/graphstore/internal/topology/build.go) uses
two ordered Edge pulls on the same pin. It validates and borrows both
terminated fields of the current raw key. Each group copies only its first
field into an independently owned degree key, which can survive advancing
the pull. The exact reversed IN lookup has one buffer of the primary key's
width and still checks empty DATA. The selected degree key is reused for
comparison with the separate physical degree cursor.

In the GraphOnly probe with a 1 MiB escaped endpoint, the paused IN and
current OUT raw keys at the wide self-loop check had capacities of 1,048,602 B
and 2,097,178 B. The fold no longer owns their decoded endpoints (previously
1,048,587 B and 2,097,162 B); the IN lookup capacity dropped from 2,629,632 B
to 2,097,178 B. At the wide degree check the owned key was 1,048,594 B,
reused from its group instead of assembled into a new 1,114,112 B buffer.
The independently read degree key was another 1,048,594 B.

Count the yielded IN, OUT and physical degree keys that are live, the
distinct owned group/selected degree keys and the exact IN lookup buffer
when it is live, plus fixed framing. A missing-totals build instead adds its
copying batch; partially applied rows remain uncertified until the final
marker. Old pins, Tarp's own scan, lookup and Apply backing, allocation
rounding and GC retention are separate.

**Generation staging.** In a streamed [retired Receipt baseline stage](../server/internal/dataruntime/receipt_baseline_retired.go),
the spool's raw row, decoded Receipt and re-encoded row are producer backing
separate from the [generation batch](../core/graphstore/generation_batch.go)'s
owned key/value copy. Previously that copy could survive into the next row or
epoch read and its decoding and encoding. The writer now applies a legal
over-target row alone and drops its arena before the producer advances. An
ordinary pending page can still overlap the next row. Independent old pins
and Tarp's own scan, Apply and cached backing are separate; dropping the
writer's reference does not force GC or establish a heap or RSS bound.

**Native Receipt baseline restore.** The
[dominance comparison](../server/internal/dataruntime/receipt_baseline_install.go)
borrows the selected ledger scan and one incoming decoded original. The
pull iterator carries only a signal and the consumer clears the row slot
before the producer advances. In the native probe, the previous decoded
4 MiB key no longer overlaps the next row in the terminal drain. The
reusable raw frame buffer still has its wide capacity until the pass ends.
The witness pass that follows has its own raw, decoded and re-encoded
current row. A Receipt's resource strings alias the decoded protobuf;
its copied result bytes do not.

The retired union pulls only error signals and clears consumed lookaheads
before either producer advances, including both slots for an exact duplicate.
Count the next decoded row and the opposite unconsumed row, if any. The native
probe saw three distinct 4 MiB keys during decode before the change and two
after it. Neither duplicate key survives into the incoming terminal check.
The receive spool still reuses its peak raw frame capacity separately.
Incoming and union relationship verification sort bounded fixed-width
postings, not decoded Receipts. Union verification checks distinct rows
before expiry pruning. On a certified namespaced receiver, add each sort's
lease to the still-live receive lease, but the two sorts do not overlap:
no additional reservation if resident, otherwise up to two copies of
`2 × the proof's Receipt bound` at 62 encoded bytes per posting, rounded with
the existing ten-file allowance. Merge inputs can coexist with one output.
After those runs close, the same selected pin and sealed input are replayed
into one unlinked file, with one current encoding and no copied write page or
temporary Tarp database. The pre-write charge is the rounded sum of
`4 + encoded Receipt bytes` per surviving row and `12 + encoded policy bytes`
per nonempty epoch, plus one file allowance. It is not Receipt `LogicalBytes`.
The empty name is created in the marked sibling outside Tarp's strict
directory and unlinked before any payload is written. The attempt removes
the workspace after closing the descriptor. The charge follows the actual
file's filesystem. There is no file for an empty union. The pin ends before
archive digest and hidden staging; the receive and replay leases can
coexist with applicable hidden staging scratch. The replay FD closes
after staging and before final
selection. The install streams the canonical archive digest without creating
another archive file.

Active staging can overlap two bounded generation arenas (primary/bindings
and deadline projection) with one current row and the fixed-depth deadline
builder. Group staging and the later retired generation writer are separate.
Full reopen still checks for and reclaims interrupted owned Receipt workspaces.
A resident retired relationship proof does not create a workspace. Just before
the first spill, startup prepares the marked sibling directory. The verifier
closes its runs before startup removes that directory. An accepted proof does
not take fresh quota admission, but a spill still needs writable space.
A Tarp row returned to the caller is a raw input; engine iterator, cache and
Apply backing and independent old pins remain separate.

In [native Graph staging](../server/backup/receipt_native_stage.go), the
ordered Vertex D3/D4 joins pull only signals and release matched floor
frames before the next body decode. Only unconsumed floor lookaheads
remain; both floor windows still drain through digest verification. In a
native provider probe, the next Vertex decode and the subsequent Edge
each lost one independent 4,194,310 B floor key. The separately decoded
body keys and the three reusable raw windows were unchanged. Count the
writer's copied arena separately: the wide singleton had been applied and
its arena released before the next body decode; an ordinary Source page
can overlap the second Edge part. The old read pin and Tarp's own history
are not these buffers, and releasing references does not bound RSS.

**Hidden Source census.** On one pinned native Snapshot generation,
the [census](../core/graphstore/source_census.go) compares the validated
ordered Edge tuple and at most eight incarnation bytes directly against
the Source key. For a correction applied within the scan, charge
`cap(Edge key) + cap(Source lookahead) + fixed headers and scope + cap(batch arena)`.
An ordinary arena may overlap its replacement during growth. A legal wide
correction applies alone and drops its arena before the Edge scan advances.
In the four-Edge native probe, the first private Apply held 4,194,332 B
of Edge key, 4,194,365 B of next Source key, two 60 B headers, an 8 B
scope and a 4,202,496 B arena. It no longer decodes the endpoint strings
or builds a second wide prefix. Partial corrections do not select the
generation or advance the committed revision. Old pins, Tarp iterator and
Apply backing, and GC retention are tracked separately.

**Frozen Snapshot Graph verification.** The [seal](../core/graphstore/generation_graph_seal.go)
exhausts the floor and fully decoded Vertex walks separately on the same
hidden cut. Count the larger of the floor row and the Vertex pair and payload
workspace, not their sum. With 64 KiB logical keys on native GraphOnly, the
old D3 lookahead overlapped a separate Vertex's 196,672 B raw attachment:
131,088 B of escaped D3 key, 65,541 B of decoded identity, and 41 B of D3
metadata. The native comparison used the same decoded identity backing.
The seal no longer carries the D3 lookahead into Vertex verification.
Vertex header, attachment and payload validation still run in full. The
descriptor recovery join, independent pins, Tarp internals and GC retention
are separate.

**Vertex/D3 recovery join.** Descriptor recovery still needs the ordered
union so a live Vertex HLC and matching D3 count only once. With the native
identity codec, [the join](../core/graphstore/recovery_rows.go) compares the
validated D3 ordered field with the existing Vertex pair key. While the
next D3 is unconsumed, charge `cap(raw D3 key) + 41 B of D3 DATA + fixed
metadata + current Vertex workspace`. In the same-width native GraphOnly
probe after selection, the 131,088 B D3 key still overlapped the fully
decoded Vertex, but the separate 65,541 B decoded D3 identity did not.
Charge the D3 decode workspace when the visitor consumes the row; the
Vertex pair, digest and payload checks still run in full. Generic key
codecs keep their decode/re-encode comparison. This does not count Tarp's
own backing, independent pins or GC retention.

**Selected Receipt Graph rebuild.** When the exact selection pin carries a
successful normalized seal at the rebuild's application sample, it also
proves no elapsed Vertex needs a new D3. The rebuild skips the separate
Vertex-header lookahead (two 81 B headers in the native probe), not the full
projection walk or its payload validation. Ordinary seals, a different
sample and ordinary read pins do not carry this proof; Full reopen still
verifies the selected rows independently.

`LANTERN_STORAGE_VOLUME_BUDGET_BYTES` gives the serving workflow one optional limit per actual filesystem. Cooperating owners reserve before writing GraphOnly and Receipt Snapshot receive spools. Fresh prepared Graph and Receipt publication reserves GraphStore sort runs and pre-admits their overlapping sealed input and candidate DATA, including output segment headers and file allowances. The reservation is logical, not physical allocation. Index pages, catalog/selector writes, existing pins and published DATA need ordinary headroom. When a native writer rotates its independent Origin image for a new local or peer operation, it charges the extra image until the prior file is cleaned up. A fresh operation that can proceed while another Original awaits repair uses the same admission. Fresh native Snapshot selection uses the same volume owner when it builds an independent replacement image. Startup and accepted Original repair, including a Snapshot proved to supersede an accepted Add, use the separate Origin recovery accounting. A definite capacity refusal leaves the selected cut and any previously accepted Original intact. If staged publication or cleanup remains unresolved, the owner retains the charge across Close until Full recovery and GraphStore verification of the same actual directory and NodeID. Normal serving reopens made with the same configuration share this process-local owner. The `lantern_tarp_graph_scratch_volume_accounted_bytes` and `lantern_tarp_graph_scratch_volume_refusals_total` metrics cover these reservations.

**Native read materialization.** Lantern admits transient engine reads against
the explicit 33 MiB Graph and 4 MiB derived Search encoded record limits.
The shared read profiles bound the number of point reads (two Graph, four
Search) and ordered cursors (sixteen each) before calling Tarp. A point can
own engine DATA and an independent output or cache copy. A cursor can own
bounds, one overflow key or the fixed inline key group, and a yielded row.
The checked width charges consumer retention and decoding separately; it is
not the pre-DATA predicate of the previous engine API. Physical validation
still verifies checksum and key on the same pin. These are live work
boundaries, not measurements of heap, RSS, or engine maintenance.

**Physical Backup stage.** Lantern charges the exact encoded byte count
of the prepared Tarp image on the destination filesystem before copying
that same cut. For allocation unit `B` and encoded image size `I`, the
charge is `B * (ceil((I + 8192) / B) + 2)` (the payload plus the file
allowance for `cut.json`). A native retry uses the same capture without
overlapping a prior private copy. The reservation spans copy, verification
and publication or verified cleanup of the owned stage. Failed cleanup
retains the pinned stage and its charge; a sync failure after rename
retains the published point for inspection. This does not preallocate
physical blocks or cover verification/repair scratch, image file overhead,
or retained points.

**Backup retention catalog.** The single directory census for production or
retention retry sorts canonical point IDs with the GraphStore scratch owner.
A resident catalog has no volume charge. When keys spill, each anonymous
run reserves its rounded encoded bytes plus one file allowance before
writing. Merge input reservations remain until their files close, alongside
the output reservation. The sealed run remains charged through retention.
A refusal before publication selects no point and prunes nothing. A later
retention failure leaves the published point in place.

The native Receipt Snapshot receiver reserves the combined canonical stream and counted Origin payload once. An inline cut needs one file allowance; a counted header needs a second allowance on the same filesystem before Origin rows are accepted. With shared admission, both files are unlinked before data is written, and their reservations follow their open descriptors through collection and candidate use. This does not account for a restart-persistent index.

Native retired Receipt membership walks the strictly ordered policies already
owned by the receive header and, independently, the sealed verifier's decoded
policy vector. Each pass uses one forward cursor over existing backing, even
when active rows sort between retired epochs. The bounded header, normalized
policy metadata and per-epoch row counts for archive replay remain required.

An Origin rotation streams the old base and its sorted, at most 256-row
delta into a buffered file builder with a fixed proof stack, not a second
resident vector. Overlapping files reserve 84 logical bytes per row of
each image; an optional volume reservation is separate. A failed close
leaves the image and its charge in one rotation cleanup slot,
including on unbudgeted admission and accepted Original repair. A verified
replacement still serves the same acknowledgment. A failed retirement
refuses the triggering admission before selecting a new effect; an
already applied Original remains repairable. Later operations that fit
the delta reuse that base, but another rotation must first reclaim the
outstanding file. Old Graph read pins retain their own Tarp view, not the
replaced independent Origin file.

A Snapshot with the same authenticated Origin count and root can reuse the certified independent frontier if the selected prior cut still matches at publication. A non-reused native frontier of at most 256 rows uses one separate ordered candidate delta instead of a file. The pinned primary, fork, count and root proof still runs in full. Until selection there are at most two owned delta backings, each with capacity for 256 rows: the selected delta and the candidate. Publication transfers the candidate backing to the acknowledged frontier above an empty base; cancellation drops it. The bounded staging chunk and transient reuse-check copy are separate workspace, not extra retained deltas. Larger replacements still stream the MAC-protected file.

Full recovery, Snapshot and Receipt selection, and rotation use the same
file creation boundary. Linux prefers `O_TMPFILE` on the Graph filesystem.
The same-volume fallback owns at most one empty sibling directory and one
empty file until the exact inode is unlinked. It admits neither payload nor
shared volume reservation until then. A retry in the live owner does not
stack new workspaces on unresolved cleanup. Close releases its descriptors;
an unclaimed sibling blocks another named fallback but is outside Tarp and
does not affect fileless recovery. Existing in-engine orphans still fail
Tarp's Full name validation. This is not a startup scavenger or a
restart-persistent quota ledger.

The independent Origin recovery image uses a cleanup slot for the candidate
base before native Snapshot selection and the retired image afterward. A failed
close keeps that image and its logical charge, plus any
volume reservation, until cleanup succeeds. This also applies without a
volume budget and during accepted Add repair, which does not reserve fresh
volume. Another replacement must reclaim the same image before allocating a
resident candidate or opening a new file. Retirement failure does not undo
a selected cut or its witness. Old Graph pins retain their independent Tarp
view, not the Origin delta or the retired recovery file.

Startup, writer, Snapshot selection and pinned Origin cuts validate the
fixed 155-byte Relay manifest and the optional eight-byte retirement
cursor before decoding them. The Full startup Relay scan walks the pinned
keys once: it validates the fixed key width and checks the next position
against the cut before reading DATA, then checks the value width before
decoding. That value is a 32-byte predecessor
digest plus the WAL envelope (16 bytes through 32 MiB, including its header).
Obsolete rows still contribute their raw bytes to the chain but never enter
the WAL decoder. Count any separate typed decoder allocations apart from
the raw value; recovered Log entries keep only references. These checks cover
the application reread, not Tarp Full's earlier physical validation.

A native cut claiming at most 256 Origins verifies the entire retained Relay
interval in position order without sort runs, including rows outside a smaller
replay ring. It keeps one temporary terminal per observed Origin, rejects
distinct IDs beyond the claimed count, requires contiguous sequences per
Origin, and matches every terminal against the pinned primary scan that
authenticates the exact count, forks and root. Origins absent from the Relay
interval still participate in that proof, including when the interval is
empty. The terminal map can coexist with the bounded recovery delta during
verification; only the delta survives startup. Larger native frontiers retain
the fixed-width external sort.

Fresh and Full namespaced startup with at most 256 certified Origins
transfers the ordered rows from the pinned proof into the existing delta
without opening an Origin recovery file. The acknowledged tip, count and
root belong to the combined frontier, not the fileless empty base. Point
and ordered recovery do not need a GraphStore pin. A larger cut still
streams the MAC-protected image, and a new Origin that would overflow the
delta must prepare the existing file rotation before the WAL. This does
not remove other Full startup workspace or Tarp INDEX requirements.

Origin point proofs admit 98-byte forks and 36-byte leaves;
an unexpected primary invalidates nonmembership without reading its DATA.
Namespace, the acknowledged root and the authenticated row contents are still
verified on the same cut. The ordered Origin scans for startup, the exported
frontier and native Snapshot selection validate the exact primary key
width before reading DATA, then require a checksum-verified 36-byte value
before decoding it. Before writing a hidden chunk, the Snapshot union releases the
iterator and keeps at most 256 decoded Origin rows. Retained relay terminal
checks and Snapshot causal point reads also admit the 36-byte primary width.
These Origin checks bound individual rows, not recovery images or Tarp internals.

Certified serving cuts keep settled Contribution D4 HLCs and deadlines in Tarp. GraphCache keeps the exact applied count, logical bytes and minimum deadline as scalars. An indexed overlay covers only unpublished edits, and each acknowledged publication releases exact matches from that overlay. The writer verifies the primary row on its current cut and co-publishes the matching ordered deadline row. Startup and normalized native Snapshot recovery stream the floor census. Edge-floor-only Snapshot replay on a certified GraphOnly cut also streams inherited Contribution D4 from the selected cut and keeps its sparse accounting through refusal. An already-pinned view keeps its own floor records. Standalone GraphStore cuts without a certified index use the primary-row expiry scan.

An Edge D4 floor has a certified ordered deadline row. Stored admission reads D3 and D4 on the same cut as the bucket HLC. Expiry revalidates the exact header and floors before committing. Certified namespaced GraphOnly serving and selected replay derive their Edge causal census from ordered durable rows. Detached restoration without the ordered proof can retain the compatibility floor projection.

Structural expiry discovery admits up to 128 Edge headers per turn. Its 1 MiB and monotonic time targets are shared by the header scan and the synchronous Source checks on an owned, Source-order-verified cut. The charge includes encoded header keys and maximum header widths, the Source scope lookup and seek bounds, ordered Source keys with their canonical key and fixed DATA width, and the local-ordinal lookahead. Each input must fit before application processing, including after a retirement commit. The first Edge can finish its independently bounded check even if wide. A later refusal leaves that Edge unclassified at the same sweep cutoff, with no retirement or cursor advancement for it. This is not a bound on endpoint or marker probes, compatibility folds, continuation cursor encoding, writer rechecks or WAL, Tarp internals, or RSS.

Ordinary expiry checks each candidate's value width on the writer cut before comparing its captured bytes. A malformed replacement refuses the page; a valid changed preimage is skipped. Startup validates the 20-byte cutoff before decoding it.

**Online finite Vertex expiry writer workspace.** In certified namespaced
GraphOnly and Receipt serving, the [online sweep](../core/graphcache/storage_gc.go)
holds one discovery plan under its expiry mutex. Let `P` be the encoded keys
and fixed headers retained from the page, including its new continuation key
if distinct: at most 1 MiB and 128 visits, or one valid wide first record
within `R = 33 MiB`. The plan survives until the writer returns. The writer
rechecks the generation and exact header before decoding a surviving identity.
Its effects add up to `P` in decoded string bytes; the omission check's slice
copies effect descriptors, not key backing. Prior cursor positions are shared
with the sweep, not recopied into each plan.

Let `K` be the widest encoded Vertex key in the page, and `Q` the staged
key/value payload. Each effect emits at most two deletes and one D3 upsert,
so `Q <= 3P` plus the fixed watermark and manifest. Header, degree (16 bytes)
and witness reads check their fixed widths. The attachment point proof checks
only key presence. The OUT and IN checks admit one encoded key at a time
before decoding it. Neither direction loads Edge DATA or keeps
the result after checking presence against the degree. One active direction
needs up to `6K` for prefix construction, seek bounds and their copies, and up
to `3R` for the owned key, decoded endpoint strings and unescape scratch.
This is a separate allowance, not a debit against the 1 MiB discovery target.

Allow `20R + 1 MiB` of live backing for one page and its writer phases, before
the inherited sweep cursors and other pins. This is a static allowance, not an
allocation or an admission setting. The following terms include copies at the
storage API boundary but not Tarp's internal I/O or caches:

| Phase | Backing beyond the plan and effects (`2P`) |
| --- | --- |
| Ordinary preparation | Up to `2.25Q` for the copying batch arena during growth and `3.5K` for transient encoded edit keys, including growth overlap. During proof, keep the settled batch (up to `1.25Q`) and the larger of one exact attachment point probe (`10K`) or one adjacency check (`6K + 3R`), not both directions. |
| Re-preparation and staging | Drop the ordinary arena and reset the effects before the second preparation on the same `DB.mu` cut. The sorter keeps at most 4 MiB of pending input or one wide edit (at most `R`). The same probes run against that sorter instead of a batch. A merge can add up to `7K` for two input rows, one advancing row and a checksum input copy while the producer holds up to `3.5K` of encoded keys. After sealing, an ordinary coalesced attempt adds at most `2.25Q` plus one exact-row probe and its copies (`10K`), not merge scratch. Staged publication streams one edit at a time without an additional edit vector or whole-generation replacement. The row-run lease and staged input are separate volume charges. |

The extra 1 MiB covers fixed rows, effect slots and allocation rounding.
Take the maximum only with other writer work serialized by `DB.mu`; the
discovery plan can already be held while waiting for that lock. Definite
refusal releases the plan without advancing the cursor or cutoff. A changed
generation restarts discovery, and renewed rows do not become effects. This
does not qualify Source or D4 expiry workspaces, restart capacity, heap peaks
or RSS.

**Certified D4 expiry page and minimum refresh.** Let `P` be the sum of
primary key widths in one Vertex, Edge or Contribution D4 page and `N`
its row count. Discovery charges the primary and projected keys together:
the page holds at most 128 rows and 1 MiB of charged input or one legal
wide row. Thus `P <= R` (`R = 33 MiB`). The page retains the primary keys
and one new projected cursor. Identity decoding for its exact effects
keeps at most another `P` bytes with the serving identity codec. This
gives `2P + R` plus fixed metadata, separate from inherited sweep cursors.

Discovery checks each empty projection against its primary. The writer
rereads the fixed-width HLC and deadline; a renewed primary produces no
expiry effect. Edge and Contribution also recheck the exact empty
companion when deriving the deletes on the writer cut. The companion
key adds exactly 12 bytes to the primary, with capacity sized once. The
page writes at most `Q = 2P + 12N` bytes of delete keys plus fixed
revision, Edge census and manifest rows.

| Phase | Backing beyond the retained page and effects |
| --- | --- |
| Ordinary writer | The deadline edit map copies at most `P` key bytes. The copying batch arena grows through up to `2.25Q` plus fixed rows and rounding. One proof at a time adds up to `4R` for the input key, derived companion and point lookup copies, not a second decoded page. |
| Re-preparation and staging | Release the ordinary batch and edit map before preparing again on the same `DB.mu` cut. The primary and deadline-delta sorters each hold up to 4 MiB pending or one wide edit within `R`. One paused run row adds up to `2R` for raw bytes and its string, with the same `4R` proof allowance and up to `7R` of overlapping scratch for one active merge. After sealing, the coalesced attempt can hold a new `2.25Q` arena and up to `10R` for one exact delete-existence probe and its bounds and copies, alongside the sealed sorter and its current row, not merge scratch. Staging streams one edit at a time and cannot fall back to whole-generation replacement. |
| Selected minimum refresh | The writer has released its preimage and staging. With the expiry mutex, Graph lock and serving publication gate still held, borrow one selected pin and check the new witness. Admit one projected key within `R` before reconstructing it, check its zero-width DATA, and derive the primary in exactly the projected width minus 12 bytes. The fixed-width primary must match the projected deadline before testing an exclusion. The two keys plus point lookup copies or one tuple decode (endpoint strings and unescape scratch) fit `4R` plus fixed rows. Each candidate is released before the next. |

Allow `22R + 1 MiB` for the common application phases of one page,
including fixed rows, slots and rounding. This is a static allowance,
not an allocation or a new refusal after selection. The one active
family proof and mask ownership differ:

- **Contribution:** No extra writer row proof. Refresh uses the existing
  pending-identity index and heap minimum under the Graph lock.
- **Vertex:** The writer probes the fixed Vertex header and, only when
  no retained clock owns the identity, the D3 barrier. It reads neither
  the attachment nor a collection of keys. These are sequential point
  proofs within the common `4R` probe allowance before the exact
  effect's flags cross selection. Under the Graph lock, refresh checks
  the applied D4 witness, folds pending deadlines and borrows
  `vertexTombstoneEdits` membership, including clears.
- **Edge:** The writer checks the retained fixed Edge header and D3.
  GraphCache borrows that cut to check the applied owner and, for a
  settled unprojected header, the exact empty incoming membership or
  bucket absence. The absence proof additionally has one active Source
  range: allow up to `16R` instead of the sequential `4R` probe, for
  the bucket and descriptor seek bounds (`6R`), the previous lower bound,
  current descriptor and translated scope (`5R`), and either its decoded
  point proof or one nested Source key seek (`5R`). It stops at the first
  uncovered Source key and retains no Source rows. This is not structural
  retirement paging. The checked Edge effects share the decoded endpoints;
  on re-preparation the preceding proof can hold `P` until replaced.
  After selection, `acknowledgeEdgeFloorCut` holds `edgeDeadlineMu` while
  checking the witness and census, verifying one selected header/floor
  postimage at a time (including an acknowledged C2's physical header),
  and resolving the scalar or masked minimum. These checks are
  consecutive on the same pin, not additive. The scalar fast path and
  pending deadline minimum are unchanged; only the masked scan borrows
  `pendingEdgeDeadlines` membership.

An expiry refresh keeps no copied mask map or per-candidate state beyond
one active decode. A certified projection permits at most one skipped
row per masked identity before a survivor or a certified empty result.
Nonzero pending deadlines compete with that survivor; deletion masks do
not contribute a deadline. A bad width, missing primary or mismatched
deadline fails the proof before masking. Vertex and Edge foreground
edits can also refresh a minimum with the same mask lock and a pin,
outside `DB.mu`. A waiting plan (`P + R`) or selected handoff (`2P + R`
and the active read, plus fixed metadata) can overlap an independent
writer, so neither is covered by taking a maximum under `DB.mu`. Other
pins and inherited sweep cursors remain separate.
The shared deadline iterator does not shorten offline bidirectional
verification or scratch replay. Structural Source paging, Tarp internals,
physical recovery capacity, heap peaks and RSS are outside these allowances.

**Online finite Source expiry writer workspace.** The serving sweep owns one
page from discovery through effect installation. Let `P` be its captured
primary keys, fixed DATA and new continuation key if distinct. The existing
128-visit/1 MiB discovery target bounds ordinary pages; one legal wide first
row can progress up to `R = 33 MiB`. Earlier cursor positions belong to the
sweep. On the writer cut, check generation, width and the exact Source bytes
before using the captured identity. An incarnation mismatch checks the
manifest and at most one retirement descriptor, not a catalog of retained
scopes. Only ledger-owned debt is skipped; a renewed preimage is not an
expiry effect.

On a scoped cut with complete Source order and incoming projections, the
writer deletes the borrowed primary key and its exact, empty order companion.
The companion is derived at primary width plus the fixed HLC width before its
DATA check. A missing or nonempty companion refuses the page. The existing
Source census co-publishes the new count and revision once per affected Edge;
there is no unchanged incoming edit or second header edit. The payload `Q`
is at most `3P` plus fixed bytes per admitted row and the manifest. There
are at most two deletes per Source and one corrected header per affected
Edge, with no topology or floor delta rows.

| Phase | Live backing in addition to the active plan and exact effects (`2P`) |
| --- | --- |
| Ordinary writer | Up to `3Q` for the copying batch arena during growth and `P` for the census map's single owned copy of each primary key. Allow up to `16R` for one sequential tuple/point proof: decoded endpoints and encoding scratch, the retained header or retirement descriptor and its fixed DATA, or the census iterator's current and next identities and the exact existence probe (up to `10R` for one key's bounds, reconstruction and point copies). These probes do not accumulate across rows. |
| Re-preparation and staging | Drop the ordinary arena and census map before the second preparation on the same `DB.mu` cut. The first GraphCache proof can still own up to `P` of decoded endpoints until the second proof replaces it. The sorter owns up to 4 MiB pending or one record within `R`; up to two paused run rows add `4R` for bytes and strings. Use the same `16R` proof allowance, or up to `7R` for one active merge and `R` for an emitted correction. A nonspilled correction list owns at most `P` of keys. After sealing, a coalesced attempt can hold `3Q` and one `10R` exact delete probe alongside the sorter and its current `2R` run row, not merge scratch. Staged publication streams the distinct rows without a second batch arena or whole-generation fallback. |
| Selected handoff | The writer releases its snapshot, arena and runs before returning. GraphCache's per-Edge proof and exact effects share the decoded endpoints; the grouping map is gone. Installation only updates the admitted owners' counts and invalidates their folds under the serving gates. It does not reread Source rows, refresh a D4 minimum or add a load-dependent refusal. The same counts/cursor are unchanged after definite refusal; retry keeps the sweep's frozen cutoff. |

Reserve at most `30R + 1 MiB` for these application phases, including fixed
rows, slots and allocation rounding. This is a static allowance, not a new
setting. Take the maximum with other work **inside** `DB.mu` only; add the
waiting plan (`P`) or selected handoff (`2P` plus fixed descriptors) where
they can coexist with a different GraphStore owner outside that mutex.
Old pins and inherited cursors are separate. This does not qualify
unscoped or uncertified writers, Tarp internals, physical restart capacity,
heap peaks or RSS.

**Online terminal Edge expiry writer workspace.** The certified namespaced
GraphOnly and Receipt sweep holds one ordinary Edge page. Let `P` be the
captured primary keys, fixed headers and new continuation key if distinct,
and `K` the widest selected Edge key in the page. Discovery admits up to
128 visits and 1 MiB of charged input, with progress for one legal wide
first record, so `K <= P <= R` (`R = 33 MiB`). The exact effects add at
most `P` of decoded endpoint strings. Retirements, degree maps, the checked
set and the release list share these strings and hold at most two endpoint
slots per effect in each collection.

The writer rechecks the fixed Edge header and tests Source presence on the
selected incarnation without reconstructing a Source key. An empty bucket
can emit two deletes and one D3 upsert; D4 is verified, including its empty
companion, not rewritten. Degree rows add at most one encoded key per
distinct affected endpoint. Their summed widths are at most `P` plus
fixed framing per Edge, so the final key/value payload `Q` is at most
`4P` plus fixed rows and metadata per effect. Source census and the
deadline writer read the same preimage; they do not enumerate Sources or
add a D4 delta. Topology totals and degrees are fixed 16-byte values;
incoming membership is an exact zero-width DATA proof. The terminal
endpoint check runs OUT and IN sequentially, admitting one indexed key
within `R` before reconstructing it. One direction needs up to `6K` for
prefix encoding and seek bounds and `3R` for the owned key, unescape
scratch and decoded strings. It checks the full retiring count and stops
at the first excess; it does not load adjacency DATA or retain the keys.

| Phase | Live backing beyond the plan and effects (`2P`) |
| --- | --- |
| Ordinary preparation and derived rows | Allow up to `3Q` for copying batch growth and `4P` for copied map keys. Drop the Source census map before folding the incoming transitions into grouped degrees; the D3 edits remain live. Allow `12R` for one active point/encoding proof, including the derived companion or the exact delete seek and its copies, or one adjacency direction, not their sum. |
| Re-preparation and row runs | Drop the ordinary batch and maps before preparing again on the same `DB.mu` cut. The preceding GraphCache projection can hold `P` until the new proof replaces it. Each pending sorter holds at most 4 MiB or one record within `R`. The primary sorter can overlap with one derived sorter at a time. Allow `4R` for two paused run rows' byte and string backing, `2R` for the current degree key and emitted edit, and up to `7R` for one active merge, in addition to the `12R` sequential probe allowance. A nonspilled topology fold can retain `3P` of incoming and grouped degree keys instead of the derived sorter and paused rows. Once sealed, the coalesced attempt may hold `3Q` and a `10R` exact delete probe with the primary sorter and its current row, not merge scratch. Staging streams the edits without a second batch or whole-generation replacement. |
| Selected handoff | The writer releases its arena, sort runs and preimage before returning. Under the expiry mutex and serving gates, installation consumes the exact retirement and releases only proved cold descriptors. An acknowledged C2 still participates in the physical degree delta but does not retire its logical bucket or release its endpoints again. A changed D3 witness uses the bounded selected D4 minimum read described below; the page does not edit D4. |

The first two phases each account for at most `30R` of width-dependent
backing. Allow `32R + 1 MiB` including fixed rows, descriptor slots and
allocation rounding. This is a static allowance, not a new admission
setting. Take the maximum with other work serialized
under `DB.mu` only. Add the waiting plan (`P`) or the selected plan and
handoff (`2P`, fixed descriptors and up to `4R` for the minimum read)
where either can coexist with a different GraphStore writer. Certain refusal
leaves the page cursor and frozen cutoff unchanged. Discovery read scratch,
other pins and inherited cursors, independent Edge D4 expiry, structural
Source retirement, Tarp internals, restart capacity and heap/RSS peaks have
separate owners.

**Online structural Edge Source retirement workspace.** In certified
namespaced GraphOnly and Receipt serving, the [structural sweep](../core/graphcache/storage_gc.go)
owns at most one candidate under `onlineExpiryMu`. It closes the discovery
pin before entering the serving maintenance gate and `DB.mu`. Between turns
it keeps only scan/rotation positions and one [paged proof](../core/graphstore/source_retirement.go):
the same nominated Edge identity, fixed selection fields, fold, counts and
last suffix. The proof owns no pin, encoded key range or Source vector.
Smaller buckets continue while an oversized bucket rotates across sweeps.
The saved cursor, working cursor and rollback copy each reference at most
two endpoint pairs (last position and nomination); the tail counter and a
current candidate can each retain another identity. Allow up to `8R` for
that identity backing during a turn, or `2R` for a dormant structural
cursor, with `R = 33 MiB`.

For an Edge key of `E` bytes and scoped Source prefix of `K = E + 8`,
the synchronous writer charges `3K + 149` bytes per pair for the order
key, primary and fixed DATA read, and primary coverage. It admits at most
128 pairs within 1 MiB or one legal wide pair, even if the bucket grew
between discovery and the writer. The width/count gate refuses continuation
before retaining or decoding another key. The fold reuses a primary key buffer and
checks the exact primary's HLC. Only the writer accumulates `SourceEntry`
slots, not encoded keys or value backing. After coverage, it emits one
primary delete and one exact order delete for each entry. Their combined
key payload is `p(2K + 78) <= 2R` for `p` admitted pairs. An incomplete
writer proof emits no deletes. The dangling path also checks endpoint
headers and attachment presence, not Vertex payloads.

The large-bucket path has separate ordered and primary-coverage pages,
each with the 128-item/1 MiB target and legal wide-first progress. On the
writer cut it checks the generation, exact header and Source scope/revision,
unchanged raw-edit epoch and, for a dangling candidate, endpoint liveness
again. The new application sample must still be at or after the last elapsed
deadline and strictly before the next live deadline. A stale proof or busy
debt slot defers rather than rescanning the bucket in the writer. This path
stages one scoped descriptor of `K` key bytes plus fixed DATA and a ledger
update, instead of retaining the synchronous vector or writing per-Source
deletes. The manifest locates the selected ledger even across a generation
change.

Both writers remove the Edge header and incoming member and maintain the
exact D3, D4 witness and degree proof. The variable part beyond the Source
edits is at most `4E` plus fixed framing: header and incoming deletes, one
D3 key and at most two degree keys whose endpoint widths sum to the Edge
tuple width. D4 is checked, not edited. The Source census checks removals
but emits no replacement header. Including the fixed control rows and
manifest, at most `2p + 12 <= 268` edits and at most `6R` plus fixed
framing fit the pinned Tarp ordinary limits (65,535 inputs and a 256 MiB
segment less its header). Thus this one-Edge writer cannot trigger the
aggregate oversize fallback in the current serving configuration.

| Phase | Live backing beyond the cursor and candidate identities |
| --- | --- |
| Discovery and writer proof | Allow `16R` for one scope/point proof, including encoded prefixes and both copied seek bounds, one admitted order or coverage key, a reusable canonical key and the active read/encode copies. During synchronous discovery add up to `10R` for the suspended Edge header range, its key and decoder. Writer coverage follows the ordered fold rather than nesting both. Exact floor/incoming/degree reads and the admitted OUT/IN count checks reuse the writer proof allowance sequentially. |
| Ordinary writer | In addition to that `16R`, allow `5R` for the retained census, D3 and topology key backing. The Source census drops its map before the grouped degree fold. With framed input width `Q`, the copying batch can retain up to `2.25Q` during arena growth, including the old backing. The Source slots or the one descriptor/digest add fixed metadata, never a second collection of Source keys. |
| Shared row-run fallback | The generic writer drops the ordinary arena and maps before re-preparing on the same pin; the paged proof's writer-time sample is reused. The primary and one derived sorter can each retain up to 4 MiB pending or one wide edit within `R`. Two paused rows can add `4R`, the active output and degree keys `2R`, and one merge `7R`, in addition to the sequential proof above. The sealed coalesced attempt can instead hold `2.25Q` plus one exact delete probe (within `10R`) and its current run row. Staging streams the rows without a second batch. None of these generic fallback phases, including whole-generation replacement, is needed for the fixed serving shape above. This is not a volume lease for staged or restart I/O. |
| Selected handoff | The writer releases its pin and edit backing first. Under the serving and Graph locks, the exact retirement and at most two release entries borrow the candidate's keys. An acknowledged C2 still changes physical incidence without repeating logical retirement. If D3 advances the witness, the selected read checks the Edge census and its committed D4 minimum, then tests the applied minimum under `edgeDeadlineMu`. The optional masked successor uses the same bounded read sequentially, not a second map or simultaneous iterator. Allow up to `4R` plus fixed rows for this selected read, as in the D4 ledger. |

The ordinary phase takes at most `8R + 16R + 5R + 2.25Q` before fixed
slack. Allow `44R + 1 MiB` for one active structural turn, including fixed
rows, slots and rounding. This is a static allowance, not a quota.
Take the maximum with other work **inside** `DB.mu` only. Discovery (including
its suspended range), a waiting candidate, a retained cursor and the
selected handoff can overlap another DB owner; add the live outside phase
rather than charging those phases to the writer lock. On definite refusal
the selected rows and debt are unchanged, and the sweep keeps its cutoff
and resumes at the unselected candidate. Old pins keep their original
Source/order rows under separate ownership, as does the preceding ordinary
expiry cursor. This does not qualify detached reclaim, other writer
profiles, Tarp internals, restart capacity, heap or RSS.

Reclamation uses fixed row widths to select up to 128 Source pairs before reading them. A partial page stops without reading the next pair. Primary and order reads, including the final order coverage pass, share a limit of 256 Source row visits and 1 MiB of encoded Source keys and values. A single valid wide pair can exceed the byte target to make progress. This is a scan limit, not the reclaim workspace allowance. Each commit atomically updates the remaining scope, pair and byte counts. Full reopen and native Backup/restore certify each descriptor and its remaining rows. Logical Snapshot reads and earlier pinned views use their own selected cuts.

**Retired Source reclaim workspace.** Budget `12R + 1 MiB` of live backing per
GraphStore, where `R` is its existing 33 MiB record envelope. This is a static
allowance, not an allocation or a new admission setting. The
[reclaim page](../core/graphstore/source_retirement_reclaim.go) holds `DB.mu`
from descriptor discovery through publication; take the maximum with other
GraphStore preparation under that mutex, not the sum. Reclaim skips an active
Source candidate. Certified Edge Create defers these pages from its planning
pin through commit or abort: cleanup advances the physical revision even
though it leaves the selected logical Edge rows unchanged. Releasing Create
reschedules any remaining debt. Other preparation outside the mutex, caller
backing and old readers or pins can still overlap reclaim.

For a descriptor key of `K = EdgeKeyBytes + 8` bytes and `p` admitted pairs,
the edits occupy at most `2p + 3 <= 259` slots. Their logical key/value payload
including the descriptor, ledger and manifest is at most
`P = p(2K + 78) + K + 111`. Multi-pair pages fit the `p(2K + 124)` scan charge
within 1 MiB. A valid one-pair page has `K <= R - 119` from the primary record
envelope, so `P <= 3R - 168`. The descriptor key is capped before copying,
the descriptor and ledger values have fixed widths, and Source reads admit
the derived exact widths. This also bounds failed preparations: a descriptor
no wider than `R` can derive a key with a fixed suffix beyond `R`, but it
cannot grow the page or the number of buffers.

| Phase | Backing charged to the page |
| --- | --- |
| Discovery and proof | Allow `2R` for the raw descriptor and decoded endpoint strings. Before scanning pairs, allow another `R` for unescape scratch or `2.25R` for re-encoding the Edge lookup, including growth overlap. During a scan, the two encoded scope prefixes use up to `2.5R`, the one live range's two seek buffers and their iterator copies up to `4R`, the retained edit keys for pairs up to `2R`, and final ordered-coverage lookahead up to `R`. The extra-descriptor check runs after the Source scans and adds at most `3R` for one key and its decoding, even on corruption. |
| Ordinary writer | Keep up to `2R` for descriptor state held by the pull iterator and `3.25R` for the edit key/value backing (including a grown replacement descriptor key). Add the copying `WriteBatch` arena, including old and new backing during growth: up to `2.25P` plus fixed slack. Do not add discovery seek buffers after their iterators exit. |
| Staged writer | Keep the descriptor state and the edit backing. Append the manifest in the reserved edit slice and sort it in place. Sizing and staging borrow that slice; there is no second full edit vector. The framed staged input, at most `3R + 72` bytes including record headers, is a separate volume charge. |

The terms are before fixed slack. On the pinned toolchain the capacity of a
grown wide byte slice is bounded by `1.25` times the requested size plus
rounding and fixed growth slack. The replaced buffer can overlap the new
one. The extra 1 MiB covers rounding for the limited number of wide buffers,
fixed rows and suffixes, and edit and batch slot backing. For multi-pair
pages, the 1 MiB input bound leaves room within the `R`-based terms for
per-key rounding even at 128 pairs. Tarp's internal read, commit and cache
workspace, allocator retention, heap peaks and RSS remain separate. Neither
this allowance nor the framed input charge proves physical capacity for
publication or recovery.

Source-order rebuild and verification check the fixed canonical Source and empty locator widths before application decoding and use. Recovery folds also require the scoped Edge header width, while general folds still allow both supported header shapes. The scans verify physical rows on their pinned cuts, then perform the existing order, ownership and census checks. These shape checks do not size general bucket scratch, aggregate startup work or Tarp's own reopen workspace.

**Startup Edge census on a certified cut.** The causal merge holds one raw
header, D3 and D4 key when all three cursors have a row. A nonmatching floor is
lookahead for a later Edge. A consumed row can coexist with its replacement
until the cursor advances. The separate Source fold holds the decoded Edge
identity and an order locator; after the last matching Source, the next
locator belongs to the next bucket and must survive the join. The census
compares the two decoded identities and headers and exhausts the Source
stream for coverage; it does not retain a per-Edge inventory.

While folding a bucket, [ordered Edge recovery](../core/graphstore/folded_edges.go)
derives one primary key from the verified encoded header key. Its capacity
is the header key width plus the optional 8-byte incarnation and the 25-byte
Source identity. The order comparison borrows that scope after the family
header; it needs no second encoded bucket or growth to append the identity.
On namespaced GraphOnly Full reopen with adjacent 1 MiB logical heads and
an escaped zero, the primary used 1,048,635 B at Source lookup. The prior fold
also held a distinct 1,318,912 B order-bucket backing at the same point.
Causal cursors and decoded strings, the independent scanner's raw keys,
unescape scratch, other recovery passes and Tarp internals are separate.
This is a backing observation and a scope bound, not a heap or RSS bound.

**Startup Source-order backfill.** When Full reopen finds no completion
marker, [the build and its verification](../core/graphstore/source_order_build.go)
derive scoped order keys from validated primary bytes. For a primary key
with length `P`, charge its owned capacity, the fixed 46 B Source value,
one `P + 28` B order key, and the copied batch arena capacity at Apply.
An ordinary arena can overlap its replacement during growth. A legal wide
order row applies alone and drops its arena before the next Source read.
The native GraphOnly probe held a 1,048,643 B primary, a 1,048,671 B order
key and a 1,056,768 B arena at the first Apply. The old walk decoded
1,048,594 B of endpoint strings and grew the order key to 1,318,912 B
capacity. The new path avoids the decoded copies and buffer growth.
The marker follows all writes and exact verification, without advancing
the application revision.
Independent pins, Tarp internals, GC retention, and later recovery
verification have separate lifetimes.

**Startup D4 deadline projections.** For a primary of width `P`, the
[builder](../core/graphstore/tombstone_deadline_index.go) admits the fixed
41 B floor value, validates the encoded identity and derives one `P + 12` B
deadline key. Apply borrows the copied batch arena. A legal wide companion
applies alone and drops that arena before the next primary read; the Edge
probe observed a 1,056,768 B singleton arena. The marked reverse check holds
the projected key and one reconstructed `P` B primary, then reads the fixed
floor value after validating the identity. Native namespaced GraphOnly
reopen probes observed these widths:

| D4 floor | Primary `P` | Deadline key `P + 12` | Strings previously decoded during each identity check |
| --- | ---: | ---: | ---: |
| Vertex | 1,048,594 B | 1,048,606 B | 1,048,581 B |
| Contribution | 1,048,627 B | 1,048,639 B | 1,048,586 B |
| Edge | 1,048,602 B | 1,048,614 B | 1,048,586 B |

Identity validation now borrows the encoded fields and produces no decoded
strings or unescape scratch. Previously those allocations occurred before
derivation in build, not during Apply. The marker and revision, plus the
Edge census, still follow the exact data rows. Independent pins, Tarp
backing, other recovery phases and allocator retention are separate.

Native Graph Backup, restore and Snapshot image reads match each Vertex
attachment to its ordered header and check the exact width of its verified
DATA before use. Complete Vertex pair scans use the same width proof, including
both cuts of Snapshot descriptor reuse, full recovery, selective recovery and
full-value Vertex ranges. Rows excluded by the applied overlay still verify
their physical DATA without needing a matching partner or Graph shape.
Physical hashing and logical Graph comparison also check the known fixed
widths of Graph headers, Source, causal floors, adjacency, topology, deadline
and retirement rows before comparing or hashing those bytes.
Physical image readers also admit only the exact GraphStore service keys and
widths for the three D4 revisions and the Edge floor census; opaque service
records retain their existing scan. Backup requires scoped Edge headers for
its selected Source census; Snapshot can compare both supported header forms.
The physical hash still receives exact ordered records, including owned
retirement debt, while logical comparison skips retired Source ranges. This
bounds individual Graph reads, not the aggregate of reconstructed keys on
both sides of a comparison or concurrent pins.

**Native Backup opaque service pass.** [`StateDigest`](../core/graphstore/backup.go)
hashes one owned key and DATA value at a time, without decoding service values
or keeping a list of rows. The Graph scan has already returned: its Vertex
iterator is closed and the retirement filter's last scope is no longer
referenced. The suspended Edge census can still hold one Edge row and its
encoded Source scope on the same pin. It resumes after hashing the service
rows, or stops on error. Allow `4R` per active digest for this phase, where
`R` is the 33 MiB record envelope: one service row and one Edge row each
fit one record; the Source scope is derived from the Edge key plus eight
bytes and fits within `R` before slice growth. On the pinned toolchain the
prefix can grow to `1.25R` plus fixed slack and rounding. The rest of the
allowance covers rounding, small key-copy buffers, framing and SHA-256 state,
independently of the number of retained service rows.

One [Backupper attempt](../server/backup/backup.go) covers the digest for
periodic, manual and shutdown Backup. The digest runs outside the GraphStore
writer lock. The application witness is read first on that same cut and
retains only summary fields. [Restore](../server/backup/graph_store_restore.go)
runs the same digest once on the new staged target before selection, whether
GraphOnly startup or an explicit witnessed restore. Restore does not take the
serving Backupper's slot. Other callers, older reader pins, other digest
phases, and Tarp's internal scan, copy and reopen workspace are separate.

The Snapshot Vertex descriptor planner joins ordered keys and fixed headers
before reading either attachment. It reads one payload for an eligible
insertion or removal and at most two for an exact matched-key comparison.
The predecessor payload is released before decoding the selected payload
or advancing the join. A successful proof still verifies every attachment
on both cuts. This bound is specific to raw payloads in the descriptor
planner; the physical digest pass, keys, decode scratch, retained edit plan
and Tarp buffers have separate lifetimes.

## Derived and transient state

| State | Current owner and bound | Lifetime and remaining work |
| --- | --- | --- |
| Storage caching | [Graph and Search Tarp budgets](../server/README.md#tarp-storage-budgets) apply per handle. Graph uses Full reopen and a 33 MiB record limit. Search is derived, uses indexed reopen and has a 4 MiB record limit. | The handle owns its Value LRU, B+tree cache/workspace, maintenance capacity and file handles. Effective options also affect row admission. Count both stores, record bytes outside these logical budgets and keep each configured bound consistent across open, restore and maintenance commands. |
| Graph queries | Public [read capture](../server/internal/dataruntime/graph_read.go) and [publication retry](../server/internal/dataruntime/committed_view.go) own admitted reads. GraphStore attributes ordinary query views and the retired generation subset to the same pin registry. | Point reads may borrow a separately certified prior cut during eligible publication. Scan uses the normal certified path. OFF and OIDC admit stored Vertex attachments, Edge point plans, projected key and Edge pages, and stored traversal work through the request pool. Stored Vertex reads return fetch and decode workspace after the cut closes and the response is assembled. Detached results and cursors stay charged through encoding. Each retry owns its attempt results. Vertex reads charge from the matched header and verify the actual attachment width and DATA. Ordered scans use the separate bounded engine workspace while reading encoded keys and admit each charged key before application use. Scoped Edge scans reserve fixed workspace for the Tail seek and Head candidates before the full pair check. Authorized Source folds admit their encoded work before decoding. The response owner returns transient request credit after the cut closes. Traversal and degree charge the exact logical adjacency width once, including denied candidates. |
| Search query and cursor state | [Search limits](../server/internal/query/config.go) cover query/work/concurrency and session TTL, entries, hits and bytes. [Search session storage](../server/internal/query/search_session.go) takes ownership of the detached continuation suffix without copying its payloads. | Charge the admitted ranked window, page clones, in-flight holders and old Search-policy instances. Add the [stored Vertex decode allowance](data-runtime-ownership.md#stored-vertex-decode-workspace) once across public queries, status and the native Search owners. A key-and-score Search reserves the ranked projection without reserving or loading a Vertex attachment. The first page and previously cloned continuation pages pass across the namespace boundary as owned responses. Preserve scoped, endpoint-bound cursor semantics and expiry. Treat any derived shared cache as evictable based on the consumer's certified index revision and time. |
| Authorization and OIDC | A [scope cache](../server/internal/authz/scope_cache.go) belongs to one immutable compiled policy. [OIDC key caching](../server/internal/oidc/key_cache.go) limits retained trust configurations and concurrent refreshes and uses trust revision and expiry. Login, registration and rate-control have their own owners. | Account for retained and borrowed scopes, concurrently live policies, fresh and pending identity work and their failures. An identity cache's refresh and verified lifetime remain consumer-owned if it shares eviction mechanics. |
| Native Snapshot and Backup | The [Snapshot tail manager](../server/internal/dataruntime/snapshot_tail.go) caps active tails, observed origins and queued plus borrowed entries and bytes. [Logical Backup](../server/internal/dataruntime/backup.go) has a pinned streaming path. [Physical Backup](../server/backup/graph_store.go) and [Receipt baseline archives](../server/backup/whole_state_archive.go) are distinct. | Each workflow owns network/IO wait, pin, spool and retained-read lifetime through its completion/cancellation path. Trace full Receipt and origin materialization through supported capture and restore. Keep active and candidate generations and old-reader debt in the same aggregate accounting. |
| Security control state | [Security materialization](../server/internal/security/control_materialization.go) owns the verified local application of control state. Current policy images, lineage, outcome evidence, consensus and custody include durable inputs and simultaneously live candidates. | Account for current limits, trusted-time and capability lifetime and recovery peaks. The separate persistence design owns any change to authoritative state, trusted retirement or custody. |

**Native staged Vertex prefix Delete.** The [publisher](../server/internal/dataruntime/prefix.go)
checks the growing exact Delete against the certified Subscribe send limit
and the fixed 32 MiB relay-record envelope, including the accepted-index
sidecar. The [GraphCache selector](../core/graphcache/storage_prefix.go)
does this after scope, liveness, applied-absence and causal filtering, before
keeping each victim and its per-key evidence. The count cap still applies to
live candidates before causal filtering. Discovery uses one current encoded
key, fixed metadata and one row's reconstruction and decode scratch under the
existing Graph record envelope, in addition to the retained selection and
range bounds. An encoded identity of length `K` takes at most `12 + 2K` bytes
in the ordered tuple. The serving identity codec retains the decoded string,
not that tuple or its unescape scratch. The scan iterator unwinds before
compact preimage verification and staging. One mutation publisher holds the
selection per runtime. Capacity refusal leaves without staging a writer or
taking Original custody. This bounds retained victim identities, not total
scan work, writer or Tarp buffers, request-owned bounds, old pins, or RSS.

The application LRU can share typed eviction, cost accounting and metrics. Each consumer owns its key's store and revision provenance, its observation-time validity and authorization checks, plus any pending load reservations. Compare reuse of decoded values, ordered adjacency pages, exact folds and Receipt results under comparable total budgets. An eviction releases optional reuse; authoritative existence and accepted-operation repair remain defined by their owners.

GraphStore has one managed Snapshot generation slot. Managed Snapshot selection transfers the slot from the staged candidate to the replaced generation in the same commit that changes the active cut. An abandoned candidate or replaced predecessor holds the slot across reopen until bounded logical reclamation completes. A retry can advance one batch before deferring admission; it cannot reclaim a held read pin or Source retirement owner. The slot is not a byte reservation: deleting indexed rows does not free physical capacity for the next install. Tarp reclamation and compaction still require ordinary filesystem headroom and must respect engine pins. Replay scratch and independently pinned cuts outside the managed slot keep their own limits and lifetimes.

**Ordinary retired-generation reclaim.** The [worker and managed Snapshot
retry](../core/graphstore/generation.go) share one `DB.mu` chunk. Both Graph
and opaque Service keys at public GraphStore opens and restores fit
`K <= R - 48` (`R = 33 MiB`): Tarp admits and Full recovery checks the
encoded record, including its 48-byte header and any value. The hidden
generation writer enforces the same per-record limit. Internal handles
can have different Tarp limits; reclaim imposes no new record cap.

One Tarp snapshot supplies the sequential Graph and Service key ranges.
The native cursor can construct one bounded lookahead key before the
iterator admits it into the delete batch. The shared budget is 256 rows
and a 1 MiB target (`K + 48` per delete). A legal wide first key occupies
a page by itself. There are no DATA values or decoded rows. The copying
`WriteBatch` keeps at most 257 slots, including the marker delete on a
completed page. Apart from the native cursor, count one yielded key
(at most 1 MiB) plus up to `2.25Q` for old and new
arena backing during growth, with `Q = 1 MiB + 9` and fixed rounding
slack. A wide page copies its only yielded key into an empty arena.
Marker append can grow that arena with `Q = K + 9`, but the yielded key
is no longer live. Apply borrows the settled batch; Tarp's own index,
DATA segment set and commit backing are separate.

Both iterators and their short engine snapshot release before Apply.
No row key or new pin spans pages. The worker keeps at most 64 marker
IDs and the pass bound outside the chunk. Active, staged, replay-owned,
pinned retired and Source-debt-owned generations remain protected.
The marker and managed reservation stay until the final deletes apply.
Take the maximum with the other `DB.mu` phases, not a second writer
budget. Those phases can still overlap caller work outside the mutex and
independent old pins, which are charged to their owners.

Graph Backup discovery keeps one candidate when it needs the newest point.
Finite retention seals the canonical IDs from one directory scan in fixed-size
sort runs. The owned attempt holds those keys through publication and cleanup,
and releases its scratch on exit. Each deletion verifies the point and syncs
the destination directory before advancing in descending ID order.

Search startup and rebuild release their Graph view once the document stream
unwinds. Posting construction and verification read the derived index rows.
The selector checks the captured source witness against a fresh Graph writer cut.

## Composing serving workspaces

For one certified namespaced GraphOnly or Receipt runtime, fix the configured
limits and count only acquired admission slots. Let `R = 33 MiB`, the Graph
record envelope. Sum the base handles, independently live reservations and
retained state, and the foreground and maintenance phases below. Take a
maximum only for work excluded by the same gate. A borrower extends the
backing's lifetime; it does not introduce another copy. These are application
backing bounds and reservation limits, not measured heap or RSS.

| Owner | What to count once, and what can overlap it |
| --- | --- |
| Graph and derived Search handles | One Graph and, when enabled, one Search handle, each with its own B+tree and value-cache budgets (128 MiB each by default). Each live ReadView owns a pin; the registry counts them by physical generation. A pin can keep an old version after selection without allocating a second handle or resident Graph projection. The request, exporter, or worker owns the pin until release. Engine history and reclamation attributed to active and retired pins are separate. |
| Public Data and Search | Count the shared 2 GiB OFF reservation (Data and WatchChanges) or the shared 2 GiB OIDC CurrentOutput reservation (at most eight admitted requests), not both. Browser and API share the chosen pool for admitted input, Graph assembly and detached output through encoding. Search also has separate limits for ranking, retained cursor suffixes and in-flight publications. A detached page uses public credit; a continuation does not open another Graph or Search pin. Point, scan, traversal and Search's final Vertex projection already cover the storage decoder. For the other Search reads and status, add at most `2 GiB/3` in OFF or `8R` in OIDC for the concurrent codec backing in the [decoder ledger](data-runtime-ownership.md#stored-vertex-decode-workspace). Outside that pool add up to `3R` for one metrics owner, one refresh and one local validator. Advance excludes Search readers and the local validator during its decode, so use the maximum in that interval. Rebuild can decode before selector admission while those owners are active. |
| Peer receive and relay | Count the finite-frame wire and decoded receive budgets above once across Pump and anti-entropy, including both Snapshot tails. An owned pending clone can coexist with its receive frame until Apply returns. The pending input and structure credits follow the Original through promotion and repair. The relay ring holds compact references; besides the writer, one queued and one dispatching full Original can be live. Count them only if they do not alias an already-owned Original. Count the ticketed replay/live-queue credits and [relay delivery pool](../server/internal/dataruntime/relay_delivery_budget.go) once: up to two raw workspaces of `3R + 8 KiB`, the checked decoded pool and one complex/dense fallback slot. Decode/send credit can outlive a resolved ticket's Graph pin. The sender's projected Snapshot tails are separate (up to 64 MiB and 4,096 entries across eight tails). |
| Receipt rows and clock | The active and retired catalog is durable, not a resident copy. Status uses public credit for one reusable `4R` row workspace, request-indexed observations, and only the retired-policy epochs looked up for that request (at most 10,000 IDs). Clock-only persistence is a fixed control write. A foreground reservation holds input and reserved results across pressure turns before taking the Graph stage. Within the writer, a prune turn retains up to 256 fixed-width effects and their group, reverse and deadline index edits. Each candidate reread has bounded engine backing; a row that does not fit the 4 MiB cumulative target is not decoded or added to the page. It is reconsidered next turn, when the first expired row can exceed that target. Background and foreground pruning share the Store and GraphStore writer, not separate prune workspaces. Independent old pins retain their own engine history. |
| Logical and physical exports | For logical Backup and native Snapshot senders, let `B` and `S` be the respective [export work charges](../server/internal/dataruntime/export_work.go). Their joint bound is `2*max(B,S)+min(B,S)`; do not add it again for a Backup HTTP request that holds the same credit through output cleanup. Pins can remain during a blocked send. Tail, wire and pinned engine history have separate owners. The physical Backupper has one separate attempt, including the opaque service digest phase above. |
| Cold selected Snapshot receiver | The staged Source correction batch is flushed before streamed frozen verification. Selected rebuild releases the old serving projection and streams a verified Vertex pair, its decoded backing and codec scratch from the selected pin. Include the raw D3 lookahead as described above, not a decoded copy of an unconsumed key. GraphOnly clears descriptor reuse eligibility when there is a durable Edge partition, and Receipt bypasses `reusableReceiptGraph` when selected rebuild is required. Do not add the descriptor comparison planner to this path. The receive candidate and any independently surviving export/read pin still have separate lifetimes. |

For foreground mutation and maintenance, split work at the two gates:

- **Serving publication gate.** Only one foreground publication or online
  expiry writer can own the Graph stage, Relay encoding and selected
  handoff at once. Requests waiting for the gate can already hold admitted
  input and request-side preparation. A foreground stage keeps its owned
  effects and preimages until publication or abort, including while the
  writer prepares again. One local Original can remain in repair while a
  separate eligible peer write proceeds. Input credits do not price a
  repair's additional retained projection. Count the Search validator's
  captured proposal and current projection with its actual attempt, not
  again as another refresh. The joined worker's Search journal, relay and
  Receipt service turns run sequentially, each under the shared publication
  gate. They do not overlap the exclusive Graph writer or its selected
  handoff.
- **GraphStore writer mutex.** Add live work *outside* `DB.mu` to the
  maximum of the eligible writers *inside* it: foreground row preparation,
  online expiry apply, service maintenance, and detached Source or generation
  reclaim. In an ordinary-to-staged attempt the ordinary arena and edit maps
  are released before the bounded run preparation on the same preimage. Take
  the maximum of those writer phases, retaining the caller's stage, not the
  sum of two arenas. The mixed mutation scratch limit is specific to that
  operation, not an overall writer limit. The joined worker can run detached
  Source reclaim without the publication gate. Its `12R + 1 MiB` allowance
  can overlap a foreground stage outside `DB.mu`, a waiting expiry plan, or
  selected handoff, but not another writer inside that mutex. Detached
  Source reclaim skips an active Source candidate.
- **Expiry outside the writer.** `onlineExpiryMu` owns one discovery or
  structural turn. Keep up to six inherited ordinary key positions and,
  during an ordinary page, the dormant structural cursor (up to `2R`).
  A newly captured key belongs to the active plan; unchanged cursor copies
  share backing. Discovery and the waiting plan can overlap the foreground
  writer. The selected plan/effects and sequential minimum read still own
  the serving gate after releasing `DB.mu`. Add that handoff only to work
  that can then run, not to another foreground publication or the expired
  writer arena. The per-page allowances above already include that page's
  plan/effects where live; do not add a second full page to those phases.

For the covered settled Graph, causal floors, durable Receipt and relay
suffix, growing the durable row counts does not add a matching application
collection. The cold selected Snapshot evidence compares 1 and 129 Edges
with their Sources and causal rows, with the original pin unchanged through
selection. It covers the recorded GraphOnly and Receipt rebuild profiles,
not other repair or compatibility projections.

**Clean Edge Prefix Delete.**
[`commitAdmittedStoredEdgePrefixDelete`](../server/internal/dataruntime/prefix.go)
uses one pinned reader and application sample under the serving and Graph
stage locks. The scoped Source-order scan counts live candidates before causal
filtering. It checks the same header/D3/D4 decision used by the stage, then
charges only accepted identities before retaining them. The exact Delete
relay frame (if limited) and 32 MiB WAL record, including accepted indexes,
both bound the retained endpoint bytes. The effective candidate limit and
the per-item framing bound the accepted slots. Retained strings own decoded
endpoints, not composite keys; repeated tails can share backing.

Add one stopped tail iterator and one stopped head iterator to the accepted
set during the scan, including their seek bounds and the current raw and
decoded keys. The one-candidate Source fold and the subsequent causal point
probes are sequential, not two concurrent per-candidate workspaces. Both use
bounded rows under `R` and do not retain an entry for a skipped candidate.
The scan unwinds before the stage builds Source edits on the same reader and
time. The accepted vector, stage slots and final protobuf fields share the
endpoint strings; account for their separate descriptors and the writer
preparation and encoding, not another decoded candidate collection. The
selection pin closes before the writer. An already-pinned Backup still owns
its old engine version independently through selection and streaming.

In certified GraphOnly and Receipt tests, a 512-byte frame limit stops at
the second candidate (574 bytes), not the third (819 bytes). No selected
revision, Origin, relay or repair custody changes; the one-victim retry
selects while the Backup still holds the prior pin. This covers ordinary
clean stored publication, not dirty candidate ordering, an applied Reset,
Original repair, or an embedded compatibility projection.

This is a scoped serving ledger, not a total memory cap. It does not qualify
other Snapshot/repair projection profiles, the independent Origin witness,
live OIDC authority, Tarp internal allocation or retained DATA/INDEX, recovery
capacity across restart, or comparative performance.

## Responsibility and dependency map

| Module and normal entry point | Current dependency and owner | Migration boundary |
| --- | --- | --- |
| Core graph rules and storage | [Core package boundaries](../core/README.md#graph-package-boundaries) describe graph rules, GraphCache and GraphStore. GraphStore uses Tarp. | Keep Core a Lantern-module leaf. Put graph rules and bounded plans behind consumer contracts, and keep Tarp rows and physical authority with the adapter. Keep explicit standalone/test RAM storage as its own profile. |
| Server Connect data operations | [Connect handlers](../server/service/connect.go) delegate to the [public API](../server/internal/dataruntime/public_api.go) and Executor. [GraphStorage codecs](../server/internal/graphstorage/vertex.go) bind concrete stored Vertex values. | Keep request/response mapping and transport failure handling at the boundary. The data application controls authorization, cut selection, publication and repair. A borrowed logical read cannot extend physical storage lifetime. |
| Server replication, Backup, boot and Security | [Graph startup composition](../server/provider/graph_storage.go) constructs and certifies the serving unit. [Runtime ownership](data-runtime-ownership.md) governs the application, Snapshot, Backup and workers. [Security transport](../server/internal/securitytransport/) adapts the verified authority. | Workflow owners have narrow ports to physical, peer and archive I/O, with the data owner authorizing mutation publication and selection. Composition acquires, certifies, drains and unwinds resources. Security authority owns the trusted capability and its expiry. |
| Go SDK and wire contract | [Go SDK layout](../sdks/go/README.md#package-layout-and-dependencies) locates retry policy, identity, failover, receipt continuity and encoding. The generated PB module is a leaf shared by Server and clients. | Keep an attempt and the dispatch/retry decision distinct. Give per-request identity and Receipt continuity explicit ownership. Preserve public aliases, cancellation and exact continuation semantics. |
| Dart, Node and Rust SDKs | [Dart online](../sdks/dart/README.md), [offline core](../sdks/dart/offline/README.md) and [SQLite adapter](../sdks/dart/offline_sqlite/README.md) form the client-side Dart dependency chain. [Node](../sdks/node/README.md) and [Rust](../sdks/rust/README.md) maintain their own entry points and transport/codec boundaries. | Verify client lifetimes and acceptance per supported SDK and language. Choose actual package placement from the changed responsibility and its consumers. |

## Evidence and remaining gates

Use [#2412](https://github.com/anaregdesign/lantern/issues/2412) and [#2274](https://github.com/anaregdesign/lantern/issues/2274) as the existing workload and qualification record. Keep fixed-hot-set/cardinality tests distinct from full-corpus operating profiles. Declare the affected row and work limits before timing, then measure heap retention and lifecycle peaks alongside foreground p99 and physical work. Use a separate equal-budget cache comparison after isolating a residency change on identical Tarp settings and application cache bypass.

A family can switch authority after its entry points, exact accounting, failure/repair and supported recovery agree on the new source of truth. Verify the absence of full settled and temporary copies for that family, including Snapshot staging and replay. Distinguish clean rejection, uncertain commit and confirmed commit with interrupted visibility, and keep evidence from the exact reviewed source. Candidate directory names remain a result of the work.
