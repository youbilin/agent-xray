# Agent X-Ray 开发实施路线图（ROADMAP）

> 状态以本文件为准：P0 与 P1 已落地并有测试覆盖，P2 的发布工程已完成，剩余为「待验证/待做」。

## 1. 核心架构与数据流转

```text
[Claude Code / Codex / OpenCode]
   │  ANTHROPIC_BASE_URL=http://127.0.0.1:8787
   ▼
[1. 透明代理层 internal/proxy]      —— 零缓冲 SSE 透传、供应商路由、early publish
   ├──▶ [2. 出站隐私脱敏 Redactor]  —— __AXR_SECRET_N__ 占位符 + 分块边界安全回填
   ├──▶ [3. 上下文树图 Analyzer]    —— System / MCP Tool Schema / History / Tool Result / Thinking
   ├──▶ [4. 缓存断点 Diff 引擎]     —— 规范化字节级前缀比对 + 字段归因 + 300s TTL
   ▼
[上游 api.anthropic.com / api.openai.com]（HTTPS 直连，不做任何 TLS 拦截）
   ▼
[5. 环形缓冲 internal/store] ──▶ [6. 内嵌 DevTools UI (127.0.0.1:8788)]
```

### 关键模块职责

- **`internal/proxy`**：请求体只读一次（既要转发又要分析）；先按路径、再按 header、最后按 body 形态判断供应商；
  上游一响应就先 `store.Add`，让 UI 在流式输出过程中就能看到本轮；SSE 逐块 `Flush`，
  仅保留不超过一个占位符长度的尾部缓冲。
- **`internal/analyzer`**：
  - `context_tree.go`：按 block 归因字节/Token，工具定义按 `mcp__server__tool` 前缀分组，并给出组内最大 schema。
  - `cache_diff.go`：`canonicalStream` 先规范化（字段定序、key 排序、会话永远排最后），再做字节比对，
    因此"追加一轮"和"key 乱序"不会误判为断点，而注入的时间戳会被精确定位到 `system[0]`。
  - `pricing.go`：按百万 token 的 input/output/cache-read/cache-write 定价，模型最长前缀匹配，未知模型走中间价兜底。
- **`internal/redactor`**：17 类凭证规则 + 熵启发式；`StreamRehydrator` 只在尾部可能构成占位符前缀时暂存，
  保证 `__AXR_SECRET_1__` 被 SSE 分块切断也能完整还原。
- **`internal/store`**：环形缓冲 + SSE 订阅扇出 + 用量解析（Anthropic `message_start`/`message_delta`、
  OpenAI `usage` / `*_tokens_details`）+ 会话键。
- **`internal/ui`**：`embed.FS` 单页面板（树图、字节脊柱、TTL 倒计时、嫌疑项、正文高亮）+ JSON/SSE 端点。

---

## 2. 分阶段实施计划

### P0：最小可用 MVP —— ✅ 完成

| 任务 | 状态 | 说明 |
| --- | --- | --- |
| `agentxray wrap <cmd>` 注入 `*_BASE_URL` 并管理子进程生命周期 | ✅ | 已验证：子进程拿到代理地址，原上游地址保留在 `AGENTXRAY_ORIGINAL_ANTHROPIC_BASE_URL` |
| SSE 零阻塞透传 | ✅ | 测试断言首个事件先于流结束到达客户端 |
| 上下文细分（system / 按 MCP 分组的 tools / history / tool_result / thinking） | ✅ | 含 OpenAI Responses API 的 `input` 形态 |
| Web UI 实时树图 + Top-N 占比 | ✅ | SSE 推送 + 轮询兜底 |

**验收**：`go test ./...` 全绿；`examples/demo_session.sh` 跑通真实代理链路并产出 1 次可解释的缓存断裂。

### P1：核心亮点 —— ✅ 完成

| 任务 | 状态 | 说明 |
| --- | --- | --- |
| JSON 规范化 + 字节级断点定位 | ✅ | 归因到 `system[0]` / `tools[7]` / `messages[12].content[0]` 级别 |
| 字段前后文高亮 | ✅ | 断点前后 60 字节，换行可视化为 `⏎` |
| 5 分钟 TTL 倒计时 + 成本换算 | ✅ | UI 实时走秒；`ttl_remaining_sec` / `estimated_delta_usd` / `cost_multiple` |
| 动态值嫌疑项 | ✅ | RFC3339、UUID、date、长 hex、Unix 时间戳、`request_id`/`nonce` 等 key |
| 流式脱敏状态机 | ✅ | 测试覆盖"在每一个字节偏移处切开占位符" |
| 高熵/AWS/GitHub/Bearer 等规则 | ✅ | 17 类 + 可关闭的熵启发式 |

### P2：完善与发布 —— 大部分完成

| 任务 | 状态 | 说明 |
| --- | --- | --- |
| Trace 导出（JSONL / 单文件 HTML 报告） | ✅ | 无脚本、无外链，导出前已脱敏 |
| GoReleaser + GitHub Actions 单二进制发布 | ✅ | `.goreleaser.yaml`、`ci.yml`、`release.yml`；Homebrew/Scoop 上传需自建 tap 仓库并配置 token |
| 本地 Ollama / OpenRouter 端点适配 | ⏳ 待做 | 路由已留 `/_anthropic/`、`/_openai/` 前缀显式通道；格式解析仍按 Anthropic/OpenAI 处理 |
| Gemini `contents` 解析 | ⏳ 待做 | 已能识别该形态并透传，但尚未按 Gemini 语义做字段级归因 |
| 终端预警（断裂 / 即将过期 / 已过期） | ✅ | stderr 输出，默认开启，可用 `AGENTXRAY_TERMINAL_ALERTS=false` 关闭 |
| 桌面通知 | ⏳ 待做 | 终端与 UI 已有；系统级通知尚未接入 |

---

## 3. 差异化定位

- **免 MITM 证书零侵入**：企业电脑无管理员权限也能直接跑。
- **直击缓存失效的隐性账单**：不做事后总量统计，直接给出"哪个字节、哪个字段、多花多少钱"。
- **可逆脱敏闭环**：私钥不出本机，同时不打断本地代码修复流程。
- **诚实的数字**：provider 没报 usage 就明说，并用请求估算，而不是伪造精确值。

---

## 4. 技术难点与避坑记录

1. **SSE 全量缓冲会毁掉 TTFT**：必须边 Flush 给下游、边旁路拷贝进解析器。
   实测做法：`writeChunk` 内每次 `Flush()`，只在流结束才汇总 usage。
2. **gzip 会让占位符扫描失效**：向上游强制 `Accept-Encoding: identity`，代价是大响应多一些 CPU。
3. **占位符跨 chunk 被截断**：`partialPlaceholderTail` 只回退"可能构成占位符前缀"的尾部，
   不会因为普通下划线文本而永久滞留字节。
4. **JSON key 乱序 ≠ 缓存断裂**：这是同类工具最常见的误报来源，规范化后才能得到有意义的结论。
5. **会话键不能用 system prompt**：注入时间戳正是要抓的问题，把它算进会话键会让断裂轮被当成"新会话"，
   从而吞掉最有价值的那条告警。
6. **安全底线**：默认强绑 `127.0.0.1`，非回环绑定必须显式确认。

---

## 5. 下一步

- [ ] Gemini / Ollama 字段级归因
- [ ] 桌面系统通知（终端与 UI 已覆盖）
- [ ] 多会话视图（当前只按单会话配对 diff）
- [ ] 价格表在线更新开关（当前仅支持 `AGENTXRAY_PRICING_JSON` 覆盖）
