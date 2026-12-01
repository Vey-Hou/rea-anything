import { describe, expect, it } from "vitest";
import { designWidthFor, layoutEvidence, maxOrigins, otherOriginId, type Box, type EvidenceLayout } from "./evidence-layout";
import type { Finding } from "./types";

import { makeFindings } from "./diagram.test-support";

const fixtures = [5, 19, 20, 40, 60, 200].map((count) => ({ name: `synth-findings-${count}`, findings: makeFindings(count) }));

function findingsOf(name: string): Finding[] {
  const count = Number(name.replace("synth-findings-", ""));
  return makeFindings(Number.isFinite(count) ? count : name === "apk-level" ? 19 : 60);
}

function overlap(a: Box, b: Box): boolean {
  return Math.min(a.x + a.width, b.x + b.width) - Math.max(a.x, b.x) > 0.5 && Math.min(a.y + a.height, b.y + b.height) - Math.max(a.y, b.y) > 0.5;
}

function collisions(layout: EvidenceLayout): string[] {
  const boxes = [
    { name: "center", box: layout.center },
    ...layout.findings.map((finding) => ({ name: `finding ${finding.seq} ${finding.label}`, box: finding.box })),
    ...layout.origins.map((origin) => ({ name: `origin ${origin.label}`, box: origin.box })),
  ];
  const found: string[] = [];
  for (let first = 0; first < boxes.length; first += 1) {
    for (let second = first + 1; second < boxes.length; second += 1) {
      const a = boxes[first];
      const b = boxes[second];
      if (a && b && overlap(a.box, b.box)) found.push(`${a.name} × ${b.name}`);
    }
  }
  return found;
}

function outside(layout: EvidenceLayout): string[] {
  const boxes = [...layout.findings.map((finding) => finding.box), ...layout.origins.map((origin) => origin.box)];
  return boxes.filter((box) => box.x < 0 || box.y < 0 || box.x + box.width > layout.width || box.y + box.height > layout.height).map((box) => JSON.stringify(box));
}

function relative(layout: EvidenceLayout): Map<number, string> {
  const cx = layout.center.x + layout.center.width / 2;
  const cy = layout.center.y + layout.center.height / 2;
  return new Map(layout.findings.map((finding) => [finding.seq, `${(finding.x - cx).toFixed(1)},${(finding.y - cy).toFixed(1)},${finding.box.width.toFixed(1)},${finding.box.height}`]));
}

function relativeOrigins(layout: EvidenceLayout): Map<string, string> {
  const cx = layout.center.x + layout.center.width / 2;
  const cy = layout.center.y + layout.center.height / 2;
  return new Map(layout.origins.map((origin) => [origin.id, `${(origin.x - cx).toFixed(1)},${(origin.y - cy).toFixed(1)}`]));
}

