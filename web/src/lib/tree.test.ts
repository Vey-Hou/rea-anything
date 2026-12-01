import { readdirSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { checkName, hasCheckName, originLabel, originTitle } from "./origin-names";
import { buildTree } from "./tree";
import type { Finding } from "./types";

const profiles = fileURLToPath(new URL("../../../runner/profiles/", import.meta.url));

import { makeFindings } from "./diagram.test-support";

function findingsOf(name: string): Finding[] {
  return makeFindings(name === "apk-level" ? 19 : 60);
}

function allowedTools(): string[] {
  const tools = new Set<string>();
  for (const kind of readdirSync(profiles)) {
    const lines = readFileSync(`${profiles}${kind}/tools.patch.yml`, "utf8").split("\n");
    const flag = lines.findIndex((line) => line.trim() === "- -allow");
    expect(flag, kind).toBeGreaterThan(-1);
    for (const tool of (lines[flag + 1] ?? "").replace(/^\s*-\s*/, "").split(",")) tools.add(tool.trim());
  }
  return [...tools].sort();
}

describe("origin names", () => {
  it("has a name for every tool a profile allows", () => {
    const tools = allowedTools();
    expect(tools.length).toBeGreaterThan(30);
    expect(tools.filter((tool) => !hasCheckName(tool))).toEqual([]);
  });

  it("shortens classes and files, names checks, and shows an unknown check as it is", () => {
    expect(originLabel({ kind: "class", key: "org.woheller69.level.orientation.OrientationProvider" })).toBe("OrientationProvider");
    expect(originLabel({ kind: "class", key: "a.b.Outer$Inner" })).toBe("Inner");
    expect(originLabel({ kind: "class", key: "AppDelegate" })).toBe("AppDelegate");
    expect(originLabel({ kind: "file", key: "Payload/iSH.app/Info.plist" })).toBe("Info.plist");
    expect(originLabel({ kind: "file", key: "主程序" })).toBe("主程序");
    expect(originLabel({ kind: "function", key: "0x14001dbc0" })).toBe("0x14001dbc0");
    expect(originLabel({ kind: "check", key: "inspect_binary_hardening" })).toBe("加固检查");
    expect(originLabel({ kind: "check", key: "some_new_tool" })).toBe("some_new_tool");
    expect(originLabel({ kind: "other", key: "其他" })).toBe("其他");
    expect(checkName("write_overview")).toBe("整理概览");
    expect(originTitle({ kind: "class", key: "a.b.Level" })).toBe("类 · a.b.Level");
  });
});

describe("tree", () => {
  it("groups findings by group, then cluster, in a fixed order, keeping arrival order inside a cluster", () => {
    const findings = findingsOf("apk-level");
    const tree = buildTree(findings);
    expect(tree.total).toBe(19);
    expect(tree.groups.map((group) => group.trio)).toEqual(["own", "out", "perm"]);
    expect(tree.groups.reduce((sum, group) => sum + group.count, 0)).toBe(19);
    for (const group of tree.groups) {
      expect(group.clusters.reduce((sum, cluster) => sum + cluster.count, 0)).toBe(group.count);
      for (const cluster of group.clusters) {
        expect(cluster.findings).toHaveLength(cluster.count);
        const seqs = cluster.findings.map((finding) => finding.seq);
        expect(seqs).toEqual([...seqs].sort((a, b) => a - b));
      }
    }
    const listed = tree.groups.flatMap((group) => group.clusters.flatMap((cluster) => cluster.findings.map((finding) => finding.seq)));
    expect([...listed].sort((a, b) => a - b)).toEqual(findings.map((finding) => finding.seq));
  });

  it("gives every row its label and where its evidence came from, once each", () => {
    const tree = buildTree(findingsOf("ipa-ish"));
    for (const group of tree.groups) {
      for (const cluster of group.clusters) {
        for (const finding of cluster.findings) {
          expect(finding.label.length).toBeGreaterThan(0);
          expect(finding.sources.length).toBeGreaterThan(0);
          expect(new Set(finding.sources.map((source) => source.id)).size).toBe(finding.sources.length);
          for (const source of finding.sources) expect(source.label.length).toBeGreaterThan(0);
        }
      }
    }
  });

  it("leaves out empty groups and clusters, and counts the notable ones apart", () => {
    const tree = buildTree(findingsOf("zip-cicada-failed"));
    expect(tree.notable).toBeGreaterThan(0);
    for (const group of tree.groups) {
      expect(group.count).toBeGreaterThan(0);
      for (const cluster of group.clusters) expect(cluster.count).toBeGreaterThan(0);
    }
    expect(buildTree([])).toEqual({ total: 0, notable: 0, groups: [] });
  });

  it("copes with a finding stored before origins and with a category it does not know", () => {
    const [first, second] = findingsOf("apk-level");
    const old = { ...first, evidence: [{ source: "anything" }] } as Finding;
    const odd = { ...second, category: "made_up" } as unknown as Finding;
    const tree = buildTree([old, odd]);
    expect(tree.total).toBe(1);
    expect(tree.groups[0]?.clusters[0]?.findings[0]?.sources).toEqual([{ id: "other:其他", label: "其他", title: "认不出具体出处的证据" }]);
  });

  it.each([0, 1, 40, 200])("keeps all %i findings", (count) => {
    expect(buildTree(makeFindings(count)).total).toBe(count);
  });
});
