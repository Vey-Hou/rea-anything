import Link from "next/link";
import styles from "./local.module.css";
export default function NotFound() { return <main className={styles.main}><h1 className={styles.heading}>未找到任务</h1><p className={styles.note}>任务不存在，或当前浏览器没有访问权限。</p><Link href="/" className={styles.button}>返回首页</Link></main>; }
