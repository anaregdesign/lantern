/**
 * Promise-based Connect client for the Lantern service.
 *
 * Two entrypoints, one client class:
 *
 *   - `import { connect } from "lantern-sdk";`
 *     `connect("http://host:6380")` — Node h2c (HTTP/2)
 *     via `@connectrpc/connect-node`.
 *   - `import { connectWeb } from "lantern-sdk/web";`
 *     `connectWeb("http://host:6380")` — browser fetch
 *     (HTTP/1.1) via `@connectrpc/connect-web`. No
 *     `@connectrpc/connect-node` code is pulled into the browser
 *     bundle.
 *
 * Advanced consumers can inject any `@connectrpc/connect` `Transport`
 * directly via `Lantern.withTransport(transport)` — useful for tests
 * with a transport mock or for embedding the client in a host that
 * already owns the transport (e.g. an Electron renderer).
 *
 * Batch helpers (`putVertices`, `addEdges`, `putEdges`,
 * `deleteVertices`, `deleteEdges`, `deleteEdgeContributions`) auto-chunk at
 * `ConnectOptions.batchChunkSize` (default 1000) and throw
 * `BatchError` with a fully observed `written` prefix on partial failure;
 * the failed chunk's original result may be unknown.
 *
 * Wire: Connect protocol. The Node transport uses binary by default; the
 * browser entrypoint intentionally keeps Connect-Web JSON unless callers opt
 * into binary. Built on @connectrpc/connect v2 + codegen via
 * @bufbuild/protoc-gen-es (single plugin emits both message classes and the
 * service schema descriptor `LanternService`).
 */

import {
  Code,
  ConnectError,
  type Client,
  type Interceptor,
  type Transport,
  createClient,
} from "@connectrpc/connect";
import { fromJson, toJson, type JsonValue } from "@bufbuild/protobuf";

import {
  EdgeSchema,
  LanternService,
  MatchMode as PbMatchMode,
  Objective as PbObjective,
  Reduction as PbReduction,
  ScanOrder as PbScanOrder,
  SearchHitProjectionStatus as PbSearchHitProjectionStatus,
  SearchProjection as PbSearchProjection,
  Weighting as PbWeighting,
  VertexSchema,
  type Edge as PbEdge,
  type GetReplicationStatusResponse,
  type GetServerStatusResponse,
  type Vertex as PbVertex,
} from "./gen/graph/v1/graph_pb.js";
import { LanternChangeService, ChangeProjection } from "./gen/graph/v1/changes_pb.js";
import { decodeChangeFrame, type WatchChangesOptions, type ChangeFrame } from "./scoped-changes.js";
import { LanternReplicationService, SubscribeProjection } from "./gen/graph/v1/replication_pb.js";

import {
  BatchError,
  FailedPreconditionError,
  InvalidArgumentError,
  LanternError,
  MutationAcceptance,
  NotFoundError,
  ReceiptMutationUncertainError,
  ReceiptReconciliationError,
  SearchContinuationLimitedError,
  wrapConnectError,
} from "./errors.js";
import { checkMutationAcceptance } from "./mutation-acceptance.js";
import {
  Duration,
  Float32,
  Int32,
  Reduction,
  Objective,
  Uint32,
  Uint64,
  Weighting,
  fromEdgeJson,
  fromVertexJson,
  edgeInputToJsonAt,
  toEdgeJson,
  vertexInputToJsonAt,
  edgeRecordToJson,
  vertexRecordToJson,
  type Edge,
  type EdgeInput,
  type Graph,
  type SearchHit,
  type SearchPage,
  type Vertex,
  type VertexInput,
} from "./values.js";
import {
  createEdgeOutcomeFromWire,
  validateCreateEdgeInput,
  type CreateEdgeOutcome,
} from "./create-outcome.js";
export type { CreateEdgeOutcome } from "./create-outcome.js";
import { putOutcomeFromWire, type PutOutcome } from "./put-outcome.js";
export type { PutOutcome } from "./put-outcome.js";

/** Index-aligned result of one vertex Put. */
export interface VertexPutResult {
  key: string;
  outcome: PutOutcome;
}

/** Index-aligned result of one edge Put. */
export interface EdgePutResult {
  tail: string;
  head: string;
  outcome: PutOutcome;
}

/** Request-index-aligned observations of contributions removed by one call. */
export interface EdgeContributionDeleteBatchResult {
  readonly deleted: number;
  readonly existed: readonly boolean[];
}

function checkedContributionDeleteResult(
  response: { deleted: number; existed: readonly boolean[] },
  expected: number,
): EdgeContributionDeleteBatchResult {
  if (
    response.existed.length !== expected ||
    response.existed.some((value) => typeof value !== "boolean")
  ) {
    throw new LanternError(
      `server returned ${response.existed.length} contribution Delete outcomes for ${expected} items`,
    );
  }
  const deleted = response.existed.filter(Boolean).length;
  if (response.deleted !== deleted) {
    throw new LanternError(
      `server returned deleted=${response.deleted} for ${deleted} true contribution Delete outcomes`,
    );
  }
  return { deleted, existed: response.existed };
}

function expirationFromJson(json: Record<string, unknown>): Date | null {
  const value = json.expiration;
  return typeof value === "string" ? new Date(value) : null;
}

function clientBoundedPutOutcome(
  outcome: PutOutcome,
  initiallyLive: boolean,
  expiration: Date | null,
  observedAt: Date,
): PutOutcome {
  if (
    outcome === "appliedAndLive" &&
    (!initiallyLive || (expiration !== null && expiration.getTime() <= observedAt.getTime()))
  ) {
    return "expired";
  }
  return outcome;
}
import {
  type ConnectOptions,
  DEFAULT_BATCH_CHUNK_SIZE,
  type DeleteByPrefixOptions,
  type DeleteEdgesByPrefixOptions,
  type EdgeScanOptions,
  type IlluminateOptions,
  type MatchMode,
  type ScanOptions,
  type SearchOptions,
} from "./options.js";
import {
  createIncrementalSearch,
  type IncrementalSearch,
  type IncrementalSearchOptions,
} from "./incremental-search.js";
import {
  contribIdFrom,
  makeNonce,
  normalizeEdgeContributionRefs,
  validateContribId,
  type EdgeContributionRef,
} from "./contrib.js";
import { decayContributions, type DecayOptions } from "./decay.js";
import {
  DEFAULT_RESTORE_CHUNK_SIZE,
  type BackupRecord,
  type RestoreSource,
  type RestoreStats,
} from "./backup.js";
import { pingHealth, type PingOptions } from "./health.js";
import {
  decodeIdentityFrame,
  IdentityNextCursor,
  type IdentityFrame,
  type IdentitySubscribeOptions,
} from "./changes.js";
import {
  normalizeReceiptEdgeRefs,
  operationIDIssuedAtUnixMs,
  operationIDToBytes,
  parseOperationID,
  receiptCapabilityFromWire,
  receiptContextForItemCount,
  receiptContextToWire,
  receiptContinuityDifference,
  receiptStatusesFromWire,
  RECEIPT_STATUS_MAX_ITEMS,
  type EdgeAddReceiptBatchResult,
  type EdgeAddReceiptInput,
  type EdgeAddReceiptResult,
  type EdgeDeleteReceiptBatchResult,
  type EdgeDeleteReceiptResult,
  type EdgeContributionDeleteReceiptBatchResult,
  type EdgeContributionDeleteReceiptResult,
  type OperationID,
  type ReceiptCapability,
  type ReceiptMutationIntent,
  type ReceiptMutationKind,
  type ReceiptOperationContext,
  type ReceiptStatus,
  type VertexDeleteReceiptBatchResult,
  type VertexDeleteReceiptResult,
  type VertexPutReceiptBatchResult,
  type VertexPutReceiptResult,
} from "./receipts.js";

/**
 * Upper bound for the auto-chunk size. Contrib-ID idempotency keys (#895)
 * pack a uint16 per-chunk index into their low bytes, so a chunk larger than
 * 65536 edges would wrap index 65536 back to 0 and collide two contributions
 * under one sequence — silently dropping a weight. chunkSize() clamps to this
 * (mirrors the Go SDK's maxBatchChunkSize).
 */
const MAX_BATCH_CHUNK_SIZE = 1 << 16;
const MAX_JAVASCRIPT_DATE_MS = 8_640_000_000_000_000n;

function isDefiniteReceiptMutationRejection(error: unknown): boolean {
  if (!(error instanceof ConnectError)) return false;
  switch (error.code) {
    case Code.InvalidArgument:
    case Code.Unauthenticated:
    case Code.PermissionDenied:
      return true;
    default:
      return false;
  }
}

function cloneReceiptVertexValue(value: VertexInput["value"]): VertexInput["value"] {
  if (value instanceof Uint8Array) return new Uint8Array(value);
  if (value instanceof Date) return new Date(value.getTime());
  if (value instanceof Duration) return new Duration(value.seconds, value.nanos);
  if (value instanceof Int32) return new Int32(value.value);
  if (value instanceof Uint32) return new Uint32(value.value);
  if (value instanceof Uint64) return new Uint64(value.value);
  if (value instanceof Float32) return new Float32(value.value);
  return value;
}

function cloneReceiptVertexInput(input: VertexInput, index: number): Readonly<VertexInput> {
  if (
    typeof input !== "object" ||
    input === null ||
    typeof input.key !== "string" ||
    input.key.length === 0
  ) {
    throw new InvalidArgumentError(
      `receipt Vertex Put input[${index}] requires a nonempty string key`,
    );
  }
  if (input.ttlSeconds !== undefined && !Number.isFinite(input.ttlSeconds)) {
    throw new InvalidArgumentError(`receipt Vertex Put input[${index}] ttlSeconds must be finite`);
  }
  if (
    input.expiration !== undefined &&
    (!(input.expiration instanceof Date) || !Number.isFinite(input.expiration.getTime()))
  ) {
    throw new InvalidArgumentError(
      `receipt Vertex Put input[${index}] expiration must be a valid Date`,
    );
  }
  if (input.ttlSeconds !== undefined && input.expiration !== undefined) {
    throw new InvalidArgumentError(
      `receipt Vertex Put input[${index}] cannot specify both ttlSeconds and expiration`,
    );
  }
  const snapshot: VertexInput = {
    key: input.key,
    value: cloneReceiptVertexValue(input.value),
  };
  if (input.ttlSeconds !== undefined) snapshot.ttlSeconds = input.ttlSeconds;
  if (input.expiration !== undefined) {
    snapshot.expiration = new Date(input.expiration.getTime());
  }
  return Object.freeze(snapshot);
}

function prepareReceiptVertexInputs(
  inputs: readonly VertexInput[],
  context: ReceiptOperationContext,
): {
  snapshots: readonly Readonly<VertexInput>[];
  vertices: readonly PbVertex[];
} {
  if (!Array.isArray(inputs) || inputs.length === 0) {
    throw new InvalidArgumentError("receipt Vertex Put requires at least one vertex");
  }
  const snapshots = Object.freeze(inputs.map(cloneReceiptVertexInput));
  const vertices = Object.freeze(
    snapshots.map((input, index) => {
      const issuedAt = operationIDIssuedAtUnixMs(context.operationIds[index]!);
      if (issuedAt > MAX_JAVASCRIPT_DATE_MS) {
        throw new InvalidArgumentError(
          `receipt operationIds[${index}] issuance time exceeds the JavaScript Date range`,
        );
      }
      return fromJson(VertexSchema, vertexInputToJsonAt(input, Number(issuedAt)) as JsonValue);
    }),
  );
  return { snapshots, vertices };
}

