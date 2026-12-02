import { categoryName, confidenceText, formatBytes, kindName, limitationName, reportLimitations } from "./format";
import { endpointAddress, endpointVia } from "./endpoints";
import { categories, type Endpoint, type Finding, type Job, type Lens } from "./types";

export const exportDisclaimer = "由 rea anything 静态分析自动生成，可能有遗漏或错误，仅供学习与安全研究参考。";

export interface ExportedJob {
  generator: string;
  disclaimer: string;
  id: string;
  status: string;
  created_at: string;
  finished_at?: string;
  steps: number;
  redactions: number;
  upload: { sha256: string; kind: string; size: number; filename?: string };
  overview?: Job["overview"];
  findings: Finding[];
  endpoints?: Endpoint[];
  report?: string;
}

export function toExport(job: Job): ExportedJob {
  const exported: ExportedJob = {
    generator: "rea anything",
    disclaimer: exportDisclaimer,
    id: job.id,
    status: job.status,
    created_at: job.created_at,
    steps: job.steps,
    redactions: job.redactions,
    upload: { sha256: job.upload.sha256, kind: job.upload.kind, size: job.upload.size },
    findings: job.findings,
  };
  if (job.finished_at) exported.finished_at = job.finished_at;
  if (job.mine && job.upload.filename) exported.upload.filename = job.upload.filename;
  if (job.overview) exported.overview = job.overview;
  if (job.endpoints) exported.endpoints = job.endpoints;
  if (job.report) exported.report = job.report;
  return exported;
}

function inline(text: string): string {
  return text.replace(/\s+/g, " ").trim();
}

function code(text: string): string {
  return `\`${inline(text).replaceAll("`", "'")}\``;
}

function lens(heading: string, value: Lens | undefined): string[] {
  if (!value || (value.title === "" && value.body === "")) return [];
  return [`### ${heading}：${inline(value.title)}`, "", inline(value.body), ""];
}

function endpointLine(endpoint: Endpoint): string {
  const notes = [endpointVia(endpoint), endpoint.private ? "内网" : "", endpoint.confidence === "observed" ? "代码中存在请求" : "仅字符串", `见发现 ${endpoint.findings.map((seq) => `#${seq}`).join("、")}`];
  return `- ${code(endpointAddress(endpoint))}（${notes.filter((note) => note !== "").join("；")}）`;
}

function findingLines(finding: Finding): string[] {
  const lines = [`- **${inline(finding.label)}**（${confidenceText(finding.confidence)}）：${inline(finding.summary)}`];
  for (const evidence of finding.evidence) {
    lines.push(`  - 依据 ${code(evidence.source)}${evidence.detail ? `：${inline(evidence.detail)}` : ""}`);
  }
  return lines;
}

export function toMarkdown(job: Job): string {
  const name = job.overview?.app_name || (job.mine ? job.upload.filename : undefined) || "未命名应用";
  const lines: string[] = [`# ${inline(name)}`, ""];
  if (job.overview?.headline) lines.push(`> ${inline(job.overview.headline)}`, "");
  lines.push(
    `- 类型：${kindName(job.upload.kind)}，${formatBytes(job.upload.size)}`,
    `- SHA-256：${code(job.upload.sha256)}`,
    `- 分析时间：${job.finished_at ?? job.created_at}`,
    `- 发现：${job.findings.length} 条${job.redactions > 0 ? `，已隐去 ${job.redactions} 处敏感信息` : ""}`,
    "",
    `_${exportDisclaimer}_`,
    "",
  );
  const limitations = reportLimitations(job.status, job.overview?.limitations);
  if (limitations.length > 0) {
    lines.push("## 结果有限", "");
    for (const limitation of limitations) lines.push(`- ${limitationName(limitation.kind)}：${inline(limitation.detail)}`);
    lines.push("", "未检出不代表不存在。", "");
  }
  if (job.overview) {
    lines.push("## 概览", "", ...lens("结构", job.overview.structure), ...lens("连接", job.overview.connections), ...lens("权限", job.overview.permissions), ...lens("亮点", job.overview.lessons));
  }
  if (job.endpoints && job.endpoints.length > 0) {
    lines.push("## 外联地址", "", ...job.endpoints.map(endpointLine), "", "提取自发现原文；静态分析无法获取 DNS 解析结果。", "");
  }
  lines.push("## 发现", "");
  for (const category of categories) {
    const group = job.findings.filter((finding) => finding.category === category);
    if (group.length === 0) continue;
    lines.push(`### ${categoryName(category)}`, "");
    for (const finding of group) lines.push(...findingLines(finding));
    lines.push("");
  }
  if (job.findings.length === 0) lines.push("没有发现。", "");
  if (job.report) lines.push("## 完整报告", "", job.report.trim(), "");
  return `${lines.join("\n").trimEnd()}\n`;
}

export function exportFilename(job: Job, extension: "json" | "md"): string {
  return `rea-${job.id.replace(/[^a-zA-Z0-9]/g, "").slice(0, 12) || "report"}.${extension}`;
}
