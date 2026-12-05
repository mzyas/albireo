# Albiagent

[![CI](https://github.com/mzyas/albiagent/actions/workflows/ci.yml/badge.svg)](https://github.com/mzyas/albiagent/actions/workflows/ci.yml)
[![npm](https://img.shields.io/npm/v/@albiagent/cli?label=npm)](https://www.npmjs.com/package/@albiagent/cli)
[![License: MIT](https://img.shields.io/github/license/mzyas/albiagent)](LICENSE)

一个与厂商无关的编码 Agent：**无头内核 + GUI 面板**，用 TypeScript 写成。会话中途可以切换 provider 和模型：对话历史以中立格式保存，换厂商时按目标协议重建。**这不是无损的**：文本和工具调用会带过去，思考内容等不会，哪些保留、哪些变形、哪些丢失见[兼容矩阵](#兼容矩阵)。

> 名字里的 Albi 取自天鹅座的双星 Albireo：一颗金黄、一颗湛蓝，肉眼看是一个点，望远镜里是两颗。

早期开发中，接口可能随时变化。

## 快速开始

```bash
pnpm install
pnpm build
```

API 密钥在面板的 **API Keys** 里填写，或者在终端里用 `keys` 子命令填写。密钥加密保存在用户配置目录（不在工作区里），主密钥由系统凭据库保管，没有系统凭据库时用你设置的口令保护。Albiagent 不从环境变量读取密钥。

```bash
node packages/cli/dist/cli.js              # 在交互终端启动 TUI；非 TTY 时打印面板地址
node packages/cli/dist/cli.js --web        # 启动内核，在浏览器里打开打印出的面板地址
node packages/cli/dist/cli.js --prompt "…" # 无头运行一次后退出
node packages/cli/dist/cli.js keys set anthropic  # 在终端里保存 API 密钥（输入不回显）
node packages/cli/dist/cli.js --help       # 全部参数
```

内置的 provider 是 Anthropic（Anthropic Messages）和 OpenAI（Chat Completions）。其它端点在面板的 **API Keys** 里添加，或者写进用户配置目录（和加密 vault 同目录）的 `providers.json`，线协议可以选 Anthropic Messages、OpenAI Chat Completions、OpenAI Responses 或 Google Generative AI；DeepSeek、OpenRouter、Ollama、LiteLLM、自建网关这类兼容端点，按它们兼容的协议选。可用字段以 `packages/vault/src/providers.ts` 的校验逻辑为准。这个文件只放非敏感配置，key 一律存进加密 vault。

面板服务只监听本机回环地址，每次启动都会生成新的访问 token。需要写文件或执行命令的工具调用默认要在面板里批准。

## 兼容矩阵

会话历史存成与厂商无关的中立格式（见 `packages/core/src/types.ts`），每次请求前由目标协议的适配器重建成该厂商的格式。切换 provider 或模型之后，各类内容的下场如下：✅ 保留，⚠️ 保留但形态变了，❌ 丢失。

| 内容                                   | Anthropic Messages      | OpenAI Chat Completions     | OpenAI Responses      | Google Generative AI                   |
| -------------------------------------- | ----------------------- | --------------------------- | --------------------- | -------------------------------------- |
| 文本、工具名、工具入参、工具结果文本   | ✅                      | ✅                          | ✅                    | ✅                                     |
| 一条消息里的多段文本                   | ✅ 分开保留             | ⚠️ 无分隔地拼成一段         | ⚠️ 无分隔地拼成一段   | ✅ 分开保留                            |
| 工具结果的错误标记                     | ✅ `is_error`           | ❌ 只剩文本                 | ❌ 只剩文本           | ✅ 写进 `response.error`               |
| 用户消息里的图片                       | ✅                      | ✅                          | ✅                    | ✅                                     |
| 工具结果里的图片                       | ✅ 留在工具结果里       | ⚠️ 挪到紧随其后的 user 消息 | ✅ 留在工具结果里     | ⚠️ 变成紧随响应之后的独立 `inlineData` |
| 工具调用 ID                            | ⚠️ 重写，最长 64        | ⚠️ 重写，最长 40            | ⚠️ 重写，最长 64      | ⚠️ 重写，最长 64                       |
| 思考 / 推理：同一 provider、模型、协议 | ✅ 原样回传 thinking 块 | ❌ 不保存，也不回传         | ✅ 回传 reasoning 项¹ | ✅ 回传 thought 部分和签名             |
| 思考 / 推理：换 provider、模型或协议后 | ❌                      | ❌                          | ❌                    | ❌                                     |

¹ 要无状态地完整回传推理，需要在该 provider 的 `compat` 里开 `includeEncryptedReasoning`（默认关）。

对所有协议都一样的规则：

- **原生回放只在 provider ID、模型和线协议三者都相同时发生。** 同一厂商换一个模型也算换，思考块照样丢；两个自定义 provider 指向同一个协议，也不共享原生回放。
- **工具调用 ID 只在不是原生回放时才重写**：不合法的字符换成 `_`，超长的截断，重名的加后缀，对应的工具结果跟着改。
- **图片只放行 PNG、JPEG、WebP、GIF**，解码后不超过 10 MiB，必须是裸 base64（不接受远程 URL 和 data URI）。不合格的图片变成一行文本 `[omitted image: 原因]`。
- **没有结果的工具调用**会补一条错误结果；**找不到对应调用的工具结果**和**空白文本**会被丢掉。
- **工具结果里只有图片会作为结构化内容转发**，其余部分模型看到的只有工具结果的文本。
- **推理内容只在生成时流式显示**，不写进历史，重新打开保存的会话看不到。

这张表只描述内核做了什么，不保证第三方兼容端点（DeepSeek、OpenRouter、Ollama、LiteLLM 等）实现了对应字段。以源码和测试为准：规则在 `packages/core/src/history.ts` 和 `packages/core/src/providers/`，表里的每一行都有 `packages/core/test/compat-matrix.test.mjs` 守着，同模型续聊时的原生回放由 `packages/core/test/providers.test.mjs` 覆盖。改了适配器的行为，要同时改这张表。

## 开发

项目结构、各个包的设计约束和开发命令见 [AGENTS.md](AGENTS.md)，人和编码 Agent 都可以从这里读起。

## 许可证

[MIT](LICENSE)