function cloneReceiptEdgeAddInput(
  input: EdgeAddReceiptInput,
  index: number,
): Readonly<EdgeAddReceiptInput> {
  if (
    typeof input !== "object" ||
    input === null ||
    typeof input.tail !== "string" ||
    input.tail.length === 0 ||
    typeof input.head !== "string" ||
    input.head.length === 0
  ) {
    throw new InvalidArgumentError(
      `receipt Edge Add input[${index}] requires nonempty tail and head`,
    );
  }
  const weight = Math.fround(input.weight);
  if (
    typeof input.weight !== "number" ||
    !Number.isFinite(input.weight) ||
    !Number.isFinite(weight)
  ) {
    throw new InvalidArgumentError(
      `receipt Edge Add input[${index}] weight must be finite float32`,
    );
  }
  if (input.ttlSeconds !== undefined && !Number.isFinite(input.ttlSeconds)) {
    throw new InvalidArgumentError(`receipt Edge Add input[${index}] ttlSeconds must be finite`);
  }
  if (
    input.expiration !== undefined &&
    (!(input.expiration instanceof Date) || !Number.isFinite(input.expiration.getTime()))
  ) {
    throw new InvalidArgumentError(
      `receipt Edge Add input[${index}] expiration must be a valid Date`,
    );
  }
  if (input.ttlSeconds !== undefined && input.expiration !== undefined) {
    throw new InvalidArgumentError(
      `receipt Edge Add input[${index}] cannot specify both ttlSeconds and expiration`,
    );
  }
  if (!(input.contribId instanceof Uint8Array)) {
    throw new InvalidArgumentError(
      `receipt Edge Add input[${index}] contribId must be a Uint8Array`,
    );
  }
  const contribId = new Uint8Array(validateContribId(input.contribId));
  if (!contribId.some((value) => value !== 0)) {
    throw new InvalidArgumentError(`receipt Edge Add input[${index}] contribId must be nonzero`);
  }
  const snapshot: EdgeAddReceiptInput = {
    tail: input.tail,
    head: input.head,
    weight,
    contribId,
  };
  if (input.ttlSeconds !== undefined) snapshot.ttlSeconds = input.ttlSeconds;
  if (input.expiration !== undefined) {
    snapshot.expiration = new Date(input.expiration.getTime());
  }
  return Object.freeze(snapshot);
}

function prepareReceiptEdgeAddInputs(
  inputs: readonly EdgeAddReceiptInput[],
  context: ReceiptOperationContext,
): {
  snapshots: readonly Readonly<EdgeAddReceiptInput>[];
  edges: readonly PbEdge[];
  contribIds: readonly Uint8Array[];
} {
  if (!Array.isArray(inputs) || inputs.length === 0) {
    throw new InvalidArgumentError("receipt Edge Add requires at least one edge");
  }
  const snapshots = Object.freeze(inputs.map(cloneReceiptEdgeAddInput));
  const edges = Object.freeze(
    snapshots.map((input, index) => {
      const issuedAt = operationIDIssuedAtUnixMs(context.operationIds[index]!);
      if (issuedAt > MAX_JAVASCRIPT_DATE_MS) {
        throw new InvalidArgumentError(
          `receipt operationIds[${index}] issuance time exceeds the JavaScript Date range`,
        );
      }
      return fromJson(EdgeSchema, edgeInputToJsonAt(input, Number(issuedAt)) as JsonValue);
    }),
  );
  return {
    snapshots,
    edges,
    contribIds: Object.freeze(snapshots.map((input) => new Uint8Array(input.contribId))),
  };
}

function normalizeReceiptVertexKeys(keys: readonly string[]): readonly string[] {
  if (!Array.isArray(keys) || keys.length === 0) {
    throw new InvalidArgumentError("receipt Vertex Delete requires at least one key");
  }
  return Object.freeze(
    keys.map((key, index) => {
      if (typeof key !== "string" || key.length === 0) {
        throw new InvalidArgumentError(
          `receipt Vertex Delete key[${index}] must be a nonempty string`,
        );
      }
      return key;
    }),
  );
}

/** Maps the SDK's string match mode onto the wire enum. */
function toPbMatchMode(m: MatchMode | undefined): PbMatchMode {
  switch (m) {
    case "all":
      return PbMatchMode.ALL;
    case "min-should":
      return PbMatchMode.MIN_SHOULD;
    case undefined:
      return PbMatchMode.UNSPECIFIED;
    default:
      return PbMatchMode.ANY;
  }
}

function toPbSearchProjection(projection: SearchOptions["projection"]): PbSearchProjection {
  switch (projection) {
    case "full-vertex":
      return PbSearchProjection.FULL_VERTEX;
    case "key-score":
      return PbSearchProjection.KEY_SCORE;
    default:
      return PbSearchProjection.UNSPECIFIED;
  }
}

function fromPbSearchProjectionStatus(
  status: PbSearchHitProjectionStatus,
): SearchHit["projectionStatus"] {
  switch (status) {
    case PbSearchHitProjectionStatus.KEY_SCORE:
      return "key-score";
    case PbSearchHitProjectionStatus.SNAPSHOT:
      return "snapshot";
    case PbSearchHitProjectionStatus.MISSING:
      return "missing";
    case PbSearchHitProjectionStatus.REPLACED:
      return "replaced";
    default:
      return undefined;
  }
}

const MAX_UINT32 = 0xffff_ffff;

function validateSearchInteger(name: string, value: number | undefined, max = MAX_UINT32): void {
  if (value === undefined) return;
  if (!Number.isFinite(value) || !Number.isInteger(value) || value < 0 || value > max) {
    throw new InvalidArgumentError(
      `search: ${name} must be an integer in [0, ${max}]; got ${value}`,
    );
  }
}

function validateSearchOptions(opts: SearchOptions): void {
  validateSearchInteger("limit", opts.limit);
  validateSearchInteger("minShouldMatch", opts.minShouldMatch);
  validateSearchInteger("fuzziness", opts.fuzziness, 2);
  if (
    opts.matchMode !== undefined &&
    opts.matchMode !== "any" &&
    opts.matchMode !== "all" &&
    opts.matchMode !== "min-should"
  ) {
    throw new InvalidArgumentError(`search: unrecognized matchMode ${String(opts.matchMode)}`);
  }
  if (
    opts.projection !== undefined &&
    opts.projection !== "key-score" &&
    opts.projection !== "full-vertex"
  ) {
    throw new InvalidArgumentError(`search: unrecognized projection ${String(opts.projection)}`);
  }
  if ((opts.minShouldMatch ?? 0) !== 0 && opts.matchMode !== "min-should") {
    throw new InvalidArgumentError('search: minShouldMatch requires matchMode "min-should"');
  }
  if (!opts.phrase) return;
  if (opts.matchMode !== undefined) {
    throw new InvalidArgumentError("search: phrase cannot be combined with an explicit matchMode");
  }
  if ((opts.minShouldMatch ?? 0) !== 0) {
    throw new InvalidArgumentError("search: phrase cannot be combined with minShouldMatch");
  }
  if ((opts.fuzziness ?? 0) !== 0) {
    throw new InvalidArgumentError("search: phrase cannot be combined with fuzziness");
  }
  if (opts.prefixTerms === true) {
    throw new InvalidArgumentError("search: phrase cannot be combined with prefixTerms");
  }
}

/**
 * Maps the SDK scan order ("asc" | "desc" | undefined) to the wire ScanOrder
 * enum (#898). Undefined and "asc" both send SCAN_ORDER_ASC so a paginated
 * scan's order is explicit on every page and the server's order-bound cursor
 * check has a concrete value to compare against.
 */
function toPbScanOrder(order: "asc" | "desc" | undefined): PbScanOrder {
  return order === "desc" ? PbScanOrder.DESC : PbScanOrder.ASC;
}

/**
 * Builds the wire SearchOptions from the SDK options, returning undefined when
 * no relevance option is set so the server applies its configured defaults
 * (matching the Go SDK: an explicit matchMode — even "any" — is sent literally).
 */
function buildSearchOptions(opts: SearchOptions) {
  const advanced =
    opts.matchMode !== undefined ||
    (opts.minShouldMatch ?? 0) > 0 ||
    (opts.fuzziness ?? 0) > 0 ||
    opts.prefixTerms === true ||
    opts.phrase === true;
  if (!advanced) return undefined;
  return {
    matchMode: toPbMatchMode(opts.matchMode),
    minShouldMatch: opts.minShouldMatch ?? 0,
    phrase: opts.phrase ?? false,
    fuzziness: opts.fuzziness ?? 0,
    prefixTerms: opts.prefixTerms ?? false,
  };
}

/**
 * Constructor arguments for `Lantern.connect` /
 * `Lantern.connectWeb`. The HTTP base URL is the only required field;
 * everything else either has a sensible default or is an opt-in
 * tuning knob.
 */
export interface LanternArgs {
  options?: ConnectOptions;
  /**
   * OIDC access token or named machine credential for protected servers.
   * Attached as `Authorization: Bearer <token>` on every call via a
   * Connect interceptor prepended ahead of `interceptors`. Bearer tokens
   * over plaintext h2c are sniffable — use an https:// baseUrl outside
   * trusted networks.
   */
  token?: string;
  /**
   * Optional list of Connect interceptors run on every unary call.
   * The order matches @connectrpc/connect's `Interceptor[]` chain —
   * the first entry sees outgoing requests first and responses last.
   * Use an interceptor to set custom request headers. The SDK adds no
   * retry interceptor; callers own the safety of any retry they install.
   */
  interceptors?: Interceptor[];
  /**
   * Override the transport options forwarded to
   * `createConnectTransport`. Pass `baseUrl` as the constructor argument;
   * this object is spread verbatim over transport defaults, so overriding
   * `interceptors` here also replaces `token` and `args.interceptors`.
   * Use `args.interceptors` for custom headers instead. Other supported
   * transport options can flip `useBinaryFormat`, override fetch, etc.
   */
  transportOptions?: Record<string, unknown>;
}

// Connect-es v2 enum values match the proto numeric IDs verbatim — no
// translation needed beyond the type cast. Per #846 the traversal family
// is a oneof selected by the options object shape; the enums below are
// flat numeric axes.
const REDUCTION_TO_PB: Record<number, PbReduction> = {
  [Reduction.UNSPECIFIED]: PbReduction.UNSPECIFIED,
  [Reduction.MINIMUM_SPANNING_TREE]: PbReduction.MINIMUM_SPANNING_TREE,
  [Reduction.SHORTEST_PATH_TREE]: PbReduction.SHORTEST_PATH_TREE,
};
const OBJECTIVE_TO_PB: Record<number, PbObjective> = {
  [Objective.UNSPECIFIED]: PbObjective.UNSPECIFIED,
  [Objective.MINIMIZE]: PbObjective.MINIMIZE,
  [Objective.MAXIMIZE]: PbObjective.MAXIMIZE,
};
const WEIGHTING_TO_PB: Record<number, PbWeighting> = {
  [Weighting.UNSPECIFIED]: PbWeighting.UNSPECIFIED,
  [Weighting.RAW]: PbWeighting.RAW,
  [Weighting.TFIDF]: PbWeighting.TFIDF,
  [Weighting.BM25]: PbWeighting.BM25,
};

/**
 * Build the client-side bearer interceptor behind `LanternArgs.token`
 * (#850). Exported for the entrypoints; not part of the public API
 * surface beyond them.
 */
export function authTokenInterceptor(token: string): Interceptor {
  return (next) => (req) => {
    req.header.set("Authorization", `Bearer ${token}`);
    return next(req);
  };
}

/** Prepend the token interceptor (when configured) ahead of user interceptors. */
export function withTokenInterceptors(args: LanternArgs): Interceptor[] | undefined {
  if (!args.token) return args.interceptors;
  return [authTokenInterceptor(args.token), ...(args.interceptors ?? [])];
}

function normaliseBaseUrl(caller: string, baseUrl: string): string {
  if (!baseUrl) {
    throw new Error(`${caller}: baseUrl is required`);
  }
  if (!/^https?:\/\//.test(baseUrl)) {
    throw new Error(
      `${caller}: baseUrl must include scheme (http:// or https://); got ${JSON.stringify(baseUrl)}`,
    );
  }
  return baseUrl.replace(/\/$/, "");
}

export { normaliseBaseUrl };

