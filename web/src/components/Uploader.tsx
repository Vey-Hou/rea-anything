"use client";
import { useRouter } from "next/navigation";
import { useEffect, useRef, useState, type ChangeEvent, type DragEvent } from "react";
import { defaultMaxUploadBytes, fetchIntake, submitFile, uploadErrorText, type Intake } from "@/lib/api";
import { acceptedText, formatBytes } from "@/lib/format";
import styles from "@/app/local.module.css";

export function Uploader() {
  const router = useRouter();
  const input = useRef<HTMLInputElement>(null);
  const [intake, setIntake] = useState<Intake>();
  const [busy, setBusy] = useState(false);
  const [over, setOver] = useState(false);
  const [progress, setProgress] = useState(0);
  const [error, setError] = useState("");
  useEffect(() => {
    let cancelled = false;
    fetchIntake().then((value) => { if (!cancelled) setIntake(value); }).catch(() => {});
    return () => { cancelled = true; };
  }, []);
  async function start(file: File) {
    if (busy) return;
    const maxBytes = intake?.maxUploadBytes ?? defaultMaxUploadBytes;
    if (file.size > maxBytes) { setError("文件过大，上限为 " + formatBytes(maxBytes) + "。"); return; }
    setBusy(true); setError(""); setProgress(0);
    try {
      const result = await submitFile(file, { onProgress: (sent, total) => setProgress(total > 0 ? Math.round(sent / total * 100) : 0) });
      router.push("/jobs/" + result.jobId);
    } catch (failure) { setError(uploadErrorText(failure)); setBusy(false); }
  }
  function pick(event: ChangeEvent<HTMLInputElement>) {
    const file = event.target.files?.[0]; event.target.value = "";
    if (file) void start(file);
  }
  function drop(event: DragEvent<HTMLDivElement>) {
    event.preventDefault(); setOver(false);
    const file = event.dataTransfer.files[0]; if (file) void start(file);
  }
  return <><div className={styles.drop + (over ? " " + styles.dropOver : "")} onDragOver={(event) => { event.preventDefault(); setOver(true); }} onDragLeave={() => setOver(false)} onDrop={drop} aria-busy={busy}>
    <strong>{busy ? "正在上传 " + progress + "%" : "将程序或安装包拖到这里"}</strong>
    <span className={styles.note}>{intake ? acceptedText(intake.accepted, intake.maxUploadBytes) : "支持 APK、EXE、DLL、ELF、安装包与压缩包"}</span>
    <input ref={input} type="file" onChange={pick} hidden />
    <button type="button" className={styles.button} disabled={busy} onClick={() => input.current?.click()}>{busy ? "上传中…" : "选择文件"}</button>
    {busy ? <progress className={styles.progress} max={100} value={progress} aria-label="上传进度" /> : null}
  </div>{error ? <p className={styles.error} role="alert">{error}</p> : null}</>;
}
