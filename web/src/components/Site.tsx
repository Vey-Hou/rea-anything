import Link from "next/link";
import type { ReactNode } from "react";
import styles from "./site.module.css";

export function Logo() {
  return (
    <Link href="/" className={styles.logo} aria-label="rea anything 首页">
      rea
      <span className={styles.logoDot} aria-hidden="true" />
    </Link>
  );
}

export function Header({ children }: { children?: ReactNode }) {
  return (
    <div className={styles.bar}>
      <header className={styles.header}>
        <Logo />
        {children}
      </header>
    </div>
  );
}

const navItems = [
  { key: "upload", href: "/", label: "上传应用" },
  { key: "mine", href: "/mine", label: "分析记录" },
  { key: "formats", href: "/formats", label: "支持格式" },
] as const;

export type NavKey = (typeof navItems)[number]["key"];

export function SiteNav({ current }: { current?: NavKey | undefined }) {
  return (
    <nav className={styles.nav} aria-label="主导航">
      {navItems.map((item) => (
        <Link key={item.key} className={styles.navLink} href={item.href} aria-current={item.key === current ? "page" : undefined}>
          {item.label}
        </Link>
      ))}
    </nav>
  );
}

export function Footer({ width, children }: { width: number; children: ReactNode }) {
  return (
    <footer className={styles.footer} style={{ maxWidth: width }}>
      {children}
    </footer>
  );
}


export { styles as siteStyles };
