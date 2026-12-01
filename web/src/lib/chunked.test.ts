import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, singleRequestBytes, submitFile, uploadFile, type ResumeStore } from "./api";

afterEach(() => {
  vi.unstubAllGlobals();
});

function memoryStore(): ResumeStore & { values: Map<string, string> } {
  const values = new Map<string, string>();
  return {
    values,
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => void values.set(key, value),
    removeItem: (key) => void values.delete(key),
  };
}

interface Server {
  received: number;
  size: number;
  partBytes: number;
  calls: string[];
  failNextParts: number;
  dropHalfOnce: boolean;
  sessionGone: boolean;
}

function fakeServer(size: number, partBytes: number): Server {
  return { received: 0, size, partBytes, calls: [], failNextParts: 0, dropHalfOnce: false, sessionGone: false };
}

function view(server: Server) {
  return { upload_id: "a".repeat(32), size: server.size, received: server.received, part_bytes: server.partBytes };
}

function stub(server: Server) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      server.calls.push(`${method} ${input}`);
      if (method === "POST" && input === "/api/uploads/sessions") return Response.json(view(server), { status: 201 });
      if (method === "POST" && input.includes("/complete")) {
        return server.received === server.size ? Response.json({ job_id: "job-1" }, { status: 201 }) : Response.json({ error: "upload is not complete" }, { status: 409 });
      }
      if (method === "GET") return server.sessionGone ? Response.json({ error: "upload session not found" }, { status: 404 }) : Response.json(view(server));
      const headers = new Headers(init?.headers);
      const offset = Number(headers.get("Upload-Offset"));
      const body = init?.body as Blob;
      if (offset !== server.received) return Response.json(view(server), { status: 409 });
      if (server.failNextParts > 0) {
        server.failNextParts -= 1;
        throw new TypeError("network down");
      }
      if (server.dropHalfOnce) {
        server.dropHalfOnce = false;
        server.received += Math.floor(body.size / 2);
        return Response.json({ error: "the part did not arrive completely" }, { status: 400 });
      }
      server.received += body.size;
      return Response.json(view(server));
    }),
  );
}

function bigFile(bytes: number): File {
  return new File([new Uint8Array(bytes)], "big.apk", { lastModified: 1 });
}

const size = singleRequestBytes + 1000;
const part = 8 * 1024 * 1024;

describe("uploadFile in parts", () => {
  it("sends a large file in order and reports progress", async () => {
    const server = fakeServer(size, part);
    stub(server);
    const store = memoryStore();
    const seen: number[] = [];
    expect(await uploadFile(bigFile(size), (sent) => seen.push(sent), store)).toBe("job-1");
    expect(server.received).toBe(size);
    expect(server.calls.filter((call) => call.startsWith("PUT")).length).toBe(Math.ceil(size / part));
    expect(seen[0]).toBe(0);
    expect(seen.at(-1)).toBe(size);
    expect([...seen].sort((a, b) => a - b)).toEqual(seen);
    expect(store.values.size).toBe(0);
  });

  it("keeps a small file as one ordinary request", async () => {
    const server = fakeServer(10, part);
    vi.stubGlobal("fetch", vi.fn(async (input: string) => (server.calls.push(input), Response.json({ job_id: "job-2" }, { status: 201 }))));
    expect(await uploadFile(new File(["0123456789"], "small.apk"), undefined, memoryStore())).toBe("job-2");
    expect(server.calls).toEqual(["/api/uploads"]);
  });

  it("carries on from where the server says after a dropped connection and a half-received part", async () => {
    const server = fakeServer(size, part);
    server.failNextParts = 2;
    server.dropHalfOnce = true;
    stub(server);
    expect(await uploadFile(bigFile(size), undefined, memoryStore())).toBe("job-1");
    expect(server.received).toBe(size);
    expect(server.calls.filter((call) => call.startsWith("GET")).length).toBe(3);
  });

  it("resumes an upload remembered from an earlier visit instead of starting over", async () => {
    const server = fakeServer(size, part);
    server.received = 3 * part;
    stub(server);
    const store = memoryStore();
    const file = bigFile(size);
    store.setItem(`rea-upload:${file.name}:${file.size}:${file.lastModified}`, "a".repeat(32));
    const seen: number[] = [];
    expect(await uploadFile(file, (sent) => seen.push(sent), store)).toBe("job-1");
    expect(seen[0]).toBe(3 * part);
    expect(server.calls.some((call) => call === "POST /api/uploads/sessions")).toBe(false);
    expect(server.calls.filter((call) => call.startsWith("PUT")).length).toBe(Math.ceil((size - 3 * part) / part));
  });

  it("starts a new session when the remembered one is gone", async () => {
    const server = fakeServer(size, part);
    server.sessionGone = true;
    stub(server);
    const store = memoryStore();
    const file = bigFile(size);
    store.setItem(`rea-upload:${file.name}:${file.size}:${file.lastModified}`, "b".repeat(32));
    expect(await uploadFile(file, undefined, store)).toBe("job-1");
    expect(server.calls.filter((call) => call === "POST /api/uploads/sessions").length).toBe(1);
  });

  it("gives up after repeated failures and keeps the session for a later retry", async () => {
    const server = fakeServer(size, part);
    server.failNextParts = 99;
    stub(server);
    const store = memoryStore();
    await expect(uploadFile(bigFile(size), undefined, store)).rejects.toBeInstanceOf(TypeError);
    expect(server.calls.filter((call) => call.startsWith("PUT")).length).toBe(5);
    expect(store.values.size).toBe(1);
  });

  it("stops at once on an answer that retrying cannot change", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => Response.json({ error: "file exceeds the size limit" }, { status: 413 })));
    const failure = await uploadFile(bigFile(size), undefined, memoryStore()).catch((error: unknown) => error);
    expect(failure).toBeInstanceOf(ApiError);
    expect((failure as ApiError).status).toBe(413);
  });

  it("reports an earlier result for the same file and asks for a rerun only when told to", async () => {
    const calls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: string) => {
        calls.push(input);
        return input.includes("rerun=1") ? Response.json({ job_id: "new" }, { status: 201 }) : Response.json({ job_id: "old", reused: true });
      }),
    );
    const small = new File(["0123456789"], "small.apk");
    expect(await submitFile(small, { store: memoryStore() })).toEqual({ jobId: "old", reused: true });
    expect(await submitFile(small, { store: memoryStore(), rerun: true })).toEqual({ jobId: "new", reused: false });
    expect(calls).toEqual(["/api/uploads", "/api/uploads?rerun=1"]);
    const server = fakeServer(size, part);
    stub(server);
    await submitFile(bigFile(size), { store: memoryStore(), rerun: true });
    expect(server.calls.at(-1)).toBe(`POST /api/uploads/sessions/${"a".repeat(32)}/complete?rerun=1`);
  });
});
