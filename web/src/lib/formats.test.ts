import { describe, expect, it } from "vitest";
import { acceptedText, advisedKinds, describedKinds, kindName, supportLabel, supportNote, waitText } from "./format";
import { parseFormats } from "./formats";

const published: Record<string, "full" | "metadata" | "unsupported"> = {
  apk: "full", xapk: "full", apks: "full", ipa: "full", jar: "full", war: "full", electron: "full", asar: "full",
  zip: "full", tar: "full", gzip: "full", xz: "full", elf: "full", appimage: "full", deb: "full", rpm: "full",
  pe: "full", macho: "full", pkg: "full", dmg: "full", msi: "full", "7z": "full", nsis: "full", inno: "full",
  dotnet: "metadata", netbundle: "metadata",
  aab: "unsupported", 
};

describe("the formats page", () => {
  it("has a name and something specific to say about every kind at its published level", () => {
    for (const [kind, support] of Object.entries(published)) {
      expect(kindName(kind), kind).not.toBe(kind.toUpperCase());
      const note = supportNote(kind, support);
      expect(note.length, kind).toBeGreaterThan(8);
      expect(note, kind).not.toBe("可识别该格式，但暂不支持分析");
    }
  });

  it("describes exactly the kinds that can be analyzed and advises on exactly those that cannot", () => {
    const analyzed = Object.keys(published).filter((kind) => published[kind] !== "unsupported").sort();
    const declined = Object.keys(published).filter((kind) => published[kind] === "unsupported").sort();
    expect(describedKinds().sort()).toEqual(analyzed);
    expect(advisedKinds().sort()).toEqual(declined);
  });

  it("is honest about the limits of each level", () => {
    expect(supportLabel("metadata")).toBe("仅元数据");
    expect(supportNote("dotnet", "metadata")).toContain("不反编译");
    expect(supportNote("ipa", "full")).toContain("加密包仅分析元数据");
    expect(supportNote("pkg", "full")).toContain("不校验签名");
    expect(supportNote("apk", "unsupported")).toBe("可识别该格式，但暂不支持分析");
  });
});

describe("parseFormats", () => {
  it("keeps well-formed rows and drops everything else", () => {
    const parsed = parseFormats({
      formats: [{ kind: "apk", support: "full" }, { kind: "dotnet", support: "metadata" }, { kind: "x", support: "magic" }, { kind: 5, support: "full" }, null, "apk"],
      max_upload_bytes: 1024,
    });
    expect(parsed).toEqual({ formats: [{ kind: "apk", support: "full" }, { kind: "dotnet", support: "metadata" }], maxUploadBytes: 1024, uploadTtlSeconds: 0 });
    expect(parseFormats(undefined)).toEqual({ formats: [], maxUploadBytes: 0, uploadTtlSeconds: 0 });
    expect(parseFormats({ formats: "all", upload_ttl_seconds: -5 })).toEqual({ formats: [], maxUploadBytes: 0, uploadTtlSeconds: 0 });
    expect(parseFormats({ upload_ttl_seconds: 21600 }).uploadTtlSeconds).toBe(21600);
  });
});

describe("acceptedText with many kinds", () => {
  it("summarizes by platform instead of listing twenty names", () => {
    const text = acceptedText(["apk", "elf", "pe", "macho", "zip", "deb", "ipa", "jar", "dotnet", "pkg"], 100 * 1024 * 1024);
    expect(text).toBe("支持 Android、iOS、Windows 程序、macOS 程序、Linux 程序 等 10 种格式，最大 100 MB");
  });
});

describe("waitText", () => {
  it("rounds to something a person would say and says nothing when there is no estimate", () => {
    expect(waitText(0)).toBe("");
    expect(waitText(-30)).toBe("");
    expect(waitText(Number.NaN)).toBe("");
    expect(waitText(30)).toBe("预计约 1 分钟");
    expect(waitText(120)).toBe("预计约 2 分钟");
    expect(waitText(1500)).toBe("预计约 25 分钟");
    expect(waitText(5400)).toBe("预计约 1.5 小时");
  });
});

