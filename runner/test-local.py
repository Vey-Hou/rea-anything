import http.cookiejar, io, json, os, pathlib, subprocess, tempfile, threading, time, urllib.error, urllib.request, zipfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ROOT = pathlib.Path(__file__).resolve().parents[1]
TEMP = tempfile.TemporaryDirectory(prefix="rea-local-test-")
RUN = pathlib.Path(TEMP.name)
PREFIX = "rea-local-test-" + str(os.getpid())
server = None
base_url = None
calls = []
jobs = []
auxiliary_calls = []
tool_results = []

def docker(*args):
    result = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=90)
    if result.returncode:
        raise RuntimeError(result.stdout + result.stderr)
    return result.stdout.strip()

class Model(BaseHTTPRequestHandler):
    def log_message(self, *_): pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        for message in body["messages"]:
            if message["role"] == "assistant" and message.get("tool_calls"):
                assert message.get("reasoning_content"), "thinking content lost before tool continuation"
        tools = {item["function"]["name"]: item["function"] for item in body.get("tools", [])}
        if not tools: auxiliary_calls.append(body)
        finished = [item for item in body["messages"] if item["role"] == "tool"]
        tool_results.extend(item["content"] for item in finished)
        delta = {"role": "assistant", "content": "本地完整链路测试报告。"}
        reason = "stop"
        if tools:
            calls.append(body)
            if not finished:
                name = "mcp__rea__inspect_elf_dependencies"
                tool = tools[name]
                (RUN / "tool-schema.json").write_text(json.dumps(tool, ensure_ascii=False))
                target = "/tmp/prepared/sample" if "/tmp/prepared/sample" in json.dumps([item for item in body["messages"] if item["role"] == "user"],ensure_ascii=False) else "/in/sample"
                arguments = {key: target for key in tool["parameters"].get("required", [])}
                for key in ["path", "file_path", "filePath"]:
                    if key in tool["parameters"].get("properties", {}): arguments[key] = target
            elif len(finished) == 1:
                name = "mcp__findings__emit_finding"
                arguments = {"category":"native", "label":"本地测试", "summary":"模拟模型读取静态工具结果。", "confidence":"observed", "evidence":[{"source":"inspect_elf_dependencies", "detail":"隔离环境测试数据。"}]}
            elif len(finished) == 2:
                name = "mcp__findings__write_overview"
                arguments = {"app_name":"隔离链路测试", "headline":"仅验证真实容器与模拟模型的完整分析流程。"}
                for key in ["structure","connections","permissions","lessons"]:
                    arguments[key] = {"title":"本地测试","body":"这是隔离环境中的模拟模型输出。"}
            else: name = None
            if name:
                delta = {"role":"assistant", "reasoning_content":"本地协议思考", "tool_calls":[{"index":0,"id":"call_"+str(len(finished)),"type":"function","function":{"name":name,"arguments":json.dumps(arguments,ensure_ascii=False)}}]}
                reason = "tool_calls"
        self.send_response(200)
        self.send_header("Content-Type","text/event-stream")
        self.end_headers()
        for change, finish, usage in [(delta,None,None),({},reason,{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_cache_hit_tokens":20,"prompt_cache_miss_tokens":80})]:
            event={"id":"audit","object":"chat.completion.chunk","created":1,"model":"deepseek-flash","choices":[{"index":0,"delta":change,"finish_reason":finish}]}
            if usage: event["usage"]=usage
            self.wfile.write(("data: "+json.dumps(event,ensure_ascii=False)+"\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()

def request(opener, path, data=None, headers=None):
    req=urllib.request.Request(base_url+path,data=data,headers=headers or {})
    with opener.open(req,timeout=10) as response: return json.load(response)

def run():
    global server, base_url
    server=ThreadingHTTPServer(("0.0.0.0",0),Model)
    threading.Thread(target=server.serve_forever,daemon=True).start()
    containers=[PREFIX+"-worker",PREFIX+"-api",PREFIX+"-socket"]
    networks=[PREFIX+"-sandbox",PREFIX+"-control"]
    for name in networks:
        docker("network","create","--internal",name)
    gateway=docker("network","inspect",PREFIX+"-sandbox","--format","{{(index .IPAM.Config 0).Gateway}}")
    patch=(ROOT/"runner/dsh.patch.yml").read_text().replace("https://api.deepseek.com/v1",f"http://{gateway}:{server.server_port}/v1")
    (RUN/"dsh.patch.yml").write_text(patch)
    (RUN/"Dockerfile").write_text("FROM rea-runner\nCOPY dsh.patch.yml /etc/runner/dsh.patch.yml\n")
    docker("build","-q","-t",PREFIX+"-runner",str(RUN))
    data=RUN/"data"
    data.mkdir(exist_ok=True)
    os.chown(data,65532,65532)
    docker("run","-d","--name",PREFIX+"-socket","--network",PREFIX+"-control","-e","CONTAINERS=1","-e","POST=1","-v","/var/run/docker.sock:/var/run/docker.sock:ro","-v",f"{ROOT/'deploy/socket-proxy/haproxy.cfg.template'}:/usr/local/etc/haproxy/haproxy.cfg.template:ro","tecnativa/docker-socket-proxy@sha256:be1ac64f33bd82043beb504822a17ba6b71668ea1ad7cf51a9a01d27bb7ab047")
    common=["--read-only","--cap-drop","ALL","--security-opt","no-new-privileges","--tmpfs","/tmp","-v",f"{data}:/data"]
    docker("run","-d","--name",PREFIX+"-api","--network","bridge",*common,"-p","127.0.0.1::8080","rea-anything-api","api","-addr=:8080","-db=/data/app.db","-uploads=/data/uploads","-accept=elf,zip","-min-free-bytes=0")
    port=docker("inspect",PREFIX+"-api","--format",'{{(index (index .NetworkSettings.Ports "8080/tcp") 0).HostPort}}')
    base_url="http://127.0.0.1:"+port
    docker("run","-d","--name",PREFIX+"-worker","--network",PREFIX+"-control",*common,"-e","DEEPSEEK_API_KEY=local-protocol-check","rea-anything-api","worker","-db=/data/app.db","-uploads=/data/uploads",f"-host-uploads={data}/uploads","-ledger=/data/spend.jsonl",f"-docker-host=tcp://{PREFIX}-socket:2375",f"-image={PREFIX}-runner",f"-network={PREFIX}-sandbox","-daily-limit=3","-total-limit=5","-poll=100ms")
    opener=urllib.request.build_opener(urllib.request.ProxyHandler({}),urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
    time.sleep(1)
    sample=pathlib.Path("/bin/true").read_bytes()
    archive=io.BytesIO()
    with zipfile.ZipFile(archive,"w") as output:
        output.writestr("bin/tool",sample)
    for filename, content in [("audit.elf",sample),("audit.zip",archive.getvalue())]:
        boundary="rea-local-test-boundary"
        body=(f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{filename}\"\r\nContent-Type: application/octet-stream\r\n\r\n").encode()+content+f"\r\n--{boundary}--\r\n".encode()
        job=request(opener,"/api/uploads",body,{"Content-Type":"multipart/form-data; boundary="+boundary})
        jobs.append(job["job_id"])
        deadline=time.monotonic()+70
        while time.monotonic()<deadline:
            result=request(opener,"/api/jobs/"+job["job_id"])
            if result["status"] not in ["queued","running"]: break
            time.sleep(0.5)
        print(json.dumps({"file":filename,"status":result["status"],"findings":len(result["findings"]),"steps":result["steps"],"spent":result["spent_usd"]},ensure_ascii=False),flush=True)
        if result["status"]!="completed":
            raise RuntimeError(json.dumps(result,ensure_ascii=False)+"\n"+docker("logs","--tail","12",PREFIX+"-worker"))
        assert result["findings"] and result.get("overview") and result.get("report"),"missing output"
        assert abs(result["spent_usd"]-0.00019248)<1e-9,"cached token accounting differs from the official usage"
    assert len(calls)>=8,"no full tool sequence"
    assert not auxiliary_calls,"unmetered auxiliary model request"
    assert any("normalized_result" in item and "inspect_elf_dependencies" in item for item in tool_results),"real static tool did not run"
    print("Full local pipeline passed for ELF and ZIP, including tool execution, reports and cached token accounting.",flush=True)


def main():
    try:
        run()
    finally:
        for suffix in ["worker","api","socket"]:
            subprocess.run(["docker","rm","-f",PREFIX+"-"+suffix],capture_output=True,timeout=15)
        for job in jobs:
            for prefix in ["rea-job-", "rea-inspect-"]:
                subprocess.run(["docker","rm","-f","-v",prefix+job],capture_output=True,timeout=15)
        for suffix in ["sandbox","control"]:
            subprocess.run(["docker","network","rm",PREFIX+"-"+suffix],capture_output=True,timeout=15)
        subprocess.run(["docker","image","rm",PREFIX+"-runner"],capture_output=True,timeout=15)
        if server:
            server.shutdown()
        TEMP.cleanup()


if __name__=="__main__": main()
