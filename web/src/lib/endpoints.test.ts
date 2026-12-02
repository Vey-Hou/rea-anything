import { describe, expect, it } from "vitest";
import { endpointAddress, endpointLines, endpointTally, endpointVia } from "./endpoints";
import type { Endpoint } from "./types";

const list: Endpoint[] = [
  { host: "api.vendor.com", kind: "domain", schemes: ["https"], ports: [8443], confidence: "observed", findings: [1, 3] },
  { host: "2001:db8::1", kind: "ip", schemes: ["wss"], confidence: "inferred", findings: [2] },
  { host: "10.0.0.5", kind: "ip", private: true, confidence: "speculative", findings: [4] },
];

describe("endpoints", () => {
  it("brackets IPv6 addresses and leaves others as they are", () => {
    expect(list.map(endpointAddress)).toEqual(["api.vendor.com", "[2001:db8::1]", "10.0.0.5"]);
  });

  it("says how each one is reached", () => {
    expect(list.map(endpointVia)).toEqual(["https · 端口 8443", "wss", ""]);
  });

  it("counts addresses, seen requests and internal ones", () => {
    expect(endpointTally(list)).toEqual({ total: 3, called: 1, internal: 1 });
  });

  it("copies one address per line", () => {
    expect(endpointLines(list).split("\n")).toEqual(["api.vendor.com\thttps · 端口 8443\t代码中存在请求", "[2001:db8::1]\twss\t仅字符串", "10.0.0.5\t内网，仅字符串"]);
  });
});
