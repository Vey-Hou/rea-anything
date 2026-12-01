import type { Support } from "./format";

export interface FormatSupport {
  kind: string;
  support: Support;
}

const supportLevels: readonly Support[] = ["full", "metadata", "unsupported"];

export function parseFormats(body: unknown): { formats: FormatSupport[]; maxUploadBytes: number; uploadTtlSeconds: number } {
  const source = typeof body === "object" && body !== null ? (body as { formats?: unknown; max_upload_bytes?: unknown; upload_ttl_seconds?: unknown }) : {};
  const rows = Array.isArray(source.formats) ? source.formats : [];
  const formats = rows.flatMap((row): FormatSupport[] => {
    if (typeof row !== "object" || row === null) return [];
    const { kind, support } = row as { kind?: unknown; support?: unknown };
    if (typeof kind !== "string" || typeof support !== "string") return [];
    const level = supportLevels.find((known) => known === support);
    return level ? [{ kind, support: level }] : [];
  });
  return {
    formats,
    maxUploadBytes: typeof source.max_upload_bytes === "number" ? source.max_upload_bytes : 0,
    uploadTtlSeconds: typeof source.upload_ttl_seconds === "number" && source.upload_ttl_seconds > 0 ? source.upload_ttl_seconds : 0,
  };
}

