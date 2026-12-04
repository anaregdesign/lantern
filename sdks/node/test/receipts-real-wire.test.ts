import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";

import {
  CONTRIB_ID_BYTES,
  type ChangeFrame,
  InvalidArgumentError,
  LanternError,
  ResourceExhaustedError,
  connectWeb,
  mintReceiptOperationContext,
} from "lantern-sdk/web";

const endpoint = process.env.LANTERN_NODE_RECEIPT_ENDPOINT;
const nanFixtureEndpoint = process.env.LANTERN_NODE_NAN_FIXTURE_ENDPOINT;
const tokenFile = process.env.LANTERN_NODE_RECEIPT_TOKEN_FILE;
const token = tokenFile ? readFileSync(tokenFile, "utf8").trim() : undefined;
const caFile = process.env.LANTERN_NODE_RECEIPT_CA_FILE;
const changeFrameTimeoutMs = 10_000;
const transportOptions = caFile
  ? {
      fetch: (input: RequestInfo | URL, init?: RequestInit) =>
        fetch(input, { ...init, tls: { ca: readFileSync(caFile, "utf8") } }),
    }
  : undefined;

function randomContribId(): Uint8Array {
  const contribId = crypto.getRandomValues(new Uint8Array(CONTRIB_ID_BYTES));
  if (!contribId.some((value) => value !== 0)) contribId[0] = 1;
  return contribId;
}

async function nextWithin<T>(
  iterator: AsyncIterator<T>,
  timeoutMs = changeFrameTimeoutMs,
): Promise<IteratorResult<T>> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      iterator.next(),
      new Promise<never>((_resolve, reject) => {
        timer = setTimeout(
          () => reject(new Error("timed out waiting for stream frame")),
          timeoutMs,
        );
      }),
    ]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

