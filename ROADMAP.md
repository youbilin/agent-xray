# Agent X-Ray 开发实施路线图（ROADMAP）

## 1. 核心架构与数据流转

Agent X-Ray 采用 **“官方 `BASE_URL` 透明接管 + 零缓冲流式 Tap + 三大诊断引擎 + 内嵌 Web DevTools”** 架构：

```text
[Claude Code / Codex / OpenCode]
   │  ANTHROPIC_BASE_URL=http://127.0.0.1:8787
   ▼
[1. 透明代理层 internal/proxy]
   ├──▶ [2. 出站隐私脱敏 Redactor] ── 替换为 __AXR_SECRET_N__ 占位符
   ├──▶ [3. 上下文树图 Analyzer]   ── 拆解 System / MCP Tools / History / Thinking 占比
   ├──▶ [4. 缓存断点 Diff 引擎]    ── 与上一轮稳定前缀逐字节比对 + 300s TTL 倒计时
   │
   ▼ (HTTPS 直连上游 api.anthropic.com / api.openai.com，SSE 零缓冲实时 Flush)
   │
   ◀── [SSE 流式响应回传] ──▶ 本地状态机无感回填 __AXR_SECRET_N__ ──▶ 返回给 Agent CLI
   │
   ▼ (异步写入内存环形缓冲 + 推送至 UI)
[5. 内嵌 Chrome DevTools UI (127.0.0.1:8788)]
```

### 关键模块职责
- **`internal/proxy/proxy.go`**：处理多端点路由、请求体复制镜像（不阻断主链路）、SSE `FlushInterval = -1` 实时流式透传与响应 Usage 统计提取。
- **`internal/analyzer/context_tree.go`**：解析请求体内的 System Block、按 MCP Server 分组的 Tool Schema、历史消息与 Tool Return 体积占比。
- **`internal/analyzer/cache_diff.go`**：精确比对相邻两轮请求的 Prompt Prefix，定位打破缓存的首个字节偏移（如动态时间、乱序 Tool 定义），并换算 5 分钟 TTL 过期导致的美元重建损失。
- **`internal/redactor/redactor.go`**：在请求离开本机前脱敏私钥/API Key/PII，并在响应返回给本地 Agent 时恢复原始值。

---

## 2. 分阶段实施计划

### P0：最小可用 MVP（Week 1，单命令可用）
- **具体任务**：
  1. 完成 `agentxray wrap <cmd>`（如 `agentxray claude`），自动注入 `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` 启动子进程并在退出时回收代理。
  2. 实现 SSE 流式响应零阻塞透传（支持 `text/event-stream` 逐帧 Flush，不增加首字延迟 TTFT），兼容 gzip 透传或按需解压解析 Usage。
  3. 完善 `AnalyzePayload`，细分 `system`、每个 MCP Tool Schema、`tool_result` 与 `thinking` 的字节/估算 Token 占比，并在 Web UI 中渲染交互式矩阵树图（Treemap）。
- **验收标准**：
  - 一行 `agentxray wrap claude` 正常启动并完成多轮对话，终端交互延迟无感知。
  - Web UI 实时刷新每轮请求树图，能准确标出体积最大的 Top 3 上下文来源。

### P1：核心亮点（Week 2，缓存断点与隐私护栏）
- **具体任务**：
  1. 实现 JSON 规范化 + **字节级 Prompt Cache 断点 Diff 视图**，红绿高亮“从哪一字符开始前缀失效”。
  2. 实现 **5 分钟 TTL 倒计时与桌面/终端预警**：记录上次命中缓存时间戳，在倒计时最后 30 秒提示并估算一次重建将多花多少美元（如 210K 上下文 `$0.04 -> $1.05`）。
  3. 升级 `Redactor` 为支持 SSE 分块边界状态机的流式脱敏器（内置高熵密钥、AWS/OpenAI/GitHub/Bearer Token 与邮箱规则），保证占位符被 SSE chunk 拆断时也能完整回填。
