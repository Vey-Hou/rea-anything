import { describe, expect, it } from "vitest";
import { exportDisclaimer, exportFilename, toExport, toMarkdown } from "./export";
import type { Job } from "./types";

const lensOf = (title: string) => ({ title, body: `${title}的说明。` });

const job: Job = {
  id: "0123456789abcdef0123456789abcdef",
  mine: true,
  taken_down: false,
  key_source: "user",
  upload: { sha256: "ab".repeat(32), filename: "My App.apk", kind: "apk", size: 1536 },
  status: "completed",
  queue_position: 0,
  wait_seconds: 0,
  steps: 12,
  spent_usd: 0.0213,
  created_at: "2026-11-28T10:00:00Z",
  finished_at: "2026-11-28T10:02:00Z",
  redactions: 2,
  overview: {
    app_name: "Level",
    headline: "一个不联网的水平仪。",
    structure: lensOf("两个界面"),
    connections: lensOf("没有联网"),
    permissions: lensOf("只要传感器"),
    lessons: lensOf("小而专"),
    limitations: [{ kind: "obfuscated", detail: "类名被改短，只读懂了一部分。" }],
  },
  findings: [
    { seq: 2, category: "risk", label: "调试残留", summary: "带着一个\n调试接收器。", evidence: [{ source: "a.b.`Debug`", detail: "未在清单里声明" }], confidence: "inferred", time: "t" },
    { seq: 1, category: "identity", label: "Level 3.5", summary: "包名 org.example.level。", evidence: [{ source: "AndroidManifest.xml" }], confidence: "observed", time: "t" },
  ],
  report: "# 报告\n\n正文。\n",
};

function bare(source: Job): Job {
  const copy: Job = { ...source };
  delete copy.overview;
  delete copy.report;
  return copy;
}

describe("toExport", () => {
  it("keeps the result and leaves out what belongs to the session", () => {
    const exported = toExport(job);
    expect(exported).toMatchObject({ generator: "rea anything", disclaimer: exportDisclaimer, id: job.id, status: "completed", steps: 12, redactions: 2 });
    expect(exported.upload).toEqual({ sha256: job.upload.sha256, kind: "apk", size: 1536, filename: "My App.apk" });
    expect(exported.findings).toHaveLength(2);
    const text = JSON.stringify(exported);
    for (const absent of ["key_source", "spent_usd", "queue_position", "mine", "taken_down"]) expect(text, absent).not.toContain(absent);
  });

  it("never carries the file name out of a report someone else is reading", () => {
    const exported = toExport({ ...job, mine: false });
    expect(exported.upload.filename).toBeUndefined();
    expect(toMarkdown(bare({ ...job, mine: false }))).toContain("# 未命名应用");
    expect(toMarkdown({ ...job, mine: false })).not.toContain("My App.apk");
  });
});

describe("toMarkdown", () => {
  const text = toMarkdown(job);

  it("opens with what the app is and where the report came from", () => {
    expect(text.startsWith("# Level\n\n> 一个不联网的水平仪。\n")).toBe(true);
    expect(text).toContain("- 类型：Android 安装包（APK），1.5 KB");
    expect(text).toContain(`- SHA-256：\`${"ab".repeat(32)}\``);
    expect(text).toContain("- 发现：2 条，已隐去 2 处敏感信息");
    expect(text).toContain(exportDisclaimer);
  });

  it("says plainly when the result is limited", () => {
    expect(text).toContain("## 结果有限\n\n- 代码已混淆：类名被改短，只读懂了一部分。");
    expect(text).toContain("未检出不代表不存在。");
    expect(toMarkdown({ ...job, status: "timeout" })).toContain("- 仅覆盖部分代码：");
    expect(toMarkdown({ ...job, overview: { ...job.overview!, limitations: [] } })).not.toContain("## 结果有限");
  });

  it("groups findings by category in the map's order, with their evidence", () => {
    expect(text.indexOf("### 身份")).toBeGreaterThan(0);
    expect(text.indexOf("### 身份")).toBeLessThan(text.indexOf("### 值得注意"));
    expect(text).toContain("- **调试残留**（推断）：带着一个 调试接收器。\n  - 依据 `a.b.'Debug'`：未在清单里声明");
    expect(text).toContain("  - 依据 `AndroidManifest.xml`\n");
    expect(text).not.toContain("### 网络");
  });

  it("includes the four views and the full report, and ends with one newline", () => {
    expect(text).toContain("### 结构：两个界面\n\n两个界面的说明。");
    expect(text).toContain("### 亮点：小而专");
    expect(text).toContain("## 完整报告\n\n# 报告\n\n正文。\n");
    expect(text.endsWith("正文。\n")).toBe(true);
    expect(toMarkdown(bare({ ...job, findings: [] }))).toContain("没有发现。");
  });
});

describe("exportFilename", () => {
  it("lists where the app connects, including internal addresses, before the findings", () => {
    const endpoints: Job["endpoints"] = [
      { host: "api.vendor.com", kind: "domain", schemes: ["https"], ports: [8443], confidence: "observed", findings: [1, 2] },
      { host: "10.0.0.5", kind: "ip", private: true, confidence: "inferred", findings: [2] },
    ];
    const markdown = toMarkdown({ ...job, endpoints });
    expect(markdown).toContain("## 外联地址\n\n- `api.vendor.com`（https · 端口 8443；代码中存在请求；见发现 #1、#2）\n- `10.0.0.5`（内网；仅字符串；见发现 #2）");
    expect(markdown.indexOf("## 外联地址")).toBeLessThan(markdown.indexOf("## 发现"));
    expect(toExport({ ...job, endpoints }).endpoints).toEqual(endpoints);
    expect(toMarkdown(job)).not.toContain("外联地址");
  });

  it("is short, safe and carries the right extension", () => {
    expect(exportFilename(job, "md")).toBe("rea-0123456789ab.md");
    expect(exportFilename({ ...job, id: "../../etc/passwd" }, "json")).toBe("rea-etcpasswd.json");
    expect(exportFilename({ ...job, id: "///" }, "json")).toBe("rea-report.json");
  });
});