if (endpoint && token) {
  test("browser JSON supports receipt unary calls and identity-only CDC", async () => {
    const client = connectWeb(endpoint, { token, transportOptions });
    const key = `node-receipt-web-${crypto.randomUUID()}`;
    try {
      const capability = await client.getReceiptCapability();
      if (!capability.enabled) throw new Error("receipt test endpoint is disabled");
      await client.putVertices(
        ["head", "selective", "overflow", "negative-overflow"].map((suffix) => ({
          key: `${key}:${suffix}`,
          value: "endpoint",
          ttlSeconds: 3600,
        })),
      );
      let stream = client.watchChanges({ bootstrap: true, prefix: key })[Symbol.asyncIterator]();
      try {
        const first = await nextWithin(stream);
        expect(first.done).toBe(false);
        expect(first.value?.bootstrap).toBe(true);
        let cursor = first.value?.cursor;
        if (!cursor) throw new Error("public CDC bootstrap did not provide a cursor");

        const context = mintReceiptOperationContext(capability, 1);
        const put = await client.putVertexWithReceipt(
          { key, value: new Uint8Array([1, 2, 3]) },
          context,
        );
        expect(put.outcome).toBe("appliedAndLive");
        const status = await client.getReceiptStatus(context.operationIds[0]!);
        expect(status.state).toBe("confirmed");

        const conditionalContext = mintReceiptOperationContext(capability, 1);
        const conditional = await client.putVertexIfAbsentWithReceipt(
          { key, value: "must-not-apply" },
          conditionalContext,
        );
        expect(conditional.outcome).toBe("conditionNotMet");

        const addContext = mintReceiptOperationContext(capability, 1);
        const added = await client.addEdgeWithReceipt(
          {
            tail: key,
            head: `${key}:head`,
            weight: 2,
            contribId: randomContribId(),
          },
          addContext,
        );
        expect(added.effectiveWeight).toBe(2);
        const addStatus = await client.getReceiptStatus(addContext.operationIds[0]!);
        expect(
          addStatus.state === "confirmed" ? addStatus.receipt.originalResult : addStatus.state,
        ).toEqual({ kind: "addEdge", effectiveWeight: 2 });

        const selectedEdge = { tail: key, head: `${key}:selective` };
        const selectedId = randomContribId();
        await client.putEdge({ ...selectedEdge, weight: 2 });
        await client.addEdgeWithReceipt(
          { ...selectedEdge, weight: 1, contribId: selectedId },
          mintReceiptOperationContext(capability, 1),
        );
        const selectedContext = mintReceiptOperationContext(capability, 2);
        const selected = await client.deleteEdgeContributionsWithReceipt(
          [
            { ...selectedEdge, contribId: selectedId },
            { ...selectedEdge, contribId: selectedId },
          ],
          selectedContext,
        );
        expect(selected.results.map((result) => result.existed)).toEqual([true, false]);
        expect(selected.deleted).toBe(1);
        expect((await client.getEdge(selectedEdge.tail, selectedEdge.head)).weight).toBe(2);
        const selectedStatuses = await client.getReceiptStatuses(selectedContext.operationIds);
        expect(
          selectedStatuses.map((status) =>
            status.state === "confirmed" ? status.receipt.originalResult : status.state,
          ),
        ).toEqual([
          { kind: "deleteEdgeContribution", existed: true },
          { kind: "deleteEdgeContribution", existed: false },
        ]);
        const plainId = randomContribId();
        await client.addEdge({ ...selectedEdge, weight: 3, contribId: plainId });
        expect(
          await client.deleteEdgeContribution(selectedEdge.tail, selectedEdge.head, plainId),
        ).toBe(true);
        expect(
          await client.deleteEdgeContribution(selectedEdge.tail, selectedEdge.head, plainId),
        ).toBe(false);
        expect((await client.getEdge(selectedEdge.tail, selectedEdge.head)).weight).toBe(2);
        await expect(
          client.deleteEdgeContribution(
            selectedEdge.tail,
            selectedEdge.head,
            new Uint8Array(49).fill(1),
          ),
        ).rejects.toBeInstanceOf(InvalidArgumentError);

        const invalidContribContext = mintReceiptOperationContext(capability, 1);
        await expect(
          client.addEdgeWithReceipt(
            {
              tail: key,
              head: `${key}:head`,
              weight: 1,
              contribId: new Uint8Array(CONTRIB_ID_BYTES - 1),
            },
            invalidContribContext,
          ),
        ).rejects.toBeInstanceOf(InvalidArgumentError);
        expect((await client.getEdge(key, `${key}:head`)).weight).toBe(2);
        expect((await client.getReceiptStatus(invalidContribContext.operationIds[0]!)).state).toBe(
          "notYetObserved",
        );

        const maxFloat32 = 3.4028234663852886e38;
        const overflowEdge = {
          tail: key,
          head: `${key}:overflow`,
        };
        await client.putEdge({ ...overflowEdge, weight: maxFloat32 });
        const overflowContext = mintReceiptOperationContext(capability, 1);
        const overflow = await client.addEdgeWithReceipt(
          {
            ...overflowEdge,
            weight: maxFloat32,
            contribId: randomContribId(),
          },
          overflowContext,
        );
        expect(overflow.effectiveWeight).toBe(Number.POSITIVE_INFINITY);
        const overflowStatus = await client.getReceiptStatus(overflowContext.operationIds[0]!);
        expect(
          overflowStatus.state === "confirmed"
            ? overflowStatus.receipt.originalResult
            : overflowStatus.state,
        ).toEqual({ kind: "addEdge", effectiveWeight: Number.POSITIVE_INFINITY });

        const negativeOverflowEdge = {
          tail: key,
          head: `${key}:negative-overflow`,
        };
        await client.putEdge({ ...negativeOverflowEdge, weight: -maxFloat32 });
        const negativeOverflowContext = mintReceiptOperationContext(capability, 1);
        const negativeOverflow = await client.addEdgeWithReceipt(
          {
            ...negativeOverflowEdge,
            weight: -maxFloat32,
            contribId: randomContribId(),
          },
          negativeOverflowContext,
        );
        expect(negativeOverflow.effectiveWeight).toBe(Number.NEGATIVE_INFINITY);
        const negativeOverflowStatus = await client.getReceiptStatus(
          negativeOverflowContext.operationIds[0]!,
        );
        expect(
          negativeOverflowStatus.state === "confirmed"
            ? negativeOverflowStatus.receipt.originalResult
            : negativeOverflowStatus.state,
        ).toEqual({ kind: "addEdge", effectiveWeight: Number.NEGATIVE_INFINITY });

        let selectiveInvalidation = false;
        const deadline = performance.now() + changeFrameTimeoutMs;
        for (let count = 0; count < 10_000; count++) {
          const remaining = deadline - performance.now();
          if (remaining <= 0)
            throw new Error("timed out waiting for the selected Edge invalidation");
          let next: IteratorResult<ChangeFrame>;
          try {
            next = await nextWithin(stream, remaining);
          } catch (error) {
            if (
              !(error instanceof ResourceExhaustedError) ||
              error.message !== "change stream capacity exhausted"
            )
              throw error;
            // The signed peer may be delivering the same Receipt at this
            // point. Continue from the last fully observed scoped frame.
            await stream.return?.();
            await Bun.sleep(Math.min(10, Math.max(0, deadline - performance.now())));
            stream = client.watchChanges({ cursor, prefix: key })[Symbol.asyncIterator]();
            continue;
          }
          if (next.done) throw new Error("public CDC ended before the selected Edge invalidation");
          expect(next.value?.bootstrap).toBe(false);
          expect(next.value?.invalidations.every((item) => item.current === undefined)).toBe(true);
          if (next.value.cursor) cursor = next.value.cursor;
          if (
            next.value?.invalidations.some(
              (item) =>
                item.kind === "edge" &&
                item.tail === selectedEdge.tail &&
                item.head === selectedEdge.head,
            )
          ) {
            expect(next.value.cursor).toBeDefined();
            selectiveInvalidation = true;
            break;
          }
        }
        expect(selectiveInvalidation).toBe(true);
      } finally {
        await stream.return?.();
      }
    } finally {
      client.close();
    }
  });

  test("test-only NaN receipt fixture decodes original results over browser ProtoJSON", async () => {
    if (!nanFixtureEndpoint) {
      throw new Error("LANTERN_NODE_NAN_FIXTURE_ENDPOINT is required");
    }
    const observedResponses: string[] = [];
    const client = connectWeb(nanFixtureEndpoint, {
      token,
      transportOptions: {
        fetch: async (input: RequestInfo | URL, init?: RequestInit) => {
          const response = await fetch(input, init);
          const path = new URL(input instanceof Request ? input.url : String(input)).pathname;
          if (response.ok && (path.endsWith("/AddEdges") || path.endsWith("/GetReceiptStatuses"))) {
            observedResponses.push(await response.clone().text());
          }
          return response;
        },
      },
    });
    const unauthenticated = connectWeb(nanFixtureEndpoint);
    const malformed = connectWeb(nanFixtureEndpoint, {
      token,
      interceptors: [
        (next) => (request) => {
          if (request.method.name === "GetReceiptStatuses") {
            request.header.set("X-Fixture-Omit-Result", "true");
          }
          return next(request);
        },
      ],
    });
    try {
      await expect(unauthenticated.getReceiptCapability()).rejects.toBeInstanceOf(LanternError);
      const capability = await client.getReceiptCapability();
      if (!capability.enabled) throw new Error("fixture did not advertise receipt Add support");
      expect(capability.supportedMutations).toEqual(["addEdge"]);

      const context = mintReceiptOperationContext(capability, 1);
      const input = {
        tail: `node-receipt-json-fixture-${crypto.randomUUID()}`,
        head: "edge",
        weight: 1,
        contribId: randomContribId(),
      };
      const added = await client.addEdgeWithReceipt(input, context);
      expect(Number.isNaN(added.effectiveWeight)).toBe(true);
      const status = await client.getReceiptStatus(context.operationIds[0]!);
      if (status.state !== "confirmed" || status.receipt.originalResult.kind !== "addEdge") {
        throw new Error("fixture did not return a confirmed Edge Add result");
      }
      expect(Number.isNaN(status.receipt.originalResult.effectiveWeight)).toBe(true);
      const replay = await client.addEdgeWithReceipt(input, context);
      expect(Number.isNaN(replay.effectiveWeight)).toBe(true);
      expect(observedResponses.some((body) => body.includes('"effectiveWeights":["NaN"]'))).toBe(
        true,
      );
      expect(
        observedResponses.some((body) => body.includes('"addEdgeEffectiveWeight":"NaN"')),
      ).toBe(true);

      const rejectedContext = mintReceiptOperationContext(capability, 1);
      await expect(
        client.addEdgeWithReceipt(
          { ...input, weight: Number.NaN, contribId: randomContribId() },
          rejectedContext,
        ),
      ).rejects.toBeInstanceOf(InvalidArgumentError);
      const absent = await client.getReceiptStatus(rejectedContext.operationIds[0]!);
      expect(absent.state).toBe("notYetObserved");
      expect(absent).not.toHaveProperty("receipt");
      await expect(malformed.getReceiptStatus(context.operationIds[0]!)).rejects.toBeInstanceOf(
        LanternError,
      );
    } finally {
      client.close();
      unauthenticated.close();
      malformed.close();
    }
  });
}
