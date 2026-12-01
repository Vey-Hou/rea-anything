# 本地应用分析

上传程序或安装包，在本地 Docker 沙箱中用 REA、Ghidra、JADX 和 DeepSeek 官方 API 做静态分析，查看进度、证据图及报告，并导出 Markdown 或 JSON。

结果保存在本机，只允许上传时的浏览器会话读取。已完成的记录可以自行删除。没有公开广场、自动公开、分享或注册入口。程序文件不会被执行；模型会收到分析所需的代码片段和工具输出。

## 本机运行

源码：`D:\Github lib\rea-anything`。运行配置和启动脚本：`D:\Local project artifacts\rea-anything`。访问 `http://127.0.0.1:3001`。

在本地 `local.env` 填写 `DEEPSEEK_API_KEY`，再运行 `Start-Local.ps1`。运行 `Stop-Local.ps1` 停止服务。密钥留在本地，不能提交。

Docker 环境位于 D 盘的独立 WSL 发行版 `REA-Docker`。数据库、上传文件和费用账本在发行版的 `/var/lib/rea-anything`，实际磁盘是 `D:\Docker\REA-Docker\ext4.vhdx`。不要在服务运行时从 Windows 数据库工具直接打开数据库。

## 其他机器部署

需要 Docker Engine 或 Docker Desktop。

```sh
docker build -f runner/Dockerfile -t rea-runner .
export DEEPSEEK_API_KEY=你的密钥
export REA_DATA_DIR=/absolute/path/to/data
docker compose up -d --build
```

默认模型为 DeepSeek 官方 `deepseek-flash`，接口为 `https://api.deepseek.com/v1`。密钥只给分析 worker，沙箱只允许经代理访问 `api.deepseek.com:443`。

修改 `runner/`、`unpack/`、`mcp-gate/` 或 `mcp-findings/` 后，要重新构建沙箱镜像。

支持 APK、XAPK、APKS、ELF、PE、Mach-O、ASAR、Electron、JAR、WAR、.NET、IPA、pkg、AppImage、dmg、MSI、7z、NSIS、Inno Setup，以及 ZIP、gzip、tar、xz、deb、rpm 等归档。归档会先识别并提取其中的程序，再使用对应工具分析。认得出但不分析的格式包括 AAB。完整支持状态可在“支持格式”页面查看。

## 费用上限

单次分析默认上限 $0.50，每日 $3，累计 $5。费用按 token 用量与本地配置单价估算并用于熔断，最终扣费以 DeepSeek 账单为准。

默认按 DeepSeek Flash 高峰价格估算每百万 token 的输入、缓存命中输入和输出费用：$0.30、$0.006、$1.20。单价可用 `DEEPSEEK_INPUT_USD_PER_MTOK`、`DEEPSEEK_CACHE_USD_PER_MTOK`、`DEEPSEEK_OUTPUT_USD_PER_MTOK` 覆盖；不再访问第三方价格目录。价格变化后应按 [DeepSeek 官方价格](https://api-docs.deepseek.com/quick_start/pricing/) 更新配置。本次价格核对日期：2026-12-01。

## 开发与验证

后端在 `server/`，前端在 `web/`，分析沙箱在 `runner/`。保留静态分析工具白名单、上传校验、结果脱敏、资源限制和费用熔断。

Linux 上可运行 `python3 runner/test-protocol.py`，用本地模拟接口验证流式响应和分析工具调用，不消耗真实 API 额度。

质量检查入口为 `tools/check.sh`，提交前执行受影响模块检查，推送前执行全量检查与 `tools/audit-history.sh`。测试、缓存和构建产物放在源码目录之外的项目工作目录。

基于 [wquguru/rea-anything](https://github.com/wquguru/rea-anything) 修改，保留 Apache-2.0 许可证。
