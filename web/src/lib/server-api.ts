import { cookies } from "next/headers";
import { parseFormats, type FormatSupport } from "./formats";
import type { Job } from "./types";

const apiOrigin = process.env.API_ORIGIN ?? "http://127.0.0.1:8080";

export async function loadJob(id: string): Promise<Job | undefined> {
  const token = (await cookies()).get("rea_owner")?.value;
  if (!token) return undefined;
  try {
    const response = await fetch(apiOrigin + "/api/jobs/" + encodeURIComponent(id), { headers: { Authorization: "Bearer " + token }, cache: "no-store" });
    return response.ok ? await response.json() as Job : undefined;
  } catch { return undefined; }
}

export async function loadFormats(): Promise<{ formats: FormatSupport[]; maxUploadBytes: number; uploadTtlSeconds: number }> {
  try {
    const response = await fetch(apiOrigin + "/api/formats", { cache: "no-store" });
    if (response.ok) return parseFormats(await response.json());
  } catch {}
  return { formats: [], maxUploadBytes: 0, uploadTtlSeconds: 0 };
}
