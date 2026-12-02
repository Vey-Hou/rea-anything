import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

requests = []
auxiliary_requests = []


class Model(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        assert self.path == "/v1/chat/completions"
        assert self.headers["Authorization"] == "Bearer local-protocol-check"
        assert body["model"] == "deepseek-flash"
        if body.get("tools"):
            requests.append(body)
        else:
            auxiliary_requests.append(body)
        for message in body["messages"]:
            if message["role"] == "assistant" and message.get("tool_calls"):
                assert message.get("reasoning_content"), "thinking content lost before tool continuation"
        tools = [item["function"]["name"] for item in body.get("tools", [])]
        if tools and not any(item["role"] == "tool" for item in body["messages"]):
            name = next(name for name in tools if name.endswith("emit_finding"))
            finding = {
                "category": "identity", "label": "本地协议验证",
                "summary": "模拟接口完成了一次工具调用。",
                "confidence": "observed",
                "evidence": [{"source": "protocol-test", "detail": "仅为合成测试数据"}],
            }
            delta = {"role": "assistant", "reasoning_content": "本地协议思考", "tool_calls": [{
                "index": 0, "id": "call_local_check", "type": "function",
                "function": {"name": name, "arguments": json.dumps(finding, ensure_ascii=False)},
            }]}
            reason = "tool_calls"
        else:
            delta = {"role": "assistant", "content": "本地协议验证完成。"}
            reason = "stop"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for choice, usage in [
            ({"index": 0, "delta": delta, "finish_reason": None}, None),
            ({"index": 0, "delta": {}, "finish_reason": reason},
             {"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120, "prompt_cache_hit_tokens": 0}),
        ]:
            chunk = {"id": "local-check", "object": "chat.completion.chunk", "created": 1,
                     "model": "deepseek-flash", "choices": [choice]}
            if usage:
                chunk["usage"] = usage
            self.wfile.write(("data: " + json.dumps(chunk, ensure_ascii=False) + "\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


def main():
    server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        with tempfile.TemporaryDirectory(prefix="rea-protocol-") as temporary:
            root = Path(temporary)
            root.chmod(0o755)
            (root / "out").mkdir(mode=0o777)
            (root / "out").chmod(0o777)
            patch = root / "model.yml"
            patch.write_text(
                "- id: llm-pi-ai\n  config:\n    providers:\n      deepseek:\n"
                f"        baseURL: http://127.0.0.1:{server.server_port}/v1\n", encoding="utf-8")
            command = [
                "docker", "run", "--rm", "--name", root.name, "--network", "host", "--read-only", "--cap-drop", "ALL",
                "--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "64",
                "--tmpfs", "/tmp:mode=1777", "--tmpfs", "/home/runner:mode=1777",
                "-v", f"{root / 'out'}:/out", "-v", f"{patch}:/model.yml:ro",
                "-e", "DEEPSEEK_API_KEY=local-protocol-check", "--entrypoint", "dsh",
                os.environ.get("REA_RUNNER_IMAGE", "rea-runner"),
                "--profile", "headless", "--patch", "/etc/runner/dsh.patch.yml",
                "--patch", "/model.yml", "--json", "Complete the local protocol check.",
            ]
            try:
                result = subprocess.run(command, text=True, capture_output=True, timeout=45)
            finally:
                subprocess.run(["docker", "rm", "-f", root.name], capture_output=True, timeout=10)
            if result.returncode:
                raise RuntimeError(result.stderr + result.stdout)
            findings = [json.loads(line) for line in (root / "out/findings.jsonl").read_text().splitlines()]
            assert len(findings) == 1 and findings[0]["label"] == "本地协议验证", findings
            assert len(requests) >= 2, len(requests)
            assert not auxiliary_requests, "unmetered auxiliary model request"
            print("Protocol check passed: official model config, streaming response, tool call and tool result.")
    finally:
        server.shutdown()


if __name__ == "__main__":
    main()
