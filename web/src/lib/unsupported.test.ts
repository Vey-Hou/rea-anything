import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError, retryErrorText, retryJob, uploadErrorText, uploadFile } from "./api";
import { kindName, unsupportedText } from "./format";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("unsupportedText", () => {
  it("names a recognized type and what is accepted", () => {
    expect(unsupportedText("pe")).toBe("检测到 Windows 可执行文件（EXE / DLL），暂不支持分析。请更换其它格式上传。");
  });

  it("tells the uploader what to bring instead of an app bundle", () => {
    const text = unsupportedText("aab");
    expect(text).toContain("Android App Bundle（AAB）");
    expect(text).toContain("请上传生成的 APK");
    expect(text).not.toContain("目前支持");
    expect(text.split("。").filter(Boolean)).toHaveLength(2);
  });

  it("tells the uploader when the server has no room, without blaming the file", () => {
    const text = uploadErrorText(new ApiError(507, "storage is nearly full; try again later"));
    expect(text).toContain("存储空间不足");
    expect(text).not.toContain("文件太大");
  });

  it("retries a job and explains why a retry was refused", async () => {
    vi.stubGlobal("fetch", vi.fn(async (input: string, init?: RequestInit) => Response.json({ job_id: `${init?.method} ${input}` }, { status: 201 })));
    expect(await retryJob("a/b")).toBe("POST /api/jobs/a%2Fb/retry");
    const sent: (HeadersInit | undefined)[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_input: string, init?: RequestInit) => {
      sent.push(init?.headers);
      return Response.json({ job_id: "next" }, { status: 201 });
    }));
    expect(await retryJob("j")).toBe("next");
    expect(sent[0]).toBeUndefined();
    expect(retryErrorText(new ApiError(410, "the original file has been deleted; upload it again"))).toContain("请重新上传");
    expect(retryErrorText(new ApiError(429, "daily limit reached"))).toContain("本机任务限制");
    expect(retryErrorText(new TypeError("offline"))).toContain("检查网络");
  });

  it("says so when the type is unknown", () => {
    expect(unsupportedText(undefined)).toBe("无法识别文件类型。仅支持编译后的程序与安装包。");
  });

  it("falls back to the raw kind for a type the page does not know yet", () => {
    expect(kindName("wasm")).toBe("WASM");
  });
});

describe("upload rejection", () => {
  it("carries the server's verdict into the message", async () => {
    const body = { error: "pe files are recognized", kind: "pe", supported: ["apk", 7] };
    vi.stubGlobal("fetch", vi.fn(async () => Response.json(body, { status: 415 })));
    const failure = await uploadFile(new File(["MZ"], "setup.exe")).catch((error: unknown) => error);
    expect(uploadErrorText(failure)).toContain("Windows 可执行文件");
    expect(uploadErrorText(failure)).not.toContain("目前支持");
  });
});
