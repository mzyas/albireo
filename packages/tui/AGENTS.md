# @albiagent/tui

终端交互界面（TUI）：在进程内直接绑定 `@albiagent/server` 的 `SessionManager`、`Workspace` 与 `@albiagent/vault` 的 `SecretManager`，采用主屏幕流式（primary-screen inline streaming）+ 自研轻量 ANSI 行级差分渲染器。零第三方运行时依赖，仅使用 Node 内置模块。公开 API 从 `src/index.ts` 导出。

## 模块

| 文件              | 内容                                                                                                                             |
| ----------------- | -------------------------------------------------------------------------------------------------------------------------------- |
| `src/terminal.ts` | `TerminalIO` 接口、`NodeTerminalIO`、`MemoryTerminalIO`、ANSI 控制序列常量、语义样式与 `TerminalSession` 生命周期守卫            |
| `src/text.ts`     | `sanitizeTerminalText`、基于 `Intl.Segmenter` 的字素切分与 CJK/Emoji 宽字符测量、`truncateWidth`、`wrapStyledLine`               |
| `src/renderer.ts` | `ScreenRenderer`（主屏幕原生 scrollback 提交 + 底部动态区行级差分 + BSU/ESU 同步输出）与 `RenderScheduler`                       |
| `src/keys.ts`     | `KeyParser`：增量式原始输入流解析、拆包 CSI/SS3、裸 `Esc` 消歧、多行换行（`Shift+Enter`/`Alt+Enter`/`Ctrl+J`）与 Bracketed Paste |
| `src/composer.ts` | `Composer`：多行编辑器、grapheme 级光标与删除、输入历史、按会话草稿、以及 `@file` / `/` 补全触发                                 |
| `src/state.ts`    | `TuiChatState` 与纯函数 `applyEvent`、`drainCommittedItems`（消费 `Snapshot` 与全部 18 种 `KernelEvent`）                        |
| `src/markdown.ts` | 零依赖轻量块级 Markdown 终端着色器（经 `sanitizeTerminalText` 清洗，不发 OSC 超链接）                                            |
| `src/format.ts`   | 对话条目、工具摘要与尾行、审批横幅、双层队列/后台任务条、补全菜单、底部状态栏与上下文摘要格式化                                  |
| `src/commands.ts` | 斜杠命令表、命令解析与 `/model` 参数解析                                                                                         |
| `src/app.ts`      | `TuiApp` 主控制器与 `runTui` 入口：按键调度、审批焦点保护、双层队列（`steer`/`followUp`）、`@file` 异步补全与优雅退出            |
| `src/index.ts`    | 包公开导出                                                                                                                       |

## 不变量（改动时别破坏）

- **终端控制序列注入防护**：模型输出、推理文本、工具入参/输出、文件名、路径与错误信息一律不可信；渲染前必须先经 `sanitizeTerminalText` 剥离 OSC（含 OSC 52）、DCS/APC/PM/SOS、CSI 及控制字符，只允许本包自己生成的安全 SGR 样式。
- **物理行宽与动态区高度硬约束**：每条传给 `ScreenRenderer` 的物理行都必须满足 `visibleWidth(line) <= columns`（禁止终端自动软折行错乱光标上移计数）；底部动态区高度严格限制在 `<= Math.max(4, rows - 1)`，避免 CSI 光标上移越出可视区顶部。
- **审批内容必须看得全**：审批框只能占动态区里剩下的行数（`app.ts` 用 `liveRegionRows` 扣掉下方区域后传给 `formatApprovalBanner`）；请求有任何部分放不进框里时，先用 `formatApprovalRequest` 把完整请求写进 scrollback（每个请求一次），框里始终保留标题、提示和按键。Go 版 `runtime/internal/tui` 同样。
- **自己的消息不打断回答**：斜杠命令的输出、拒绝提示和宿主的 `pushNotice` 走 `addLocalMessage`（插在正在生成的回答上面），不能当成内核的 `notice` / `error` 事件喂给 `applyEvent`：那两个事件表示回答到此为止，生成中收到会把回答拆开，结束时再整段打印一遍。Go 版 `runtime/internal/tui` 的 `AddLocalMessage` 同样。
- **流式回答只排新增部分**：动态区里的回答用 `StreamingMarkdown`，写完的行只渲染一次，传给后续行的状态只有未闭合的代码围栏。给 `markdown.ts` 加跨行语法时要一起带上这份状态，否则流式画面会和整段渲染不一致（`text-renderer.test.mjs` 按分块逐步比对）。
- **终端状态必复原**：正常退出、信号中断、异常或测试结束时，`TerminalSession.exit()` 与 `ScreenRenderer.finalize()` 必须幂等地关闭 Bracketed Paste（`\x1b[?2004l`）、关闭同步输出（`\x1b[?2026l`）、恢复光标（`\x1b[?25h`）、重置 SGR 并关闭 raw mode。
- **TUI 运行期禁止裸写 `stdout`/`stderr`**：所有诊断提示、包加载错误（`onPackError`）和落盘错误（`onSaveError`）必须通过 `TuiController.pushNotice` 进入事件流，不能直接写终端破坏渲染区。
- **审批焦点保护**：存在待审批工具调用且输入框为空时，可用 `y`/`Enter`/`a`/`n`/`Esc` 快速审批；输入框非空时普通按键归编辑器，不抢焦点（仍可通过 `Ctrl+Y` / `Ctrl+N` 快捷审批）。
- **无真实 TTY 可测试**：所有交互和渲染均经 `TerminalIO` 接口抽象，不直接硬编码读写 `process.stdin`/`process.stdout`。

## 测试

`test/*.test.mjs`：`node --test`，导入 `../dist/`，先 `pnpm build`。使用 `MemoryTerminalIO`、`ScriptedProvider`、`MemoryKeyProtector` 与 `mkdtemp` 临时目录，不碰真实 TTY 或用户配置目录。