- **验收标准**：
  - 构造动态时间戳导致缓存失效的测试对话，UI 能在 100ms 内准确标出破坏前缀的精确字段与美元损失估算。
  - 构造跨 SSE chunk 边界拆分的 `__AXR_SECRET_1__`，本地 Agent 收到的最终文本 100% 完整还原。

### P2：完善与发布（Week 3，跨协议与单二进制分发）
- **具体任务**：
  1. 适配 OpenAI Responses API、Gemini Endpoint 与本地 Ollama/OpenRouter 格式解析。
  2. 增加脱敏后的会话 Trace 导出（JSONL / 分享 HTML 报告），方便提交 Bug 或做成本复盘。
  3. 配置 GoReleaser + GitHub Actions，一键发布 macOS / Linux / Windows 单二进制，并接入 Homebrew Tap 与 Scoop Bucket。
- **验收标准**：
  - 支持 `brew install` / `scoop install` / 直接下载单个二进制零配置跑通 Claude Code 与 Codex。

---

## 3. 高星增长点与差异化定位

- **明确的市场空白**：日志事后统计 CLI `ccusage` 已达 1.97 万★（月下载破百万），状态栏工具 `claude-hud` 达 2.93 万★，但**本地实时流量透视代理领域尚无 2,000★ 统治者**——早期标杆 `claude-trace` 因原生二进制失效停更，后续 `ccglass`（~940★）、`context-lens`（~388★）与依赖 mitmproxy 的 `llm-interceptor`（~81★）均存在配置繁琐或功能缺口。
- **差异化卖点**：
  1. **免 MITM 证书零侵入**：一行命令基于官方 `BASE_URL` 接管，企业电脑无管理员权限也能直接跑。
  2. **直击“23.1% 缓存失效隐性账单”**：同类工具大多只算事后 Token 总数，本工具直接高亮“哪一字节打破了前缀缓存”与“倒杯咖啡 8 分钟多花了 25 倍成本”。
  3. **可逆脱敏闭环**：在供应链安全焦虑高的当下，保证私钥不出本机同时不影响本地代码修复。
- **Demo 展示策略与推广切入**：
  - README 首屏放两张震撼图：**“隐形吸金 MCP 插件树图”** + **“5 分钟缓存失效导致 $0.04 暴涨至 $1.05 的 Diff 高亮动图”**。
  - 推广聚焦 `r/ClaudeCode`、`r/ClaudeAI` 对账单黑箱和隐性 Token 消耗抱怨最密集的讨论区，以及 Hacker News Show HN、V2EX、Linux.do。

---

## 4. 技术难点与避坑指南

1. **SSE 流式响应切忌全量缓冲**：
   - *风险*：如果在代理层等待整个 SSE 响应读完再解析转发，会严重拖慢首字延迟甚至导致 Agent CLI 超时。
   - *对策*：必须使用 `io.TeeReader` 或自定义 `ResponseWriter` 边 Flush 给下游 Agent、边旁路拷贝进解析器；仅在单次 `data:` 行结束时解析 `usage` 事件。
2. **gzip / zstd 压缩与流式分块**：
   - *风险*：上游默认按 `Accept-Encoding: gzip` 压缩返回体，直接正则/字节扫描脱敏占位符会失效。
   - *对策*：代理向上游转发需要脱敏回填的请求时，剥离压缩头或透明解压流式响应后再按原样/明文回写本地 CLI（本地 loopback 传输无需压缩）。
3. **占位符跨 SSE Chunk 边界被截断**：
   - *风险*：上游可能把 `__AXR_SECRET_1__` 拆在两个连续 SSE chunk 中（如 `__AXR_` 和 `SECRET_1__`），简单字符串替换会漏还原。
   - *对策*：在 `Redactor` 中维护一个最大长度为占位符前缀的滑动前缀缓冲区，当尾部匹配 `__AXR_` 前缀时暂存等待下一个字节确认后再 Flush。
4. **安全底线：死守 `127.0.0.1`**：
   - *风险*：代理可能携带明文 API Key 与企业代码上下文，若监听 `0.0.0.0` 极易被同局域网扫描窃取。
   - *对策*：默认强绑定 `127.0.0.1`，若检测到非回环绑定需求需显式传入危险确认标志。
