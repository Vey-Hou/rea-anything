"use client";
import Link from "next/link";
import { useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import { fetchJob, retryJob, retryErrorText } from "@/lib/api";
import { exportFilename, toExport, toMarkdown } from "@/lib/export";
import { confidenceText, formatBytes, initialOf } from "@/lib/format";
import { isTerminal, type Job } from "@/lib/types";
import { FindingsView } from "./FindingsView";
import type { MapSelection } from "./EvidenceMap";
import styles from "@/app/local.module.css";

const statuses: Record<string, string> = { queued: "等待分析", running: "分析中", completed: "已完成", failed: "分析失败", budget_exceeded: "达到费用上限", timeout: "分析超时", step_limit: "达到步骤上限", token_limit: "达到 token 上限" };

export function LiveJob({ initial }: { initial: Job }) {
  const router = useRouter();
  const [job, setJob] = useState(initial);
  const [error, setError] = useState("");
  const [retrying, setRetrying] = useState(false);
  const [view, setView] = useState<"map" | "list">("map");
  const [selection, setSelection] = useState<MapSelection>();
  useEffect(() => {
    if (isTerminal(job.status)) return;
    let cancelled = false;
    const timer = window.setInterval(() => {
      fetchJob(job.id).then((next) => { if (!cancelled) { setJob(next); setError(""); } }).catch(() => { if (!cancelled) setError("更新进度失败，正在重连…"); });
    }, 2000);
    return () => { cancelled = true; window.clearInterval(timer); };
  }, [job.id, job.status]);
  const name = job.overview?.app_name ?? job.upload.filename ?? "未命名应用";
  const active = !isTerminal(job.status);
  const selected = selection?.kind === "finding" ? job.findings.filter((item) => item.seq === selection.seq) : selection?.kind === "origin" ? job.findings.filter((item) => selection.seqs.includes(item.seq)) : job.findings;
  async function retry() {
    setRetrying(true); setError("");
    try { const id = await retryJob(job.id); router.push("/jobs/" + id); setJob(await fetchJob(id)); setRetrying(false); }
    catch (failure) { setError(retryErrorText(failure)); setRetrying(false); }
  }
  function download(extension: "json" | "md") {
    const text = extension === "json" ? JSON.stringify(toExport(job), null, 2) : toMarkdown(job);
    const url = URL.createObjectURL(new Blob([text], { type: extension === "json" ? "application/json" : "text/markdown;charset=utf-8" }));
    const link = document.createElement("a"); link.href = url; link.download = exportFilename(job, extension); link.click(); URL.revokeObjectURL(url);
  }
  return <main className={styles.main}>
    <div className={styles.split}><div><h1 className={styles.heading}>{name}</h1><span className={styles.label}>{statuses[job.status] ?? job.status}</span></div>
      <div className={styles.actions}><Link href="/mine" className={styles.button + " " + styles.secondary}>分析记录</Link>
        {isTerminal(job.status) ? <><button type="button" className={styles.button} onClick={() => download("md")}>导出报告</button><button type="button" className={styles.button + " " + styles.secondary} onClick={() => download("json")}>导出 JSON</button></> : null}
      </div>
    </div>
    <div className={styles.meta}><span>{job.upload.kind.toUpperCase()} · {formatBytes(job.upload.size)}</span><span>发现 {job.findings.length} 条</span><span>工具步骤 {job.steps}</span><span>估算费用 ${job.spent_usd.toFixed(4)}</span></div>
    {job.overview?.headline ? <p>{job.overview.headline}</p> : null}
    {job.status === "queued" ? <p className={styles.note}>等待分析{job.queue_position > 0 ? "，队列位置 " + job.queue_position : ""}。请确认已配置 DeepSeek 密钥并启动分析服务。</p> : null}
    {job.status === "running" ? <p className={styles.note} role="status">正在读取程序并整理发现，结果会自动更新。</p> : null}
    {job.error ? <p className={styles.error}>{job.error}</p> : null}
    {error ? <p className={styles.error} role="alert">{error}</p> : null}
    {isTerminal(job.status) && job.status !== "completed" ? <button type="button" className={styles.button} disabled={retrying} onClick={() => void retry()}>{retrying ? "正在重试…" : "重新分析"}</button> : null}
    {job.overview ? <div className={styles.grid}>{[job.overview.structure, job.overview.connections, job.overview.permissions, job.overview.lessons].filter(Boolean).map((lens, index) => <section key={index} className={styles.card}><h2>{lens.title}</h2><p>{lens.body}</p></section>)}</div> : null}
    {job.findings.length > 0 ? <>
      <div className={styles.tabs}><button type="button" className={styles.button + " " + styles.secondary} aria-pressed={view === "map"} onClick={() => setView("map")}>证据图</button><button type="button" className={styles.button + " " + styles.secondary} aria-pressed={view === "list"} onClick={() => setView("list")}>发现列表</button>{selection ? <button type="button" className={styles.button + " " + styles.secondary} onClick={() => setSelection(undefined)}>显示全部</button> : null}</div>
      <FindingsView findings={job.findings} name={name} initial={initialOf(name)} phase={active ? job.status === "queued" ? "queue" : "running" : "idle"} ahead={job.queue_position} settled={!active} label="分析证据" view={view} selection={selection} onSelect={setSelection} />
      <div className={styles.grid}>{selected.map((finding) => <article key={finding.seq} className={styles.card}><span className={styles.label}>{confidenceText(finding.confidence)}</span><h2>{finding.label}</h2><p>{finding.summary}</p>{finding.evidence.map((evidence, index) => <div key={index}><strong>{evidence.source}</strong><pre className={styles.code}>{evidence.detail}</pre></div>)}</article>)}</div>
    </> : null}
    {job.endpoints && job.endpoints.length > 0 ? <section className={styles.panel}><h2>网络地址</h2><ul>{job.endpoints.map((endpoint) => <li key={endpoint.host}>{endpoint.host}{endpoint.ports?.length ? "：" + endpoint.ports.join(", ") : ""}{endpoint.private ? "（内网）" : ""}</li>)}</ul></section> : null}
    {job.report ? <section className={styles.panel}><h2>分析报告</h2><div className={styles.report}>{job.report}</div></section> : null}
    {job.overview?.limitations?.length ? <section className={styles.panel}><h2>分析限制</h2>{job.overview.limitations.map((item, index) => <p key={index} className={styles.note}>{item.detail}</p>)}</section> : null}
    <p className={styles.note}>仅静态读取，不执行上传的程序。AI 结论可能有误，请结合代码证据核对。</p>
  </main>;
}
