# agent-xray

> **Stop burning 23% of your AI coding bill on silent Prompt Cache breaks.**
> 免安装 HTTPS/MITM 证书的本地 AI Agent 透明流量透视与 Prompt Cache 断点诊断单二进制代理。

## 一句话定位

一个纯 Go 标准库打造的本地透明 HTTP 代理与 DevTools 面板，通过官方支持的 `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` 一键接管 Claude Code / Codex / OpenCode 流量，实时透视**上下文构成占比**、**字节级 Prompt Cache 断点 Diff（含 5 分钟 TTL 预警）**与**出站密钥自动脱敏回填**。

## 解决的痛点

1. **5 分钟 Prompt Cache 静默失效吞噬账单**：按量/超额与子 Agent 场景下缓存 TTL 仅 5 分钟，开发者离开倒杯咖啡（5–10 分钟）就会触发单轮成本暴涨 25 倍的缓存重建；系统时间戳或工具列表乱序也会在无感知下击穿前缀缓存。
2. **后台插件隐性吸金黑箱**：用户很难看清单次请求里 System Prompt、MCP Tool Schema、历史消息、工具返回与 Thinking 块各自占用了多少比例，难以揪出“静默吞 Token”的插件。
3. **现有抓包方案繁琐或失效**：`claude-trace` 因原生二进制切换失效，`llm-interceptor` 等需要系统级安装 MITM 根证书，配置门槛高且有安全顾虑。

## 技术选型理由

- **Go 1.24 纯标准库（零第三方依赖）**：
  - 原生 `net/http/httputil.ReverseProxy` + `embed.FS` 可编译为跨平台零依赖单二进制，彻底规避 Node/Python 运行时冲突。
  - 利用官方 `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` 环境变量直连本地代理，**无需安装任何系统根证书或拦截 HTTPS**。
  - 内置轻量化 Chrome DevTools 风格单页 UI，启动即开，长期维护半径极小。

## 目录结构说明

```text
agent-xray/
├── .env.example                       # 代理端口、UI 端口、上游端点与缓存 TTL 默认配置
├── .gitignore                         # 忽略编译产物与环境文件
├── go.mod                             # Go 1.24 模块清单（零外部依赖）
├── README.md                          # 项目定位、痛点、技术选型与本地启动说明
├── ROADMAP.md                         # 核心架构、P0/P1/P2 计划、高星增长点与避坑指南
├── cmd/
│   └── agentxray/
│       └── main.go                    # CLI 入口（serve / wrap / --check / --version）
├── docs/
│   ├── ARCHITECTURE.md                # BASE_URL 透明转发、流式 Tap 与脱敏管线说明
│   └── PRIVACY.md                     # 仅绑定 127.0.0.1、免 MITM 证书与零遥测保证
├── internal/
│   ├── config/
│   │   └── config.go                  # 环境变量配置加载与安全默认值
│   ├── proxy/
│   │   └── proxy.go                   # Anthropic / OpenAI 透明反向代理骨架
│   ├── analyzer/
│   │   ├── context_tree.go            # 上下文构成拆解（System / MCP / History）
│   │   └── cache_diff.go              # 字节级前缀 Diff 与 5 分钟 TTL 诊断骨架
│   ├── redactor/
│   │   └── redactor.go                # 出站密钥脱敏与本地无感回填（Rehydration）
│   └── ui/
│       ├── server.go                  # embed.FS 本地 DevTools 服务与 /api/health
│       └── assets/
│           └── index.html             # 单页黑色 DevTools 面板骨架
└── tests/
    └── analyzer_test.go               # 上下文拆解、前缀 Diff 与脱敏回填单元测试
```

## 本地启动与验证

环境要求：**Go >= 1.24**（零外部依赖，无需执行 `go get`）。

```bash
cd agent-xray

# 1. 运行单元测试（上下文解析、缓存断点 Diff、密钥脱敏回填）
go test ./...

# 2. 运行离线自检（验证配置、内嵌 UI、分析器与脱敏链路）
go run ./cmd/agentxray --check

# 3. 启动本地透明代理 (127.0.0.1:8787) 与 DevTools UI (127.0.0.1:8788)
go run ./cmd/agentxray serve
```

代理启动后，在另一终端通过环境变量直连即可透视请求（无需安装任何根证书）：
```bash
ANTHROPIC_BASE_URL=http://127.0.0.1:8787 claude
```