// Connect v2's server-stream iterable has no return() method. Each facade
// therefore owns a signal that can stop the RPC when its iterator ends.
function bindStreamCancellation(caller?: AbortSignal) {
  const controller = new AbortController();
  const relayAbort = () => controller.abort(caller?.reason);
  if (caller?.aborted) relayAbort();
  else caller?.addEventListener("abort", relayAbort, { once: true });
  return {
    signal: controller.signal,
    close() {
      caller?.removeEventListener("abort", relayAbort);
      controller.abort();
    },
  };
}

function ownedRpcStream<T>(
  caller: AbortSignal | undefined,
  read: (signal: AbortSignal) => AsyncGenerator<T, void, void>,
): AsyncIterable<T> {
  let cancellation: ReturnType<typeof bindStreamCancellation> | undefined;
  async function* iterate() {
    const owned = bindStreamCancellation(caller);
    cancellation = owned;
    try {
      yield* read(owned.signal);
    } finally {
      owned.close();
      cancellation = undefined;
    }
  }
  const iterator = iterate();
  const finish = iterator.return.bind(iterator);
  // A generator queues return() behind a pending next(). Abort its RPC
  // before waiting for generator unwind so a stalled read can finish.
  iterator.return = (value) => {
    cancellation?.close();
    return finish(value);
  };
  return iterator;
}

function advancePageCursor(
  current: Uint8Array,
  next: Uint8Array,
): Uint8Array<ArrayBuffer> | undefined {
  if (next.length === 0) return undefined;
  if (next.length === current.length && next.every((value, index) => value === current[index])) {
    throw new LanternError("query page repeated its continuation cursor");
  }
  return new Uint8Array(next);
}

/**
 * Promise-based Lantern client built on Connect v2.
 *
 * Construct with `connect("http://host:6380")` or `connectWeb()`. All methods
 * return Promises; pass `signal` for AbortController-driven
 * cancellation.
 *
 * Batch helpers auto-chunk at `ConnectOptions.batchChunkSize`
 * (default 1000) and throw `BatchError` with a fully observed `written`
 * prefix on partial failure. The SDK does not automatically retry calls.
 */
export class Lantern {
  private readonly client: Client<typeof LanternService>;
  private readonly changeClient: Client<typeof LanternChangeService>;
  private readonly replicationClient: Client<typeof LanternReplicationService>;
  private readonly options: ConnectOptions;
  /**
   * The normalised base URL (`http(s)://host:port`, no trailing slash) the
   * client was built with, or undefined when constructed via
   * {@link Lantern.withTransport} without one. Only `ping()` needs it — it
   * POSTs a Connect+JSON Health/Check to the gRPC-Health-v1 endpoint that
   * rides the same listener, which the typed `client` does not expose.
   */
  private readonly baseUrl?: string;
  /** Lazily-minted per-client nonce seeding automatic contrib IDs (#895). */
  private nonce: Uint8Array | null = null;
  /** Monotonic per-call sequence folded into automatic contrib IDs (#895). */
  private callSeq = 0n;

  private constructor(
    client: Client<typeof LanternService>,
    replicationClient: Client<typeof LanternReplicationService>,
    changeClient: Client<typeof LanternChangeService>,
    options: ConnectOptions,
    baseUrl?: string,
  ) {
    this.client = client;
    this.replicationClient = replicationClient;
    this.changeClient = changeClient;
    this.options = options;
    this.baseUrl = baseUrl;
  }

  /**
   * Construct a Lantern client around any pre-built
   * `@connectrpc/connect` `Transport`. Most callers should use the
   * entrypoint-specific `connect()` (Node) or `connectWeb()`
   * (browser) helpers instead — those are thin wrappers that pick
   * the right transport package for their runtime so the unused one
   * stays out of the bundle.
   *
   * Use `withTransport()` directly when:
   *   - the host already owns the transport (Electron renderer with
   *     a custom fetch pipeline, a worker thread sharing a parent's
   *     transport, …),
   *   - the test injects a mock transport,
   *   - the runtime is unsupported by the bundled transport helpers.
   *
   * This class does not add retries: any retries or interceptors on the
   * supplied transport are the transport owner's responsibility.
   *
   * `baseUrl` is optional and used only by `ping()`, which POSTs a
   * Connect+JSON Health/Check outside the typed transport (the
   * gRPC-Health-v1 surface is not part of `LanternService`). The
   * `connect()` / `connectWeb()` helpers fill it in automatically;
   * a `withTransport` client built without one throws from `ping()`.
   */
  static withTransport(
    transport: Transport,
    options: ConnectOptions = {},
    baseUrl?: string,
  ): Lantern {
    return new Lantern(
      createClient(LanternService, transport),
      createClient(LanternReplicationService, transport),
      createClient(LanternChangeService, transport),
      {
        batchChunkSize: DEFAULT_BATCH_CHUNK_SIZE,
        ...options,
      },
      baseUrl,
    );
  }

  /**
   * Releases the Node http2.Session pool the Connect transport owns.
   * @connectrpc/connect-node v2 does not expose a public close hook;
   * the session pool is torn down by GC and by node's natural
   * shutdown. Kept for API parity with consumers that wrap close()
   * in a `try { ... } finally { client.close(); }` block.
   */
  close(): void {
    // No-op until @connectrpc/connect-node surfaces a public
    // `transport.disconnect()` method. The Node event loop closes
    // h2 sessions on process exit naturally.
  }

  // --- Vertex unary RPCs ---

  async getVertex(key: string, signal?: AbortSignal): Promise<Vertex> {
    return this.invoke(async () => {
      const resp = await this.client.getVertex({ key }, this.callOpts(signal));
      if (!resp.vertex) {
        throw new NotFoundError(`vertex not found: ${key}`);
      }
      return fromVertexJson(toJson(VertexSchema, resp.vertex) as Record<string, unknown>);
    });
  }

  async putVertex(input: VertexInput, signal?: AbortSignal): Promise<PutOutcome> {
    return (await this.putVertices([input], signal))[0]!.outcome;
  }

  /**
   * Conditionally upserts a single vertex, applying the write only when no
   * live vertex already exists at its key (SET NX, #896). Resolves to the
   * server-authoritative outcome; `conditionNotMet` means an existing live
   * vertex left the stored value and expiration untouched. "Live" follows the server's #750
   * visibility rule, so an expired-but-uncollected vertex does not block the
   * write. The server performs the existence check and the store atomically,
   * closing the check-then-act race a getVertex-then-putVertex sequence has.
   */
  async putVertexIfAbsent(input: VertexInput, signal?: AbortSignal): Promise<PutOutcome> {
    return (await this.putVerticesIfAbsent([input], signal))[0]!.outcome;
  }

