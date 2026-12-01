import { describe, expect, it } from "vitest";
import { allClusters, clusterOf, clustersPresent, countTrios, isCategory, trioOf, trios } from "./clusters";
import { categories, type Finding } from "./types";

import { makeFindings } from "./diagram.test-support";

describe("clusters", () => {
  it("give every category exactly one cluster, in one of three groups", () => {
    expect(allClusters.map((cluster) => cluster.category).sort()).toEqual([...categories].sort());
    for (const cluster of allClusters) {
      expect(trios).toContain(cluster.trio);
      expect(cluster.name).not.toBe(cluster.category);
      expect(cluster.name.length).toBeGreaterThan(0);
    }
  });

  it("groups external connections and permission evidence separately", () => {
    for (const category of ["network", "third_party"] as const) expect(trioOf(category)).toBe("out");
    for (const category of ["permission", "signature"] as const) expect(trioOf(category)).toBe("perm");
    expect(clusterOf("risk").notable).toBe(true);
    expect(clusterOf("packer").notable).toBe(true);
  });

  it("keeps notable findings inside the three groups instead of making a fourth", () => {
    const findings = [{ category: "risk" }, { category: "packer" }, { category: "network" }, { category: "permission" }, { category: "identity" }] as Finding[];
    expect(countTrios(findings)).toEqual({ own: 3, out: 1, perm: 1, notable: 2 });
  });

  it("lists only clusters that have findings, in a fixed order, with counts", () => {
    const findings = [{ category: "network" }, { category: "identity" }, { category: "network" }, { category: "signature" }] as Finding[];
    expect(clustersPresent(findings).map((cluster) => [cluster.category, cluster.count])).toEqual([
      ["identity", 1],
      ["network", 2],
      ["signature", 1],
    ]);
    expect(clustersPresent([])).toEqual([]);
  });

  it("ignores a category it does not know rather than failing", () => {
    const findings = [{ category: "made_up" }, { category: "identity" }] as unknown as Finding[];
    expect(isCategory("made_up")).toBe(false);
    expect(clustersPresent(findings).map((cluster) => cluster.category)).toEqual(["identity"]);
    expect(countTrios(findings)).toEqual({ own: 1, out: 0, perm: 0, notable: 0 });
  });

  it.each([0, 1, 40, 200])("accounts for all %i findings", (count) => {
    const findings = makeFindings(count);
    const counted = countTrios(findings);
    expect(clustersPresent(findings).reduce((sum, cluster) => sum + cluster.count, 0)).toBe(count);
    expect(counted.own + counted.out + counted.perm).toBe(count);
  });
});
