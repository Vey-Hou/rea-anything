import type { Endpoint } from "./types";

export function endpointAddress(endpoint: Endpoint): string {
  return endpoint.kind === "ip" && endpoint.host.includes(":") ? `[${endpoint.host}]` : endpoint.host;
}

export function endpointVia(endpoint: Endpoint): string {
  const schemes = endpoint.schemes ?? [];
  const ports = endpoint.ports ?? [];
  return [...schemes, ...ports.map((port) => `端口 ${port}`)].join(" · ");
}

export function endpointTally(endpoints: Endpoint[]): { total: number; called: number; internal: number } {
  return {
    total: endpoints.length,
    called: endpoints.filter((item) => item.confidence === "observed").length,
    internal: endpoints.filter((item) => item.private === true).length,
  };
}

export function endpointLines(endpoints: Endpoint[]): string {
  return endpoints
    .map((item) => {
      const tags = [item.private ? "内网" : "", item.confidence === "observed" ? "代码中存在请求" : "仅字符串"].filter((tag) => tag !== "");
      const via = endpointVia(item);
      return [endpointAddress(item), via, tags.join("，")].filter((part) => part !== "").join("\t");
    })
    .join("\n");
}
