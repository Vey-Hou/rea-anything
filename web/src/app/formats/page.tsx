import type { Metadata } from "next";
import { Header, SiteNav } from "@/components/Site";

import styles from "./formats.module.css";
import { formatBytes, kindName, platformOf, supportNote, type Support } from "@/lib/format";
import type { FormatSupport } from "@/lib/formats";
import { loadFormats } from "@/lib/server-api";

export const metadata: Metadata = { title: "支持的格式" };
export const dynamic = "force-dynamic";

const order: readonly Support[] = ["full", "metadata", "unsupported"];

const headings: Record<Support, string> = {
  full: "完整分析",
  metadata: "仅分析元数据",
  unsupported: "可识别，暂不支持分析",
};

const blurbs: Record<Support, string> = {
  full: "解包、反编译、读清单与代码，生成完整地图。",
  metadata: "读取元数据与结构，给出概览。",
  unsupported: "能认出类型，但暂时不分析；可以换一种形式上传。",
};

function Group({ support, formats }: { support: Support; formats: FormatSupport[] }) {
  if (formats.length === 0) return null;
  return (
    <section className={styles.group}>
      <div className={styles.groupHead}>
        <h2 className={styles.groupTitle}>
          <span className={`${styles.groupDot} ${styles[`groupDot_${support}`]}`} aria-hidden="true" />
          {headings[support]}
          <span className={styles.groupCount}>{formats.length}</span>
        </h2>
        <p className={styles.groupText}>{blurbs[support]}</p>
      </div>
      <ul className={styles.cards}>
        {formats.map((format) => (
          <li key={format.kind} className={styles.card}>
            <span className={styles.cardHead}>
              <span className={styles.cardName}>{kindName(format.kind)}</span>
              <span className={styles.cardPlatform}>{platformOf(format.kind)}</span>
            </span>
            <span className={styles.cardNote}>
              {support === "unsupported" ? <span className={styles.cardLabel}>替代方案</span> : null}
              {supportNote(format.kind, format.support)}
            </span>
          </li>
        ))}
      </ul>
    </section>
  );
}

export default async function FormatsPage() {
  const { formats, maxUploadBytes } = await loadFormats();
  const full = formats.filter((format) => format.support === "full").length;
  return (
    <div>
      <Header>
        <SiteNav />
      </Header>
      <main className={styles.main}>
        <section className={styles.intro}>
          <span className={styles.eyebrow}>支持的格式</span>
          <h1 className={styles.title}>{full > 0 ? `${full} 种格式，拖进来就能看` : "支持的格式"}</h1>
          <p className={styles.lede}>
            按文件内容识别类型，不看扩展名；压缩包、安装器会先解开再找主程序。
            {maxUploadBytes > 0 ? `单个文件最大 ${formatBytes(maxUploadBytes)}。` : ""}
          </p>
        </section>
        {formats.length === 0 ? <p className={styles.lede}>暂无法获取格式列表，请稍后重试。</p> : null}
        {order.map((support) => (
          <Group key={support} support={support} formats={formats.filter((format) => format.support === support)} />
        ))}
        <aside className={styles.aside}>
          <h2 className={styles.asideTitle}>没有列出的格式</h2>
          <p className={styles.asideText}>认不出的文件会在上传时拦下。用其他打包器做的安装程序可能被识别成普通可执行文件，这时只能分析安装器本身。</p>
        </aside>
      </main>
      
    </div>
  );
}
