import { categories, type Finding } from "./types";

export function makeFindings(count: number): Finding[] {
  return Array.from({ length: count }, (_, index) => ({
    seq: index + 1,
    category: categories[index % categories.length] ?? "identity",
    label: `发现 ${index + 1}`,
    summary: `本地合成证据 ${index + 1}`,
    confidence: index % 3 === 0 ? "inferred" : "observed",
    time: "2026-12-01T00:00:00Z",
    evidence: [{
      source: `文件 ${index % 24}`,
      detail: "用于验证报告呈现",
      origin: { kind: "file", key: index % 24 === 0 ? "AndroidManifest.xml" : `data/source-${index % 24}.bin` },
    }],
  }));
}
