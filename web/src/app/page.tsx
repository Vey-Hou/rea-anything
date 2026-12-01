import { Header, SiteNav } from "@/components/Site";
import { Uploader } from "@/components/Uploader";
import styles from "./local.module.css";

export default function Home() {
  return <><Header><SiteNav current="upload" /></Header><main className={styles.main}><h1 className={styles.heading}>本地应用分析</h1><p className={styles.note}>上传程序或安装包，使用 DeepSeek 与本地静态分析工具生成报告。结果仅保存在本机。</p><section id="upload" className={styles.panel}><Uploader /></section></main></>;
}
