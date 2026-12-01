"use client";
import Link from "next/link";
import { useEffect, useState } from "react";
import { deleteJob, fetchMine } from "@/lib/api";
import { formatBytes, formatDate } from "@/lib/format";
import type { Listing } from "@/lib/types";
import styles from "@/app/local.module.css";

const statuses: Record<string, string> = { queued: "等待分析", running: "分析中", completed: "已完成", failed: "失败", budget_exceeded: "达到费用上限", timeout: "超时", step_limit: "达到步骤上限", token_limit: "达到 token 上限" };
export function MineList() {
  const [items, setItems] = useState<Listing[]>();
  const [error, setError] = useState("");
  useEffect(() => {
    let cancelled = false;
    fetchMine().then((value) => { if (!cancelled) setItems(value); }).catch(() => { if (!cancelled) setError("任务列表加载失败，请刷新重试。"); });
    return () => { cancelled = true; };
  }, []);
  async function remove(item: Listing) {
    if (!window.confirm("删除“" + (item.app_name ?? "未命名应用") + "”的分析记录？")) return;
    try { await deleteJob(item.id); setItems((current) => current?.filter((other) => other.id !== item.id)); }
    catch { setError("删除失败，请稍后重试。"); }
  }
  return <main className={styles.main}>
    <div className={styles.split}><h1 className={styles.heading}>分析记录</h1><Link href="/" className={styles.button}>上传应用</Link></div>
    {error ? <p role="alert" className={styles.error}>{error}</p> : null}
    {!items && !error ? <p className={styles.note}>正在加载…</p> : null}
    {items?.length === 0 ? <p className={styles.note}>暂无分析记录。</p> : null}
    <div className={styles.grid}>{items?.map((item) => <article key={item.id} className={styles.card}>
      <div className={styles.split}><h2><Link href={"/jobs/" + item.id}>{item.app_name ?? "未命名应用"}</Link></h2><span className={styles.label}>{statuses[item.status] ?? item.status}</span></div>
      <p className={styles.note}>{item.headline ?? item.error ?? "打开任务查看进度与报告。"}</p>
      <div className={styles.meta}><span>{item.kind.toUpperCase()} · {formatBytes(item.size)}</span><span>{formatDate(item.created_at)}</span></div>
      {item.status !== "running" ? <button type="button" className={styles.button + " " + styles.secondary} onClick={() => void remove(item)}>删除记录</button> : null}
    </article>)}</div>
  </main>;
}