  /** Thin singular facade over {@link putVerticesWithReceipt}. */
  async putVertexWithReceipt(
    input: VertexInput,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexPutReceiptResult> {
    return (await this.putVerticesWithReceipt([input], context, signal)).results[0]!;
  }

  /** Thin singular facade over {@link putVerticesIfAbsentWithReceipt}. */
  async putVertexIfAbsentWithReceipt(
    input: VertexInput,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexPutReceiptResult> {
    return (await this.putVerticesIfAbsentWithReceipt([input], context, signal)).results[0]!;
  }

  async deleteVertex(key: string, signal?: AbortSignal): Promise<boolean> {
    return this.invoke(async () => {
      const resp = await this.client.deleteVertex({ key }, this.callOpts(signal));
      checkMutationAcceptance(resp);
      return resp.existed;
    });
  }

  /** Thin singular facade over {@link deleteVerticesWithReceipt}. */
  async deleteVertexWithReceipt(
    key: string,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexDeleteReceiptResult> {
    return (await this.deleteVerticesWithReceipt([key], context, signal)).results[0]!;
  }

  async getVertices(
    keys: readonly string[],
    signal?: AbortSignal,
  ): Promise<{ found: Vertex[]; missing: string[] }> {
    if (keys.length === 0) return { found: [], missing: [] };
    const found: Vertex[] = [];
    const missing: string[] = [];
    await this.runBatchRead(keys, async (chunk) => {
      const resp = await this.client.getVertices({ keys: chunk }, this.callOpts(signal));
      for (const v of resp.vertices) {
        found.push(fromVertexJson(toJson(VertexSchema, v) as Record<string, unknown>));
      }
      for (const m of resp.missing) missing.push(m);
    });
    return { found, missing };
  }

  async putVertices(
    inputs: readonly VertexInput[],
    signal?: AbortSignal,
  ): Promise<VertexPutResult[]> {
    if (inputs.length === 0) return [];
    const sampledAtMs = Date.now();
    const prepared = inputs.map((input) => {
      const json = vertexInputToJsonAt(input, sampledAtMs) as Record<string, unknown>;
      const expiration = expirationFromJson(json);
      return {
        input,
        json,
        expiration,
        initiallyLive: expiration === null || expiration.getTime() > sampledAtMs,
      };
    });
    const results: VertexPutResult[] = [];
    await this.runBatchWrite(prepared, async (chunk) => {
      const vertices = chunk.map((value) => fromJson(VertexSchema, value.json as JsonValue));
      const resp = await this.client.putVertices({ vertices }, this.callOpts(signal));
      checkMutationAcceptance(resp);
      if (resp.outcomes.length !== chunk.length) {
        throw new LanternError(
          `server returned ${resp.outcomes.length} Put outcomes for ${chunk.length} vertices`,
        );
      }
      const chunkResults = resp.outcomes.map((outcome, index) => ({
        key: chunk[index]!.input.key,
        outcome: putOutcomeFromWire(outcome),
      }));
      results.push(...chunkResults);
    });
    const observedAt = new Date(Date.now());
    return results.map((result, index) => ({
      ...result,
      outcome: clientBoundedPutOutcome(
        result.outcome,
        prepared[index]!.initiallyLive,
        prepared[index]!.expiration,
        observedAt,
      ),
    }));
  }

  /**
   * Conditionally upserts a batch of vertices, applying each write only when
   * no live vertex already exists at its key (SET NX, #896). Large batches are
   * automatically chunked according to the client's batch-chunk size.
   *
   * Resolves to request-index-aligned results carrying the server-authoritative
   * outcome for every input. "Live" follows the server's #750 visibility rule.
   * Each key's existence check and store happen atomically server-side. On
   * partial failure it throws a `BatchError` whose `written` field records
   * fully observed prior chunks. The failed chunk may already have committed;
   * replay performs a new condition evaluation and cannot recover its
   * original outcomes, so callers should reconcile state before retrying.
   */
  async putVerticesIfAbsent(
    inputs: readonly VertexInput[],
    signal?: AbortSignal,
  ): Promise<VertexPutResult[]> {
    if (inputs.length === 0) return [];
    const sampledAtMs = Date.now();
    const prepared = inputs.map((input) => {
      const json = vertexInputToJsonAt(input, sampledAtMs) as Record<string, unknown>;
      const expiration = expirationFromJson(json);
      return {
        input,
        json,
        expiration,
        initiallyLive: expiration === null || expiration.getTime() > sampledAtMs,
      };
    });
    const results: VertexPutResult[] = [];
    await this.runBatchWrite(prepared, async (chunk) => {
      const vertices = chunk.map((value) => fromJson(VertexSchema, value.json as JsonValue));
      const resp = await this.client.putVertices(
        { vertices, ifAbsent: true },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      if (resp.outcomes.length !== chunk.length) {
        throw new LanternError(
          `server returned ${resp.outcomes.length} Put outcomes for ${chunk.length} vertices`,
        );
      }
      const chunkResults = resp.outcomes.map((outcome, index) => ({
        key: chunk[index]!.input.key,
        outcome: putOutcomeFromWire(outcome),
      }));
      results.push(...chunkResults);
    });
    const observedAt = new Date(Date.now());
    return results.map((result, index) => ({
      ...result,
      outcome: clientBoundedPutOutcome(
        result.outcome,
        prepared[index]!.initiallyLive,
        prepared[index]!.expiration,
        observedAt,
      ),
    }));
  }

  /**
   * Atomically writes one receipt-bearing logical Vertex Put call without
   * chunking. Relative TTLs are resolved from each persisted operation ID's
   * issuance clock, so replaying the same inputs and context reproduces the
   * same absolute expiration after response loss.
   */
  async putVerticesWithReceipt(
    inputs: readonly VertexInput[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexPutReceiptBatchResult> {
    return this.putVerticesWithReceiptMode(inputs, context, false, signal);
  }

  /**
   * Conditional receipt-bearing Vertex Put. Replay with the exact same inputs
   * and context returns the first attempt's original outcomes.
   */
  async putVerticesIfAbsentWithReceipt(
    inputs: readonly VertexInput[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexPutReceiptBatchResult> {
    return this.putVerticesWithReceiptMode(inputs, context, true, signal);
  }

  private async putVerticesWithReceiptMode(
    inputs: readonly VertexInput[],
    context: ReceiptOperationContext,
    ifAbsent: boolean,
    signal?: AbortSignal,
  ): Promise<VertexPutReceiptBatchResult> {
    if (!Array.isArray(inputs) || inputs.length === 0) {
      throw new InvalidArgumentError("receipt Vertex Put requires at least one vertex");
    }
    const normalizedContext = receiptContextForItemCount(context, inputs.length);
    const prepared = prepareReceiptVertexInputs(inputs, normalizedContext);
    const mutation = Object.freeze({
      kind: "putVertex",
      inputs: prepared.snapshots,
      ifAbsent,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalizedContext, "putVertex", signal);
    try {
      const response = await this.client.putVertices(
        {
          vertices: [...prepared.vertices],
          ifAbsent,
          receiptContext: receiptContextToWire(normalizedContext),
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      if (response.outcomes.length !== prepared.vertices.length) {
        throw new LanternError(
          `server returned ${response.outcomes.length} receipt Put outcomes for ${prepared.vertices.length} vertices`,
        );
      }
      const results = Object.freeze(
        response.outcomes.map((outcome, index) =>
          Object.freeze({
            key: prepared.snapshots[index]!.key,
            operationId: normalizedContext.operationIds[index]!,
            outcome: putOutcomeFromWire(outcome),
          }),
        ),
      );
      return Object.freeze({ context: normalizedContext, results });
    } catch (error) {
      throw await this.receiptMutationError(normalizedContext, mutation, error, signal);
    }
  }

  async deleteVertices(keys: readonly string[], signal?: AbortSignal): Promise<number> {
    if (keys.length === 0) return 0;
    let total = 0;
    await this.runBatchWrite(keys, async (chunk) => {
      const resp = await this.client.deleteVertices({ keys: chunk }, this.callOpts(signal));
      checkMutationAcceptance(resp);
      total += resp.deleted;
    });
    return total;
  }

  /**
   * Atomically deletes one receipt-bearing logical Vertex Delete call without
   * chunking and preserves the exact request-index-aligned `existed` results.
   */
  async deleteVerticesWithReceipt(
    keys: readonly string[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<VertexDeleteReceiptBatchResult> {
    const normalizedKeys = normalizeReceiptVertexKeys(keys);
    const normalizedContext = receiptContextForItemCount(context, normalizedKeys.length);
    const mutation = Object.freeze({
      kind: "deleteVertex",
      keys: normalizedKeys,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalizedContext, "deleteVertex", signal);
    try {
      const response = await this.client.deleteVertices(
        {
          keys: [...normalizedKeys],
          receiptContext: receiptContextToWire(normalizedContext),
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      if (response.existed.length !== normalizedKeys.length) {
        throw new LanternError(
          `server returned ${response.existed.length} receipt Delete results for ${normalizedKeys.length} vertices`,
        );
      }
      const deleted = response.existed.filter(Boolean).length;
      if (response.deleted !== deleted) {
        throw new LanternError(
          `server returned receipt Vertex Delete count ${response.deleted}; want ${deleted}`,
        );
      }
      const results = Object.freeze(
        normalizedKeys.map((key, index) =>
          Object.freeze({
            key,
            operationId: normalizedContext.operationIds[index]!,
            existed: response.existed[index]!,
          }),
        ),
      );
      return Object.freeze({ context: normalizedContext, deleted, results });
    } catch (error) {
      throw await this.receiptMutationError(normalizedContext, mutation, error, signal);
    }
  }

  async scanVertices(
    prefix: string,
    opts: ScanOptions = {},
    signal?: AbortSignal,
  ): Promise<{ vertices: Vertex[]; nextCursor: Uint8Array }> {
    return this.invoke(async () => {
      const resp = await this.client.scanVertices(
        {
          prefix,
          limit: opts.limit ?? 0,
          cursor: opts.cursor ?? new Uint8Array(),
          order: toPbScanOrder(opts.order),
        },
        this.callOpts(signal),
      );
      return {
        vertices: resp.vertices.map((v) =>
          fromVertexJson(toJson(VertexSchema, v) as Record<string, unknown>),
        ),
        nextCursor: resp.nextCursor,
      };
    });
  }

  /**
   * Async-iterable form of {@link scanVertices} that pages through the whole
   * prefix range. `batchSize` is the per-call limit (0 = server default). Pass
   * `order` ("asc" default, "desc" for high-to-low) to iterate the range in
   * either direction (#898).
   */
  async *scanVerticesAll(
    prefix: string,
    batchSize?: number,
    signal?: AbortSignal,
    order?: "asc" | "desc",
  ): AsyncIterable<Vertex[]> {
    let cursor: Uint8Array = new Uint8Array();
    while (true) {
      if (signal?.aborted) throw new LanternError("scanVerticesAll aborted");
      const page = await this.scanVertices(
        prefix,
        { limit: batchSize ?? 0, cursor, order },
        signal,
      );
      const next = advancePageCursor(cursor, page.nextCursor);
      yield page.vertices;
      if (next === undefined) return;
      cursor = next;
    }
  }

  /**
   * Lists vertex KEYS under a prefix — the keys-only, wire-efficient
   * counterpart to `scanVertices` (no vertex values are transferred),
   * backing the Redis-familiar `keys` CLI verb.
   *
   * Unlike `scanVertices`, a non-empty `prefix` is REQUIRED: the server
   * rejects an empty prefix with `invalid_argument`. The returned cursor
   * is its own opaque kind and is NOT interchangeable with
   * `scanVertices` / `scanEdges` cursors.
   */
  async scanVertexKeys(
    prefix: string,
    opts: ScanOptions = {},
    signal?: AbortSignal,
  ): Promise<{ keys: string[]; nextCursor: Uint8Array }> {
    return this.invoke(async () => {
      const resp = await this.client.scanVertexKeys(
        {
          prefix,
          limit: opts.limit ?? 0,
          cursor: opts.cursor ?? new Uint8Array(),
          order: toPbScanOrder(opts.order),
        },
        this.callOpts(signal),
      );
      return { keys: resp.keys, nextCursor: resp.nextCursor };
    });
  }

  /**
   * Async-iterable form of {@link scanVertexKeys} that pages through the
   * whole prefix range. `batchSize` is the per-call limit (0 = server
   * default). A non-empty `prefix` is REQUIRED. Pass `order` ("asc" default,
   * "desc" for high-to-low) to iterate the range in either direction (#898).
   */
  async *scanVertexKeysAll(
    prefix: string,
    batchSize?: number,
    signal?: AbortSignal,
    order?: "asc" | "desc",
  ): AsyncIterable<string[]> {
    let cursor: Uint8Array = new Uint8Array();
    while (true) {
      if (signal?.aborted) throw new LanternError("scanVertexKeysAll aborted");
      const page = await this.scanVertexKeys(
        prefix,
        { limit: batchSize ?? 0, cursor, order },
        signal,
      );
      const next = advancePageCursor(cursor, page.nextCursor);
      yield page.keys;
      if (next === undefined) return;
      cursor = next;
    }
  }

  /**
   * Content-addressed vertex search. Runs a relevance-ranked full-text
   * query over vertex *content* (key + value) via the server-side
   * index, returning ranked `{ key, score }` hits in stable `(score DESC,
   * raw key ASC)` order — the seed candidates a caller picks before an
   * `illuminate` traversal, where `score` doubles as the seed's initial
   * weight.
   *
   * Unlike `scanVertices` (a lexicographic key-prefix walk), this
   * matches the *value*. `opts.limit` caps the ranked hits (0 = server
   * default; the server also enforces a hard maximum); `opts.prefix`
   * composes content relevance with a key-prefix namespace scope.
   *
   * The default `key-score` projection carries only key + score. Select
   * `full-vertex` to include the immutable value/TTL snapshot chosen under
   * the same server barrier as ranking, avoiding a racy follow-up read.
   *
   * An empty or unanalysable query yields `[]` (not an error). When the
   * server-side index is disabled (`LANTERN_SEARCH_ENABLED=false`) the
   * call rejects with `FailedPreconditionError`, so callers can render a
   * calm "search not enabled" state rather than treating it as a hard
   * failure.
   */
  async searchVertices(
    query: string,
    opts: SearchOptions = {},
    signal?: AbortSignal,
  ): Promise<SearchHit[]> {
    const page = await this.searchVerticesPage(query, opts, signal);
    return page.hits;
  }

  /** Returns one bounded endpoint-sticky search snapshot page. */
  async searchVerticesPage(
    query: string,
    opts: SearchOptions = {},
    signal?: AbortSignal,
  ): Promise<SearchPage> {
    return this.invoke(async () => {
      validateSearchOptions(opts);
      const resp = await this.client.searchVertices(
        {
          query,
          limit: opts.limit ?? 0,
          prefix: opts.prefix ?? "",
          options: buildSearchOptions(opts),
          cursor: opts.cursor ?? new Uint8Array(),
          projection: toPbSearchProjection(opts.projection),
        },
        this.callOpts(signal),
      );
      return {
        hits: resp.hits.map((h) => {
          const hit: SearchHit = { key: h.key, score: h.score };
          if (h.vertex) {
            (hit as { vertex?: Vertex }).vertex = fromVertexJson(
              toJson(VertexSchema, h.vertex) as Record<string, unknown>,
            );
          }
          const projectionStatus = fromPbSearchProjectionStatus(h.projectionStatus);
          if (projectionStatus) {
            (hit as { projectionStatus?: SearchHit["projectionStatus"] }).projectionStatus =
              projectionStatus;
          }
          return hit;
        }),
        nextCursor: new Uint8Array(resp.nextCursor),
        effectiveLimit: resp.effectiveLimit,
        truncated: resp.truncated,
        continuationLimited: resp.continuationLimited,
      };
    });
  }

  /**
   * Lazily yields every hit retained by one bounded search session. It never
   * accumulates an unbounded array; a bounded-tail response throws
   * SearchContinuationLimitedError after the final retained hit.
   */
  async *searchVerticesIter(
    query: string,
    opts: SearchOptions = {},
    signal?: AbortSignal,
  ): AsyncGenerator<SearchHit, void, void> {
    const queryOptions = { ...opts };
    let cursor = new Uint8Array(opts.cursor ?? []);
    let continuationLimited = false;
    while (true) {
      const page = await this.searchVerticesPage(query, { ...queryOptions, cursor }, signal);
      const next = advancePageCursor(cursor, page.nextCursor);
      continuationLimited ||= page.continuationLimited;
      for (const hit of page.hits) yield hit;
      if (next === undefined) {
        if (continuationLimited) throw new SearchContinuationLimitedError();
        return;
      }
      cursor = next;
    }
  }

  /**
   * Opens a search-as-you-type driver over {@link searchVertices}: push a
   * query with `search` on each keystroke, then receive ranked results via
   * `subscribe` or by `for await`-ing the returned driver. It debounces rapid
   * input, aborts the previous in-flight RPC when a newer query arrives, and
   * drops a late reply from a superseded query, so a consumer only ever
   * observes the latest query's result. Pure client-side orchestration over
   * the existing RPC — no extra wire surface.
   *
   * Errors (including a `FailedPreconditionError` when the server-side index
   * is disabled) arrive as `SearchUpdate.error` rather than rejecting. Call
   * `close()` when done to stop the driver and abort any in-flight call.
   */
  incrementalSearch(opts: IncrementalSearchOptions = {}): IncrementalSearch {
    return createIncrementalSearch(
      (query, searchOpts, signal) => this.searchVertices(query, searchOpts, signal),
      opts,
    );
  }

  async countVerticesByPrefix(prefix: string, signal?: AbortSignal): Promise<bigint> {
    return this.invoke(async () => {
      const resp = await this.client.countVerticesByPrefix({ prefix }, this.callOpts(signal));
      return resp.count;
    });
  }

  async deleteVerticesByPrefix(
    prefix: string,
    opts: DeleteByPrefixOptions = {},
    signal?: AbortSignal,
  ): Promise<bigint> {
    return this.invoke(async () => {
      const resp = await this.client.deleteVerticesByPrefix(
        {
          prefix,
          limit: opts.limit ?? 0,
          dryRun: opts.dryRun ?? false,
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      return resp.deleted;
    });
  }

  // --- Edge unary RPCs ---

  async getEdge(tail: string, head: string, signal?: AbortSignal): Promise<Edge> {
    return this.invoke(async () => {
      const resp = await this.client.getEdge({ tail, head }, this.callOpts(signal));
      if (!resp.edge) {
        throw new NotFoundError(`edge not found: ${tail} -> ${head}`);
      }
      return fromEdgeJson(toJson(EdgeSchema, resp.edge) as Record<string, unknown>);
    });
  }

  async addEdge(input: EdgeInput, signal?: AbortSignal): Promise<number> {
    const edge = fromJson(EdgeSchema, toEdgeJson(input) as JsonValue);
    const contribId = this.singleContribId(input);
    return this.invoke(async () => {
      const resp = await this.client.addEdge(
        contribId ? { edge, contribId } : { edge },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      return resp.effectiveWeight;
    });
  }

  /** Thin singular facade over {@link addEdgesWithReceipt}. */
  async addEdgeWithReceipt(
    input: EdgeAddReceiptInput,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeAddReceiptResult> {
    return (await this.addEdgesWithReceipt([input], context, signal)).results[0]!;
  }

  async putEdge(input: EdgeInput, signal?: AbortSignal): Promise<PutOutcome> {
    return (await this.putEdges([input], signal))[0]!.outcome;
  }

  async deleteEdge(tail: string, head: string, signal?: AbortSignal): Promise<boolean> {
    return this.invoke(async () => {
      const resp = await this.client.deleteEdge({ tail, head }, this.callOpts(signal));
      checkMutationAcceptance(resp);
      return resp.existed;
    });
  }

  /**
   * Receipt-bearing singular Edge Delete. The caller must mint and persist a
   * one-item context before the first send. This is a thin facade over
   * {@link deleteEdgesWithReceipt}; the plural RPC is the canonical path.
   */
  async deleteEdgeWithReceipt(
    tail: string,
    head: string,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeDeleteReceiptResult> {
    const response = await this.deleteEdgesWithReceipt([{ tail, head }], context, signal);
    return response.results[0]!;
  }

  async getEdges(
    refs: readonly { tail: string; head: string }[],
    signal?: AbortSignal,
  ): Promise<{ found: Edge[]; missing: { tail: string; head: string }[] }> {
    if (refs.length === 0) return { found: [], missing: [] };
    const found: Edge[] = [];
    const missing: { tail: string; head: string }[] = [];
    await this.runBatchRead(refs, async (chunk) => {
      const resp = await this.client.getEdges(
        { edges: chunk.map((r) => ({ tail: r.tail, head: r.head })) },
        this.callOpts(signal),
      );
      for (const e of resp.edges) {
        found.push(fromEdgeJson(toJson(EdgeSchema, e) as Record<string, unknown>));
      }
      for (const m of resp.missing) {
        missing.push({ tail: m.tail, head: m.head });
      }
    });
    return { found, missing };
  }

  async addEdges(inputs: readonly EdgeInput[], signal?: AbortSignal): Promise<number[]> {
    if (inputs.length === 0) return [];
    const sampledAtMs = Date.now();
    const prepared = inputs.map((edge) => ({
      tail: edge.tail,
      head: edge.head,
      weight: edge.weight,
      ttlSeconds: edge.ttlSeconds,
      expiration:
        edge.expiration instanceof Date ? new Date(edge.expiration.getTime()) : edge.expiration,
      contribId: edge.contribId === undefined ? undefined : new Uint8Array(edge.contribId),
    }));
    const effective: number[] = [];
    await this.runBatchWrite(prepared, async (chunk) => {
      const edges = chunk.map((edge) =>
        fromJson(EdgeSchema, edgeInputToJsonAt(edge, sampledAtMs) as JsonValue),
      );
      const contribIds = this.chunkContribIds(chunk);
      const resp = await this.client.addEdges(
        contribIds ? { edges, contribIds } : { edges },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      for (const w of resp.effectiveWeights) {
        effective.push(w);
      }
    });
    return effective;
  }

  /**
   * Atomically applies one receipt-bearing logical Edge Add call without
   * chunking. Every item must carry an explicit nonzero 24-byte contrib ID;
   * the SDK never synthesizes contribution identity for receipt mode.
   */
  async addEdgesWithReceipt(
    inputs: readonly EdgeAddReceiptInput[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeAddReceiptBatchResult> {
    if (!Array.isArray(inputs) || inputs.length === 0) {
      throw new InvalidArgumentError("receipt Edge Add requires at least one edge");
    }
    const normalizedContext = receiptContextForItemCount(context, inputs.length);
    const prepared = prepareReceiptEdgeAddInputs(inputs, normalizedContext);
    const mutation = Object.freeze({
      kind: "addEdge",
      inputs: prepared.snapshots,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalizedContext, "addEdge", signal);

    try {
      const response = await this.client.addEdges(
        {
          edges: [...prepared.edges],
          contribIds: prepared.contribIds.map((contribId) => new Uint8Array(contribId)),
          receiptContext: receiptContextToWire(normalizedContext),
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      if (response.written !== prepared.edges.length) {
        throw new LanternError(
          `server returned written=${response.written} for ${prepared.edges.length} receipt Edge Add items`,
        );
      }
      if (response.effectiveWeights.length !== prepared.edges.length) {
        throw new LanternError(
          `server returned ${response.effectiveWeights.length} receipt Edge Add outcomes for ${prepared.edges.length} items`,
        );
      }
      if (response.effectiveWeights.some((weight) => typeof weight !== "number")) {
        throw new LanternError("server returned a non-numeric receipt Edge Add outcome");
      }
      const results = Object.freeze(
        prepared.snapshots.map((input, index) =>
          Object.freeze({
            tail: input.tail,
            head: input.head,
            operationId: normalizedContext.operationIds[index]!,
            contribId: new Uint8Array(input.contribId),
            effectiveWeight: response.effectiveWeights[index]!,
          }),
        ),
      );
      return Object.freeze({
        context: normalizedContext,
        written: response.written,
        results,
      });
    } catch (error) {
      throw await this.receiptMutationError(normalizedContext, mutation, error, signal);
    }
  }

  /**
   * Accumulates a single edge whose contributed live weight follows the
   * geometric decay staircase described by `opts`, using `Date.now()` as the
   * t=0 reference (#953, parity with the Go SDK's `AddDecayingEdge`). It
   * expands `opts` (see {@link decayContributions}) into up to `opts.steps`
   * additive contributions and applies them in one `addEdges` batch, so it
   * inherits that path's automatic chunking, contrib-id dedup (when
   * `idempotentAdds` is on), and post-accumulation effective-weight
   * reporting.
   *
   * Returns the edge's effective (live-sum) weight immediately after the add
   * — any preexisting live weight on `(tail, head)` plus `opts.initialWeight`.
   *
   * The whole curve is a single `addEdges` request (steps <=
   * MAX_DECAY_STEPS is far below the batch chunk size), so the server
   * validates every contribution's expiration before applying any: a horizon
   * longer than the server's `LANTERN_TOMBSTONE_TTL` rejects the entire add
   * rather than writing a truncated staircase. A later `putEdge` or
   * `deleteEdge` on the same endpoints replaces or removes every
   * contribution, discarding whatever remains of the schedule.
   *
   * @throws {InvalidArgumentError} synchronously (as a rejected promise) when
   * `opts` is ill-formed or its curve underflows float32 to zero.
   */
  async addDecayingEdge(
    tail: string,
    head: string,
    opts: DecayOptions,
    signal?: AbortSignal,
  ): Promise<number> {
    const inputs = decayContributions(tail, head, opts, Date.now());
    const effective = await this.addEdges(inputs, signal);
    // The contributions share (tail, head) and are applied in order, so the
    // last entry's effective weight is the full post-add live sum.
    return effective[effective.length - 1] ?? 0;
  }

  /** Creates connections between existing endpoints, without automatic retry. */
  async createEdges(
    inputs: readonly EdgeInput[],
    signal?: AbortSignal,
  ): Promise<CreateEdgeOutcome[]> {
    inputs.forEach(validateCreateEdgeInput);
    const sampledAt = Date.now();
    const prepared = inputs.map((input) =>
      fromJson(EdgeSchema, edgeInputToJsonAt(input, sampledAt) as JsonValue),
    );
    const outcomes: CreateEdgeOutcome[] = [];
    await this.runBatchWrite(prepared, async (chunk) => {
      const response = await this.client.createEdges({ edges: chunk }, this.callOpts(signal));
      checkMutationAcceptance(response);
      if (response.outcomes.length !== chunk.length)
        throw new LanternError("server returned misaligned Create outcomes");
      const decoded = response.outcomes.map(createEdgeOutcomeFromWire);
      outcomes.push(...decoded);
    });
    return outcomes;
  }

  async createEdge(input: EdgeInput, signal?: AbortSignal): Promise<CreateEdgeOutcome> {
    return (await this.createEdges([input], signal))[0]!;
  }

  /** One atomic receipt-bearing call; relative TTLs are anchored to operation IDs. */
  async createEdgesWithReceipt(
    inputs: readonly EdgeInput[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<readonly CreateEdgeOutcome[]> {
    if (!Array.isArray(inputs) || inputs.length === 0 || inputs.length > 10000)
      throw new InvalidArgumentError("receipt Create requires 1..10000 Edges");
    inputs.forEach(validateCreateEdgeInput);
    const normalized = receiptContextForItemCount(context, inputs.length);
    const snapshots = Object.freeze(
      inputs.map((input) =>
        Object.freeze({
          ...input,
          ...(input.expiration ? { expiration: new Date(input.expiration.getTime()) } : {}),
        }),
      ),
    );
    const edges = snapshots.map((input, index) => {
      const issuedAt = operationIDIssuedAtUnixMs(normalized.operationIds[index]!);
      if (issuedAt > MAX_JAVASCRIPT_DATE_MS)
        throw new InvalidArgumentError("operation issuance exceeds JavaScript Date range");
      return fromJson(EdgeSchema, edgeInputToJsonAt(input, Number(issuedAt)) as JsonValue);
    });
    const mutation = Object.freeze({
      kind: "createEdge",
      inputs: snapshots,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalized, "createEdge", signal);
    try {
      const response = await this.client.createEdges(
        { edges, receiptContext: receiptContextToWire(normalized) },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      if (response.outcomes.length !== edges.length)
        throw new LanternError("server returned misaligned receipt Create outcomes");
      return Object.freeze(response.outcomes.map(createEdgeOutcomeFromWire));
    } catch (error) {
      throw await this.receiptMutationError(normalized, mutation, error, signal);
    }
  }

  async createEdgeWithReceipt(
    input: EdgeInput,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<CreateEdgeOutcome> {
    return (await this.createEdgesWithReceipt([input], context, signal))[0]!;
  }

  async putEdges(inputs: readonly EdgeInput[], signal?: AbortSignal): Promise<EdgePutResult[]> {
    if (inputs.length === 0) return [];
    const sampledAtMs = Date.now();
    const prepared = inputs.map((input) => {
      const json = edgeInputToJsonAt(input, sampledAtMs) as Record<string, unknown>;
      const expiration = expirationFromJson(json);
      return {
        input,
        json,
        expiration,
        initiallyLive: expiration === null || expiration.getTime() > sampledAtMs,
      };
    });
    const results: EdgePutResult[] = [];
    await this.runBatchWrite(prepared, async (chunk) => {
      const edges = chunk.map((value) => fromJson(EdgeSchema, value.json as JsonValue));
      const resp = await this.client.putEdges({ edges }, this.callOpts(signal));
      checkMutationAcceptance(resp);
      if (resp.outcomes.length !== chunk.length) {
        throw new LanternError(
          `server returned ${resp.outcomes.length} Put outcomes for ${chunk.length} edges`,
        );
      }
      const chunkResults = resp.outcomes.map((outcome, index) => ({
        tail: chunk[index]!.input.tail,
        head: chunk[index]!.input.head,
        outcome: putOutcomeFromWire(outcome),
      }));
      results.push(...chunkResults);
    });
    const observedAt = new Date(Date.now());
    return results.map((result, index) => ({
      ...result,
      outcome: clientBoundedPutOutcome(
        result.outcome,
        prepared[index]!.initiallyLive,
        prepared[index]!.expiration,
        observedAt,
      ),
    }));
  }

  async deleteEdges(
    refs: readonly { tail: string; head: string }[],
    signal?: AbortSignal,
  ): Promise<number> {
    if (refs.length === 0) return 0;
    let total = 0;
    await this.runBatchWrite(refs, async (chunk) => {
      const resp = await this.client.deleteEdges(
        { edges: chunk.map((r) => ({ tail: r.tail, head: r.head })) },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      total += resp.deleted;
    });
    return total;
  }

  /**
   * Delete an index-aligned Edge batch with durable original-result receipts.
   *
   * The context is explicit so callers can persist it before the first send
   * and reuse exactly the same bytes after response loss. Every attempt first
   * verifies the current deployment epoch, policy, NodeID, and generation.
   * Changed or unavailable continuity throws {@link ReceiptReconciliationError}
   * without sending the mutation.
   */
  async deleteEdgesWithReceipt(
    refs: readonly { tail: string; head: string }[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeDeleteReceiptBatchResult> {
    const edges = normalizeReceiptEdgeRefs(refs);
    const normalizedContext = receiptContextForItemCount(context, edges.length);
    const mutation = Object.freeze({
      kind: "deleteEdge",
      edges,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalizedContext, "deleteEdge", signal);
    const receiptContext = receiptContextToWire(normalizedContext);

    try {
      const response = await this.client.deleteEdges(
        {
          edges: edges.map((edge) => ({ tail: edge.tail, head: edge.head })),
          receiptContext,
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      if (response.existed.length !== edges.length) {
        throw new LanternError(
          `server returned ${response.existed.length} Edge Delete outcomes for ${edges.length} items`,
        );
      }
      const deleted = response.existed.filter(Boolean).length;
      if (response.deleted !== deleted) {
        throw new LanternError(
          `server returned deleted=${response.deleted} for ${deleted} true Edge Delete outcomes`,
        );
      }
      return Object.freeze({
        context: normalizedContext,
        deleted,
        results: Object.freeze(
          edges.map((edge, index) =>
            Object.freeze({
              tail: edge.tail,
              head: edge.head,
              operationId: normalizedContext.operationIds[index]!,
              existed: response.existed[index]!,
            }),
          ),
        ),
      });
    } catch (error) {
      throw await this.receiptMutationError(normalizedContext, mutation, error, signal);
    }
  }

  /**
   * Remove exactly one Add row, leaving other contributions and any Put
   * base intact. A missing or previously removed row returns false.
   */
  async deleteEdgeContribution(
    tail: string,
    head: string,
    contribId: Uint8Array,
    signal?: AbortSignal,
  ): Promise<boolean> {
    const result = await this.deleteEdgeContributions([{ tail, head, contribId }], signal);
    return result.existed[0]!;
  }

  /**
   * Delete Add rows by directed edge and nonzero, 24-byte ContribID.
   * Duplicate triples are observed in order (true, then false). Large
   * batches auto-chunk; a failed chunk is not safe to retry blindly after
   * response loss. `BatchError.written` counts fully observed prior chunks.
   */
  async deleteEdgeContributions(
    refs: readonly EdgeContributionRef[],
    signal?: AbortSignal,
  ): Promise<EdgeContributionDeleteBatchResult> {
    const contributions = normalizeEdgeContributionRefs(refs);
    const existed: boolean[] = [];
    let deleted = 0;
    await this.runBatchWrite(contributions, async (chunk) => {
      const response = await this.client.deleteEdgeContributions(
        {
          contributions: chunk.map((ref) => ({
            tail: ref.tail,
            head: ref.head,
            contribId: new Uint8Array(ref.contribId),
          })),
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      const result = checkedContributionDeleteResult(response, chunk.length);
      deleted += result.deleted;
      existed.push(...result.existed);
    });
    return Object.freeze({ deleted, existed: Object.freeze(existed) });
  }

  /**
   * Delete one unchunked logical batch with durable original-result proof.
   * Persist the context and IDs before the first send; after response loss,
   * replay only against the same certified endpoint and generation. The
   * receipt operation IDs (49 bytes) are not contribution IDs (24 bytes).
   */
  async deleteEdgeContributionsWithReceipt(
    refs: readonly EdgeContributionRef[],
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeContributionDeleteReceiptBatchResult> {
    const contributions = normalizeEdgeContributionRefs(refs, true);
    const normalizedContext = receiptContextForItemCount(context, contributions.length);
    const mutation = Object.freeze({
      kind: "deleteEdgeContribution",
      contributions,
    }) satisfies ReceiptMutationIntent;
    await this.requireReceiptContinuity(normalizedContext, "deleteEdgeContribution", signal);

    try {
      const response = await this.client.deleteEdgeContributions(
        {
          contributions: contributions.map((ref) => ({
            tail: ref.tail,
            head: ref.head,
            contribId: new Uint8Array(ref.contribId),
          })),
          receiptContext: receiptContextToWire(normalizedContext),
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(response);
      const result = checkedContributionDeleteResult(response, contributions.length);
      return Object.freeze({
        context: normalizedContext,
        deleted: result.deleted,
        results: Object.freeze(
          contributions.map((ref, index) =>
            Object.freeze({
              tail: ref.tail,
              head: ref.head,
              contribId: new Uint8Array(ref.contribId),
              operationId: normalizedContext.operationIds[index]!,
              existed: result.existed[index]!,
            }),
          ),
        ),
      });
    } catch (error) {
      throw await this.receiptMutationError(normalizedContext, mutation, error, signal);
    }
  }

  /** Singular receipt facade over one contribution Delete batch. */
  async deleteEdgeContributionWithReceipt(
    tail: string,
    head: string,
    contribId: Uint8Array,
    context: ReceiptOperationContext,
    signal?: AbortSignal,
  ): Promise<EdgeContributionDeleteReceiptResult> {
    const response = await this.deleteEdgeContributionsWithReceipt(
      [{ tail, head, contribId }],
      context,
      signal,
    );
    return response.results[0]!;
  }

  async scanEdges(
    opts: EdgeScanOptions = {},
    signal?: AbortSignal,
  ): Promise<{ edges: Edge[]; nextCursor: Uint8Array }> {
    return this.invoke(async () => {
      const resp = await this.client.scanEdges(
        {
          tailPrefix: opts.tailPrefix ?? "",
          headPrefix: opts.headPrefix ?? "",
          limit: opts.limit ?? 0,
          cursor: opts.cursor ?? new Uint8Array(),
        },
        this.callOpts(signal),
      );
      return {
        edges: resp.edges.map((e) =>
          fromEdgeJson(toJson(EdgeSchema, e) as Record<string, unknown>),
        ),
        nextCursor: resp.nextCursor,
      };
    });
  }

  async *scanEdgesAll(
    opts: EdgeScanOptions = {},
    batchSize?: number,
    signal?: AbortSignal,
  ): AsyncIterable<Edge[]> {
    const scanOptions = { ...opts, limit: batchSize ?? opts.limit ?? 0 };
    let cursor = new Uint8Array(opts.cursor ?? []);
    while (true) {
      if (signal?.aborted) throw new LanternError("scanEdgesAll aborted");
      const page = await this.scanEdges({ ...scanOptions, cursor }, signal);
      const next = advancePageCursor(cursor, page.nextCursor);
      yield page.edges;
      if (next === undefined) return;
      cursor = next;
    }
  }

  /**
   * Bulk-deletes edges whose tail and/or head key carries the given prefix,
   * the edge-shaped sibling of {@link deleteVerticesByPrefix}. At least one of
   * `tailPrefix` / `headPrefix` must be non-empty; a both-empty request is
   * rejected with `InvalidArgumentError` to prevent a whole-graph edge wipe.
   * An empty prefix on one axis matches any key on that axis, so the deleted
   * set is the intersection of the two prefix filters. `limit` caps how many
   * matching edges are removed in one call (0 = server default); loop until the
   * returned count is below `limit` to drain a large namespace. Pass
   * `dryRun: true` to learn the count that *would* be deleted without mutating.
   * Returns the number of edges deleted (or that would be deleted under
   * `dryRun`).
   */
  async deleteEdgesByPrefix(
    opts: DeleteEdgesByPrefixOptions = {},
    signal?: AbortSignal,
  ): Promise<bigint> {
    return this.invoke(async () => {
      const resp = await this.client.deleteEdgesByPrefix(
        {
          tailPrefix: opts.tailPrefix ?? "",
          headPrefix: opts.headPrefix ?? "",
          limit: opts.limit ?? 0,
          dryRun: opts.dryRun ?? false,
        },
        this.callOpts(signal),
      );
      checkMutationAcceptance(resp);
      return resp.deleted;
    });
  }

  async illuminate(seed: string, opts: IlluminateOptions, signal?: AbortSignal): Promise<Graph>;
  async illuminate(seed: string, opts?: IlluminateOptions, signal?: AbortSignal): Promise<Graph> {
    if (!seed) throw new InvalidArgumentError("illuminate: seed is required");
    if (!opts) {
      throw new InvalidArgumentError("illuminate: traversal family is required");
    }
    const families = [opts.bfs, opts.ppr, opts.community].filter((f) => f !== undefined).length;
    if (families !== 1) {
      throw new InvalidArgumentError(
        "illuminate: exactly one of bfs, ppr and community is required (the traversal family is a wire oneof)",
      );
    }
    if (
      opts.bfs &&
      (!Number.isSafeInteger(opts.bfs.step) ||
        !Number.isSafeInteger(opts.bfs.fanOut) ||
        opts.bfs.step <= 0 ||
        opts.bfs.fanOut <= 0)
    ) {
      throw new InvalidArgumentError(
        "illuminate: bfs step and fanOut must both be positive integers",
      );
    }
    return this.invoke(async () => {
      const params = opts.community
        ? ({
            case: "community" as const,
            value: {
              maxSize: opts.community.maxSize ?? 0,
              restartProb: opts.community.restartProb ?? 0,
              epsilon: opts.community.epsilon ?? 0,
              reduction:
                REDUCTION_TO_PB[opts.community.reduction ?? Reduction.UNSPECIFIED] ??
                PbReduction.UNSPECIFIED,
              objective:
                OBJECTIVE_TO_PB[opts.community.objective ?? Objective.UNSPECIFIED] ??
                PbObjective.UNSPECIFIED,
            },
          } as const)
        : opts.ppr
          ? ({
              case: "ppr" as const,
              value: {
                topN: opts.ppr.topN ?? 0,
                restartProb: opts.ppr.restartProb ?? 0,
                epsilon: opts.ppr.epsilon ?? 0,
              },
            } as const)
          : opts.bfs
            ? ({
                case: "bfs" as const,
                value: {
                  step: opts.bfs.step,
                  fanOut: opts.bfs.fanOut,
                  objective:
                    OBJECTIVE_TO_PB[opts.bfs.objective ?? Objective.UNSPECIFIED] ??
                    PbObjective.UNSPECIFIED,
                  reduction:
                    REDUCTION_TO_PB[opts.bfs.reduction ?? Reduction.UNSPECIFIED] ??
                    PbReduction.UNSPECIFIED,
                },
              } as const)
            : undefined;
      const resp = await this.client.illuminate(
        {
          seed,
          weighting:
            WEIGHTING_TO_PB[opts.weighting ?? Weighting.UNSPECIFIED] ?? PbWeighting.UNSPECIFIED,
          vertexPrefix: opts.vertexPrefix ?? "",
          ...(params ? { params } : {}),
        },
        this.callOpts(signal),
      );
      const vertices = new Map<string, Vertex>();
      for (const v of resp.graph?.vertices ?? []) {
        const flat = toJson(VertexSchema, v) as Record<string, unknown>;
        vertices.set(String(flat.key ?? ""), fromVertexJson(flat));
      }
      const edges = new Map<string, Map<string, number>>();
      for (const e of resp.graph?.edges ?? []) {
        const flat = toJson(EdgeSchema, e) as Record<string, unknown>;
        const tail = String(flat.tail ?? "");
        const head = String(flat.head ?? "");
        const weight = Number(flat.weight ?? 0);
        if (!edges.has(tail)) edges.set(tail, new Map());
        edges.get(tail)!.set(head, weight);
      }
      return { vertices, edges };
    });
  }

  // --- Observability RPCs ---

  /**
   * Returns the server's identity, build info, runtime configuration
   * and live cache counts. Used by admin's Ops view; the returned
   * shape is the raw `GetServerStatusResponse` protobuf-es message
   * (timestamps as `Timestamp`, durations as `Duration`, counts as
   * `bigint`). Callers that want JSON-flat values can pass the result
   * through `toJson(GetServerStatusResponseSchema, ...)`.
   */
  async getServerStatus(signal?: AbortSignal): Promise<GetServerStatusResponse> {
    return this.invoke(() => this.client.getServerStatus({}, this.callOpts(signal)));
  }

  /**
   * Returns a per-peer snapshot of the local replication pump state.
   * On single-node deployments returns `{ enabled: false, peers: [] }`.
   * The returned shape is the raw `GetReplicationStatusResponse`
   * protobuf-es message; admin renders it via its own selector layer.
   */
  async getReplicationStatus(signal?: AbortSignal): Promise<GetReplicationStatusResponse> {
    return this.invoke(() => this.client.getReplicationStatus({}, this.callOpts(signal)));
  }

  /**
   * Discover whether the current authenticated endpoint can accept
   * receipt-bearing mutations and, when enabled, its exact continuity marker.
   */
  async getReceiptCapability(signal?: AbortSignal): Promise<ReceiptCapability> {
    return this.invoke(async () => {
      const response = await this.client.getReceiptCapability({}, this.callOpts(signal));
      return receiptCapabilityFromWire(response);
    });
  }

  /**
   * Read original receipt results without executing or retrying a mutation.
   * Results are request-index-aligned, including duplicate operation IDs.
   */
  async getReceiptStatuses(
    operationIds: readonly OperationID[],
    signal?: AbortSignal,
  ): Promise<readonly ReceiptStatus[]> {
    if (!Array.isArray(operationIds) || operationIds.length === 0) {
      throw new InvalidArgumentError("receipt status requires at least one operationId");
    }
    if (operationIds.length > RECEIPT_STATUS_MAX_ITEMS) {
      throw new InvalidArgumentError(
        `receipt status supports at most ${RECEIPT_STATUS_MAX_ITEMS} operation IDs`,
      );
    }
    const normalized = Object.freeze(operationIds.map(parseOperationID));
    return this.invoke(async () => {
      const response = await this.client.getReceiptStatuses(
        {
          operationIds: normalized.map((operationId) => operationIDToBytes(operationId)),
        },
        this.callOpts(signal),
      );
      return receiptStatusesFromWire(response.statuses, normalized);
    });
  }

  /** Thin one-item facade over {@link getReceiptStatuses}. */
  async getReceiptStatus(operationId: OperationID, signal?: AbortSignal): Promise<ReceiptStatus> {
    return (await this.getReceiptStatuses([operationId], signal))[0]!;
  }

  /**
   * Private workload-only replication identities. Public applications must use watchChanges.
   * A public bearer/cookie never admits this private protocol; the caller owns
   * explicit signed workload mTLS transport and domain attestation.
   *
   * Bootstrap yields one atomic LAST-sequence checkpoint before live chunks.
   * Resume uses a per-origin NEXT cursor; the caller must durably apply every
   * chunk before advancing its origin only after `isLast`. A gap raises
   * {@link FailedPreconditionError} and requires resident-key revalidation.
   * Neither a checkpoint nor stream EOF proves cluster-wide freshness.
   *
   * The client's default unary timeout is ignored for this long-lived stream.
   * Pass `timeoutMs` for an explicit stream deadline or `signal` to abort it.
   */
  subscribeIdentity(
    opts: IdentitySubscribeOptions = {},
    signal?: AbortSignal,
  ): AsyncIterable<IdentityFrame> {
    return ownedRpcStream(signal, (owned) => this.readIdentityFrames(opts, owned));
  }

  private async *readIdentityFrames(
    opts: IdentitySubscribeOptions,
    signal: AbortSignal,
  ): AsyncGenerator<IdentityFrame, void, void> {
    const cursor = opts.cursor && new IdentityNextCursor(opts.cursor.nextSequences);
    if (opts.bootstrap && cursor && Object.keys(cursor.nextSequences).length !== 0) {
      throw new InvalidArgumentError("identity bootstrap requires an empty cursor");
    }
    if (
      opts.timeoutMs !== undefined &&
      (!Number.isSafeInteger(opts.timeoutMs) || opts.timeoutMs <= 0)
    ) {
      throw new InvalidArgumentError("identity stream timeoutMs must be a positive integer");
    }
    const request = {
      fromSeqPerOrigin: { ...cursor?.nextSequences },
      fromLocalSeq: 0n,
      projection: SubscribeProjection.IDENTITY_ONLY,
      bootstrap: opts.bootstrap ?? false,
    };
    const callOpts = {
      signal,
      ...(opts.timeoutMs === undefined ? {} : { timeoutMs: opts.timeoutMs }),
    };
    let checkpointSeen = false;
    try {
      for await (const raw of this.replicationClient.subscribe(request, callOpts)) {
        const frame = decodeIdentityFrame(raw);
        if (frame.kind === "checkpoint") {
          if (!opts.bootstrap || checkpointSeen) {
            throw new LanternError("unexpected identity checkpoint");
          }
          checkpointSeen = true;
        } else if (opts.bootstrap && !checkpointSeen) {
          throw new LanternError("identity chunk preceded checkpoint");
        }
        yield frame;
      }
      if (signal.aborted) return;
      if (opts.bootstrap && !checkpointSeen) {
        throw new LanternError("identity bootstrap ended without checkpoint");
      }
      throw new FailedPreconditionError(
        "identity stream ended unexpectedly; bootstrap and revalidate resident keys",
      );
    } catch (err) {
      throw wrapConnectError(err);
    }
  }

  /** Public authorized invalidations. No automatic reconnect/retry. Keep a
   * bootstrap tail open while rebuilding resident keys with ordinary reads.
   * Values, when requested and authorized, are the current local image rather
   * than the original mutation payload. Hidden-only commits add no frame. */
  watchChanges(opts: WatchChangesOptions = {}, signal?: AbortSignal): AsyncIterable<ChangeFrame> {
    return ownedRpcStream(signal, (owned) => this.readChangeFrames(opts, owned));
  }

  private async *readChangeFrames(
    opts: WatchChangesOptions,
    signal: AbortSignal,
  ): AsyncGenerator<ChangeFrame, void, void> {
    const projection = opts.projection ?? "identity";
    if (
      (projection !== "identity" && projection !== "value") ||
      (opts.bootstrap && opts.cursor) ||
      (opts.prefix !== undefined && typeof opts.prefix !== "string") ||
      (opts.timeoutMs !== undefined &&
        (!Number.isSafeInteger(opts.timeoutMs) || opts.timeoutMs <= 0))
    )
      throw new InvalidArgumentError("invalid WatchChanges options");
    const request = {
      prefix: opts.prefix ?? "",
      projection: projection === "identity" ? ChangeProjection.IDENTITY : ChangeProjection.VALUE,
      bootstrap: opts.bootstrap ?? false,
      cursor: opts.cursor?.toBytes() ?? new Uint8Array(),
    };
    let bootstrapped = false;
    try {
      for await (const raw of this.changeClient.watchChanges(request, {
        signal,
        ...(opts.timeoutMs === undefined ? {} : { timeoutMs: opts.timeoutMs }),
      })) {
        const frame = decodeChangeFrame(raw, projection);
        if (frame.bootstrap) {
          if (!request.bootstrap || bootstrapped)
            throw new LanternError("unexpected change bootstrap");
          bootstrapped = true;
        } else if (request.bootstrap && !bootstrapped)
          throw new LanternError("change invalidation preceded bootstrap");
        yield frame;
      }
      if (!signal.aborted)
        throw new FailedPreconditionError(
          "change stream ended; resume with the last applied opaque cursor or rebuild after a gap",
        );
    } catch (error) {
      if (!signal.aborted) throw wrapConnectError(error);
    }
  }

  // --- Backup / restore (#685) ---

  /**
   * Stream a whole-graph, point-in-time dump as an async iterable of
   * {@link BackupRecord}s — every live vertex followed by every folded live
   * edge. Consumes the server-streaming `BackupSnapshot` RPC and decodes each
   * frame **kind-preservingly**, so narrow numeric value types survive to
   * {@link restore} losslessly.
   * Aborting the signal or ending iteration early releases the backup stream.
   *
   * `opts.prefix` scopes the dump to vertices whose key begins with the given
   * prefix (and edges incident to them); omit it to dump the whole graph.
   * Pass a `signal` to abort mid-stream. Serialise the records yourself, or
   * pipe them through {@link backupRecordToNdjson} for a Node-native NDJSON
   * file you can later feed back to {@link restore}.
   *
   * @example
   * for await (const rec of client.backup()) {
   *   process.stdout.write(backupRecordToNdjson(rec) + "\n");
   * }
   */
  backup(opts: { prefix?: string } = {}, signal?: AbortSignal): AsyncIterable<BackupRecord> {
    return ownedRpcStream(signal, (owned) => this.readBackupRecords(opts, owned));
  }

  private async *readBackupRecords(
    opts: { prefix?: string },
    signal: AbortSignal,
  ): AsyncGenerator<BackupRecord, void, void> {
    // Custom transports can throw synchronously while opening. Keep that
    // error intact; the outer iterator still releases the signal.
    const stream = this.client.backupSnapshot(
      { vertexPrefix: opts.prefix ?? "" },
      this.callOpts(signal),
    );
    try {
      for await (const frame of stream) {
        if (frame.record.case === "vertex") {
          const flat = toJson(VertexSchema, frame.record.value) as Record<string, unknown>;
          yield { kind: "vertex", vertex: fromVertexJson(flat) };
        } else if (frame.record.case === "edge") {
          const flat = toJson(EdgeSchema, frame.record.value) as Record<string, unknown>;
          yield { kind: "edge", edge: fromEdgeJson(flat) };
        }
      }
    } catch (err) {
      throw wrapConnectError(err);
    }
  }

  /**
   * Replay a dump — the output of {@link backup}, a decoded NDJSON file, or
   * any (async) iterable of {@link BackupRecord}s — back into the graph via
   * the batch `putVertices` / `putEdges` surface (there is no dedicated
   * restore RPC). Records are re-encoded kind-preservingly, so the load is
   * lossless. Batches flush every `opts.chunkSize` records
   * (default {@link DEFAULT_RESTORE_CHUNK_SIZE}); a final flush writes any
   * remainder **vertices before edges**, so real vertex values land before
   * `PutEdges` would otherwise auto-create bare endpoints.
   *
   * Returns the number of vertices and edges written. Restore is **not**
   * transactional — a mid-stream error leaves already-flushed batches in
   * place.
   */
  async restore(
    source: RestoreSource,
    opts: { chunkSize?: number } = {},
    signal?: AbortSignal,
  ): Promise<RestoreStats> {
    const chunkSize =
      opts.chunkSize && opts.chunkSize > 0 ? opts.chunkSize : DEFAULT_RESTORE_CHUNK_SIZE;
    const stats: RestoreStats = { vertices: 0, edges: 0 };
    let vbatch: PbVertex[] = [];
    let ebatch: PbEdge[] = [];
    let undisclosed = false;

    const flushVertices = async (): Promise<void> => {
      if (vbatch.length === 0) return;
      const vertices = vbatch;
      vbatch = [];
      const resp = await this.invoke(() =>
        this.client.putVertices({ vertices }, this.callOpts(signal)),
      );
      try {
        checkMutationAcceptance(resp);
      } catch (error) {
        if (!(error instanceof MutationAcceptance)) throw error;
        undisclosed = true;
        return;
      }
      if (resp.outcomes.length !== vertices.length) {
        throw new LanternError(
          `server returned ${resp.outcomes.length} Put outcomes for ${vertices.length} vertices`,
        );
      }
      stats.vertices += resp.outcomes.filter(
        (outcome) => putOutcomeFromWire(outcome) === "appliedAndLive",
      ).length;
    };
    const flushEdges = async (): Promise<void> => {
      if (ebatch.length === 0) return;
      const edges = ebatch;
      ebatch = [];
      const resp = await this.invoke(() => this.client.putEdges({ edges }, this.callOpts(signal)));
      try {
        checkMutationAcceptance(resp);
      } catch (error) {
        if (!(error instanceof MutationAcceptance)) throw error;
        undisclosed = true;
        return;
      }
      if (resp.outcomes.length !== edges.length) {
        throw new LanternError(
          `server returned ${resp.outcomes.length} Put outcomes for ${edges.length} edges`,
        );
      }
      stats.edges += resp.outcomes.filter(
        (outcome) => putOutcomeFromWire(outcome) === "appliedAndLive",
      ).length;
    };

    for await (const rec of source) {
      if (rec.kind === "vertex") {
        vbatch.push(fromJson(VertexSchema, vertexRecordToJson(rec.vertex) as JsonValue));
        if (vbatch.length >= chunkSize) await flushVertices();
      } else {
        ebatch.push(fromJson(EdgeSchema, edgeRecordToJson(rec.edge) as JsonValue));
        if (ebatch.length >= chunkSize) await flushEdges();
      }
    }
    await flushVertices();
    await flushEdges();
    if (undisclosed) throw new MutationAcceptance();
    return stats;
  }

  // --- Health ---

  /**
   * Probe server readiness via the gRPC-Health-v1 `Health/Check` that rides
   * the primary listener (auth-exempt). Resolves when the server reports
   * SERVING; throws {@link HealthStatusError} on any other status, or a
   * generic {@link LanternError} on transport / non-200 / decode failure. A
   * `signal` (and the client's `defaultTimeoutMs`, if set) bound the call.
   *
   * Only available on clients built through `connect()` / `connectWeb()` — or
   * a `withTransport` client given a `baseUrl` — since the probe POSTs outside
   * the typed transport. A transport-only client has no URL and throws
   * {@link InvalidArgumentError}.
   */
  async ping(signal?: AbortSignal): Promise<void> {
    if (!this.baseUrl) {
      throw new InvalidArgumentError(
        "ping requires a base URL; build the client via connect()/connectWeb(), " +
          "or pass baseUrl to withTransport()",
      );
    }
    const opts: PingOptions = {};
    if (signal) opts.signal = signal;
    if (this.options.defaultTimeoutMs && this.options.defaultTimeoutMs > 0) {
      opts.timeoutMs = this.options.defaultTimeoutMs;
    }
    await pingHealth(this.baseUrl, opts);
  }

  // --- internals ---

  private callOpts(signal?: AbortSignal): {
    signal?: AbortSignal;
    timeoutMs?: number;
  } {
    const out: { signal?: AbortSignal; timeoutMs?: number } = {};
    if (signal) out.signal = signal;
    if (this.options.defaultTimeoutMs && this.options.defaultTimeoutMs > 0) {
      out.timeoutMs = this.options.defaultTimeoutMs;
    }
    return out;
  }

  private async invoke<T>(fn: () => Promise<T>): Promise<T> {
    try {
      return await fn();
    } catch (err) {
      throw wrapConnectError(err);
    }
  }

  private async requireReceiptContinuity(
    context: ReceiptOperationContext,
    mutationKind: ReceiptMutationKind,
    signal?: AbortSignal,
  ): Promise<void> {
    let capability: ReceiptCapability;
    try {
      capability = await this.getReceiptCapability(signal);
    } catch (error) {
      throw new ReceiptReconciliationError(
        "capabilityUnavailable",
        context,
        mutationKind,
        "receipt capability is unavailable; status reconciliation is safe but mutation replay is not",
        { cause: error },
      );
    }
    if (!capability.enabled) {
      throw new ReceiptReconciliationError(
        "capabilityDisabled",
        context,
        mutationKind,
        "receipt capability is disabled; status reconciliation is safe but mutation replay is not",
      );
    }
    const difference = receiptContinuityDifference(context.continuity, capability.continuity);
    if (difference !== null) {
      throw new ReceiptReconciliationError(
        difference,
        context,
        mutationKind,
        `receipt continuity changed (${difference}); status reconciliation is required`,
      );
    }
    if (!capability.supportedMutations.includes(mutationKind)) {
      throw new ReceiptReconciliationError(
        "mutationUnsupported",
        context,
        mutationKind,
        `receipt mutation family ${mutationKind} is not supported by this endpoint`,
      );
    }
  }

  private async receiptPreconditionError(
    context: ReceiptOperationContext,
    mutationKind: ReceiptMutationKind,
    rejection: ConnectError,
    signal?: AbortSignal,
  ): Promise<ReceiptReconciliationError> {
    let capability: ReceiptCapability;
    try {
      capability = await this.getReceiptCapability(signal);
    } catch {
      return new ReceiptReconciliationError(
        "capabilityUnavailable",
        context,
        mutationKind,
        "receipt mutation was rejected and endpoint capability is now unavailable",
        { cause: rejection },
      );
    }
    if (!capability.enabled) {
      return new ReceiptReconciliationError(
        "capabilityDisabled",
        context,
        mutationKind,
        "receipt mutation was rejected and endpoint capability is now disabled",
        { cause: rejection },
      );
    }
    const difference = receiptContinuityDifference(context.continuity, capability.continuity);
    if (difference !== null) {
      return new ReceiptReconciliationError(
        difference,
        context,
        mutationKind,
        `receipt mutation was rejected after continuity changed (${difference})`,
        { cause: rejection },
      );
    }
    if (!capability.supportedMutations.includes(mutationKind)) {
      return new ReceiptReconciliationError(
        "mutationUnsupported",
        context,
        mutationKind,
        `receipt mutation was rejected after endpoint support for ${mutationKind} changed`,
        { cause: rejection },
      );
    }
    return new ReceiptReconciliationError(
      "continuityRejected",
      context,
      mutationKind,
      "receipt mutation was rejected because endpoint continuity could not be certified",
      { cause: rejection },
    );
  }

  private async receiptMutationError(
    context: ReceiptOperationContext,
    mutation: ReceiptMutationIntent,
    error: unknown,
    signal?: AbortSignal,
  ): Promise<LanternError> {
    if (error instanceof MutationAcceptance) return error;
    if (error instanceof ConnectError && error.code === Code.FailedPrecondition) {
      return this.receiptPreconditionError(context, mutation.kind, error, signal);
    }
    if (isDefiniteReceiptMutationRejection(error)) {
      return wrapConnectError(error);
    }
    return new ReceiptMutationUncertainError(context, mutation, wrapConnectError(error));
  }

  private chunkSize(): number {
    const n = this.options.batchChunkSize ?? DEFAULT_BATCH_CHUNK_SIZE;
    const positive = n > 0 ? n : DEFAULT_BATCH_CHUNK_SIZE;
    return Math.min(positive, MAX_BATCH_CHUNK_SIZE);
  }

  /** Whether automatic contrib IDs are enabled for Add calls (#895). */
  private get autoContrib(): boolean {
    return this.options.idempotentAdds === true;
  }

  /** Bump and return the monotonic per-call contrib sequence (#895). */
  private nextSeq(): bigint {
    this.callSeq += 1n;
    return this.callSeq;
  }

  /** Lazily mint the per-client nonce that seeds automatic contrib IDs (#895). */
  private getNonce(): Uint8Array {
    if (!this.nonce) {
      this.nonce = makeNonce();
    }
    return this.nonce;
  }

  /**
   * Resolve the contrib ID for a singular `addEdge` (#895): a caller-supplied
   * id (validated) wins; otherwise an automatic id when `idempotentAdds` is
   * on; otherwise undefined (the field stays absent → legacy additive path).
   */
  private singleContribId(input: EdgeInput): Uint8Array | undefined {
    if (input.contribId !== undefined) {
      return new Uint8Array(validateContribId(input.contribId));
    }
    if (this.autoContrib) {
      return contribIdFrom(this.getNonce(), this.nextSeq(), 0);
    }
    return undefined;
  }

  /**
   * Build the index-aligned `contrib_ids` for one `addEdges` chunk (#895).
   * Returns undefined when neither automatic ids nor any caller-supplied id
   * applies (so the wire field stays absent → legacy). Otherwise every edge
   * gets a slot: a caller id (validated) wins, else an automatic id when
   * enabled, else an empty slot the server reads as absent. One sequence is
   * consumed per chunk so the ids stay aligned with `edges`. Resending the
   * same constructed transport request keeps its ids; invoking this SDK
   * method again generates a different sequence of automatic ids.
   */
  private chunkContribIds(chunk: readonly EdgeInput[]): Uint8Array[] | undefined {
    const auto = this.autoContrib;
    const anyCaller = chunk.some((e) => e.contribId !== undefined);
    if (!auto && !anyCaller) return undefined;
    const seq = auto ? this.nextSeq() : 0n;
    const nonce = auto ? this.getNonce() : null;
    return chunk.map((e, i) => {
      if (e.contribId !== undefined) return validateContribId(e.contribId);
      if (auto && nonce) return contribIdFrom(nonce, seq, i);
      return new Uint8Array();
    });
  }

  private async runBatchWrite<T>(
    items: readonly T[],
    sendChunk: (chunk: T[]) => Promise<void>,
  ): Promise<void> {
    const size = this.chunkSize();
    let written = 0;
    let undisclosed = false;
    for (let i = 0; i < items.length; i += size) {
      const chunk = items.slice(i, Math.min(i + size, items.length));
      try {
        await sendChunk(chunk);
      } catch (err) {
        if (err instanceof MutationAcceptance) {
          undisclosed = true;
        } else {
          throw new BatchError(written, wrapConnectError(err));
        }
      }
      written += chunk.length;
    }
    if (undisclosed) throw new MutationAcceptance();
  }

  private async runBatchRead<T>(
    items: readonly T[],
    sendChunk: (chunk: T[]) => Promise<void>,
  ): Promise<void> {
    const size = this.chunkSize();
    for (let i = 0; i < items.length; i += size) {
      const chunk = items.slice(i, Math.min(i + size, items.length));
      try {
        await sendChunk(chunk);
      } catch (err) {
        throw wrapConnectError(err);
      }
    }
  }
}