describe("evidence layout", () => {
  it.each(fixtures.map((fixture) => fixture.name))("%s: nothing overlaps, nothing leaves the canvas, every label is whole", (name) => {
    const findings = findingsOf(name);
    for (const settled of [false, true]) {
      for (const width of [1000, 1200, 1400]) {
        const layout = layoutEvidence(findings, { settled, width });
        expect(collisions(layout), `${width}`).toEqual([]);
        expect(outside(layout), `${width}`).toEqual([]);
        expect(layout.findings.map((finding) => finding.label)).toEqual(findings.map((finding) => finding.label));
        expect(layout.width).toBe(width);
        expect(layout.height).toBeGreaterThanOrEqual(800);
      }
    }
  });

  it.each([5, 19, 20, 40, 60, 200])("lays out %i findings without a collision", (count) => {
    const findings = count === 19 ? findingsOf("apk-level") : findingsOf(`synth-findings-${count}`);
    expect(findings).toHaveLength(count);
    const layout = layoutEvidence(findings);
    expect(layout.findings).toHaveLength(count);
    expect(collisions(layout)).toEqual([]);
    expect(outside(layout)).toEqual([]);
  });

  it("stays at the design size up to forty findings and only grows taller beyond what fits", () => {
    expect(layoutEvidence(findingsOf("synth-findings-40")).height).toBe(800);
    expect(layoutEvidence(findingsOf("apk-level")).height).toBe(800);
    expect(layoutEvidence(findingsOf("synth-findings-60")).height).toBeLessThan(1100);
  });

  it.each(["apk-level", "ipa-ish", "synth-findings-60", "dotnet-paket"])("%s: adding a finding never moves the ones already placed", (name) => {
    const findings = findingsOf(name);
    let previous = layoutEvidence([]);
    for (let count = 1; count <= findings.length; count += 1) {
      const current = layoutEvidence(findings.slice(0, count));
      const before = relative(previous);
      const after = relative(current);
      for (const [seq, position] of before) expect(after.get(seq), `finding ${seq} at ${count}`).toBe(position);
      const originsBefore = relativeOrigins(previous);
      const originsAfter = relativeOrigins(current);
      for (const [id, position] of originsBefore) expect(originsAfter.get(id), `origin ${id} at ${count}`).toBe(position);
      previous = current;
    }
  });

  it("shows an origin only once a placed finding cites it, and links each finding to what it cites", () => {
    const findings = findingsOf("apk-level");
    const one = layoutEvidence(findings.slice(0, 1));
    expect(one.origins.map((origin) => origin.key)).toEqual(["AndroidManifest.xml"]);
    const all = layoutEvidence(findings);
    const ids = new Set(all.origins.map((origin) => origin.id));
    for (const finding of all.findings) {
      expect(finding.origins.length).toBeGreaterThan(0);
      for (const id of finding.origins) expect(ids.has(id)).toBe(true);
    }
    expect(all.links).toHaveLength(all.findings.reduce((sum, finding) => sum + finding.origins.length, 0));
    expect(all.spokes).toHaveLength(all.origins.length);
    for (const link of all.links) expect(link.path).toMatch(/^M [\d.]+ [\d.]+ Q [\d.]+ [\d.]+ [\d.]+ [\d.]+$/);
  });

  it.each(fixtures.map((fixture) => fixture.name))("%s: no link passes behind the centre square", (name) => {
    const layout = layoutEvidence(findingsOf(name));
    const box = layout.center;
    for (const link of layout.links) {
      const [x0, y0, cx, cy, x1, y1] = (link.path.match(/-?[\d.]+/g) ?? []).map(Number) as [number, number, number, number, number, number];
      for (let step = 1; step < 20; step += 1) {
        const t = step / 20;
        const x = (1 - t) ** 2 * x0 + 2 * (1 - t) * t * cx + t ** 2 * x1;
        const y = (1 - t) ** 2 * y0 + 2 * (1 - t) * t * cy + t ** 2 * y1;
        const inside = x > box.x && x < box.x + box.width && y > box.y && y < box.y + box.height;
        expect(inside, `finding ${link.seq} → ${link.origin} at t=${t}`).toBe(false);
      }
    }
  });

  it("keeps the inner ring to twelve origins and folds the rest into one", () => {
    const crowded = fixtures.filter((fixture) => new Set(fixture.findings.flatMap((finding) => finding.evidence.map((item) => `${item.origin?.kind}:${item.origin?.key}`))).size > maxOrigins + 1);
    expect(crowded.length).toBeGreaterThan(0);
    for (const fixture of crowded) {
      for (const settled of [false, true]) {
        const layout = layoutEvidence(fixture.findings, { settled });
        const named = layout.origins.filter((origin) => origin.id !== otherOriginId);
        expect(named).toHaveLength(maxOrigins);
        const other = layout.origins.find((origin) => origin.id === otherOriginId);
        expect(other?.count).toBeGreaterThan(0);
        expect(new Set(layout.origins.map((origin) => origin.slot)).size).toBe(layout.origins.length);
      }
    }
  });

  it("once settled, keeps the most cited origins rather than the first seen", () => {
    const findings = findingsOf("apk-cicada-timeout");
    const counts = new Map<string, number>();
    for (const finding of findings) {
      for (const id of new Set(finding.evidence.map((item) => `${item.origin?.kind}:${item.origin?.key}`))) counts.set(id, (counts.get(id) ?? 0) + 1);
    }
    const settled = layoutEvidence(findings, { settled: true });
    const kept = settled.origins.filter((origin) => origin.id !== otherOriginId);
    const fewestKept = Math.min(...kept.map((origin) => origin.count));
    const dropped = [...counts].filter(([id]) => !id.startsWith("other:") && !kept.some((origin) => origin.id === id));
    expect(dropped.length).toBeGreaterThan(0);
    for (const [, count] of dropped) expect(count).toBeLessThanOrEqual(fewestKept);
  });

  it("draws observed and inferred findings differently and marks the notable ones", () => {
    const layout = layoutEvidence(findingsOf("zip-cicada-failed"));
    expect(layout.findings.some((finding) => finding.observed)).toBe(true);
    expect(layout.findings.some((finding) => finding.notable)).toBe(true);
    const inferred = layoutEvidence(findingsOf("apk-level")).findings.filter((finding) => !finding.observed);
    expect(inferred.length).toBeGreaterThan(0);
  });

  it("puts labels on the outside of their dots: left-aligned on the right, right-aligned on the left", () => {
    const layout = layoutEvidence(findingsOf("synth-findings-40"));
    const middle = layout.width / 2;
    for (const finding of layout.findings) {
      if (finding.side === 1) expect(finding.box.x).toBeGreaterThan(finding.x);
      else expect(finding.box.x + finding.box.width).toBeLessThan(finding.x);
      expect(Math.sign(finding.x - middle)).toBe(finding.side);
    }
  });

  it("gives a long label more rows instead of cutting it", () => {
    const long = "这是一条特别长的发现标题".repeat(6);
    const findings = [{ ...findingsOf("apk-level")[0], seq: 1, label: long }, ...findingsOf("apk-level").slice(1, 6)] as Finding[];
    const layout = layoutEvidence(findings);
    const placed = layout.findings.find((finding) => finding.seq === 1);
    expect(placed?.label).toBe(long);
    expect(placed?.box.height).toBeGreaterThan(26);
    expect(collisions(layout)).toEqual([]);
    expect(outside(layout)).toEqual([]);
  });

  it("works at any width by clamping to the range it was drawn for", () => {
    expect(designWidthFor(640)).toBe(1000);
    expect(designWidthFor(1111.4)).toBe(1111);
    expect(designWidthFor(2400)).toBe(1400);
    expect(designWidthFor(Number.NaN)).toBe(1200);
    expect(layoutEvidence(findingsOf("apk-level"), { width: 300 }).width).toBe(1000);
    expect(layoutEvidence(findingsOf("apk-level")).width).toBe(1200);
  });

  it("is deterministic and survives findings it cannot place", () => {
    const findings = findingsOf("ipa-ish");
    expect(layoutEvidence(findings)).toEqual(layoutEvidence(findings));
    const odd = [{ ...findings[0], category: "made_up" }, ...findings.slice(1, 3)] as unknown as Finding[];
    expect(layoutEvidence(odd).findings).toHaveLength(2);
    expect(layoutEvidence([]).findings).toEqual([]);
    const bare = [{ ...findings[0], evidence: [{ source: "no origin stored" }] }] as Finding[];
    expect(layoutEvidence(bare).origins.map((origin) => origin.id)).toEqual([otherOriginId]);
  });
});
