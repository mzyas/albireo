# @albiagent/cli

入口是 `src/cli.ts`，编译为 `dist/cli.js`，bin 名是 `albiagent` 和 `albi`（见 `package.json`）。`src/mode.ts` 是启动模式分流与参数校验（`resolveCliMode`），`src/keys.ts` 是 `albiagent keys` 子命令，`src/sessions.ts` 是 `albiagent sessions` 子命令和"选哪个会话来恢复"的逻辑，`src/tty.ts` 是终端输入（不回显的提示、读取管道 stdin）。

- 参数用 `node:util` 的 `parseArgs` 解析。**参数列表以 `HELP` / `KEYS_HELP` 常量和对应的 `parseArgs` options 为准**，两处要一起改。
- 四种用法：
  - TUI 模式（在 TTY 下不带 `--prompt` / `--web` 的默认模式，或显式传 `--tui`）：在进程内通过 `@albiagent/tui` 的 `runTui` 直接绑定 `SessionManager`、`SecretManager` 与 `Workspace` 运行终端交互界面，不启动 HTTP 服务，且启动提示、`onPackError`、`onSaveError` 全部改道为 TUI notice，禁止直接写 stderr。
  - Web 面板服务模式（`--web` 或非 TTY 下不带 `--prompt`）：启动 Session 和面板服务，打印面板地址，一直运行到 SIGINT/SIGTERM。
  - 无头模式（`--prompt`）：把输出流式写到 stdout，自动拒绝所有需要审批的调用，跑完退出。
  - `albiagent keys …`：第一个参数是 `keys` 时，在解析主参数之前分流到 `runKeysCommand`，不启动 Session。不开面板也能查看、设置、清除 vault 里的凭据，例如只能 SSH 登录、没有浏览器的机器。
- `--yolo` 把 `autoApprove` 扩大到全部风险等级；默认只放行 `read`。
- **会话由 server 的 `SessionManager` 管**：CLI 把 registry、工具、`autoApprove`、存储交给它，再用 `create` 或 `open` 起第一个会话（`--resume` / `--continue` 走 `open`，并用命令行的 `--cwd`、`--provider`、`--model` 覆盖会话原来的），面板可以在同一个进程里再起别的。`--cwd` 必须是存在的目录且不是文件系统根（管理器的检查），否则报错退出。服务模式下每个会话的工具调用和审批请求都打在 stderr 上，同时有多个会话时带上工作区文件夹名。`SecretManager` 通过 `manager.each` 跟踪每个会话，面板里存的 key 对它们全部生效。
- **会话默认保存**（`@albiagent/store`），存在用户配置目录下的 `sessions/`（`defaultSessionsDir()`，从 server 导出，桌面应用共用；永远不在工作区里）。参数以 `HELP` 为准。
  - 启动时先决定恢复哪个会话（`chooseSession`），再用 server 导出的 `resumeChoice` 决定 provider 和 model（面板里打开会话用的是同一个函数）：显式的 `--provider` 优先，否则回到会话用过的 provider（它已经不存在就提示并用默认的）。model 只在和默认值不同时才带回来，这样不会把模型"钉死"，之后改 vault 里的 model 覆写仍然生效。
  - `--resume <id>` 找不到或 id 不合法是错误（退出码 1）；`--continue` 没有可接的会话就提示一句并开新会话。两者同时给是用法错误（退出码 2）。
  - 恢复的会话和当前 `--cwd` 不是同一个目录时只提示，不替用户换目录。
  - `--no-save` 不录制，但仍可以接着一个已保存的会话聊，且不改动它。
  - 退出前（无头模式跑完、服务模式收到 SIGINT/SIGTERM）必须 `await manager.flush()`，否则最后几条消息可能还没写完。写盘失败只提示一次，对话继续。
  - 子命令 `albiagent sessions` 和 `keys` 一样，在解析主参数之前分流。
- 启动时用 core 的 `loadInstructions(cwd)` 读工作区的 `AGENTS.md`，交给 `Session`（面板的 Context 页能看到它是否生效）；同时向 `SessionManager` 传入用户配置目录下的 `defaultArtifactsDir()`（`FileArtifactStore`）、`defaultSkillsDir()`、`defaultMcpConfigFile()` 与 `new VaultSecretResolver(vault)`，供 Artifact 卸载、工作区/用户 Skills 渐进披露与 MCP 定向服务凭据注入使用（包加载失败走 `onPackError` 提示而不阻断启动）。
- Provider 来自 `@albiagent/vault` 的 `createVaultRegistry()`，凭据存在加密 vault，非敏感端点定义存在同目录的 `providers.json`（`ProviderConfigStore.open()`），**不读环境变量**。启动时同时打开两者，再把 `SecretManager` 交给面板服务。vault 以 `deferKeychain` 打开：先不问系统凭据库（Windows 上每问一次都要起一个 PowerShell）。启动时要不要问由 `mode.ts` 的 `vaultNeededAtStart` 决定，规则写在它的注释里；不需要时，面板的 `/secrets` 路由、工具服务凭据和指定了 provider 的子代理在第一次用到时再问。
  - `--provider` 指定的 provider 不存在（或被 `providers.json` 校验拒绝）时，服务模式与无头模式都在报错中附带 `config.error`。
  - 服务模式：vault 为空、锁定、缺 key 或 `providers.json` 损坏都照常启动，打印状态，让用户在面板里配置。
  - 无头模式：所选 provider 为 `auth: "none"` 时不要求 vault 解锁或存 key；其余情况在口令模式下于 TTY 提示输入口令（不回显），非 TTY 或缺 key 时直接 `fail()`。能不能用以 vault 的 `providerProblem` 为准（和 registry 是同一套判断，baseURL 过不了检查也算），不能用时打印它给的原因。
- `albiagent keys` 的约束：
  - 支持内置与 `providers.json` 中的全部自定义 provider；状态输出按 provider ID 动态对齐，对 `auth: "none"` 显示 `no key needed`，当 provider 存在 `problem`（例如 baseURL 过不了检查）时 `status` 与 `set` 会附带 `unusable: …` 说明。指定不存在的 provider 时若 `providers.json` 有错误，也会在报错中附带 `config.error`。
  - **API key 不从命令行参数读取**：TTY 上不回显提示，否则从管道 stdin 读。多出的位置参数直接报用法错误，错误信息里不回显这个参数（多半是误贴的 key）。
  - 写入走 `SecretManager`，校验和状态视图与面板一致。输出只有 `maskApiKey` 的提示。
  - 口令只能在 TTY 上输入；非 TTY 时在读取 stdin 之前就失败。
  - 已经在运行的内核要重启才会用上这里的改动（vault 的写入会合并磁盘上的最新内容，所以面板之后的保存不会覆盖掉它）。
  - 所有终端交互都经过 `KeysIO` 接口注入，测试用假的 `KeysIO` 和临时目录驱动。
- 出错时调用 `fail()`：写 stderr 并以非零码退出。参数错误用退出码 2，在提示里取消用 130。

## 打包

- 发布的包自带一份面板：`prepack` 先 `tsc -b`、构建面板，再用 `scripts/bundle-panel.mjs copy` 把 `packages/panel/dist/index.html` 复制到 `panel/`；`postpack` 用 `clean` 把它删掉。**`panel/` 不进 git**（见 `.gitignore`），也不能留在磁盘上，否则它会盖住仓库里新构建的面板。
- `cli.ts` 只在 `panel/index.html` 存在时才把它作为 `publicDir` 传给 `startPanelServer`；在仓库里没有这份拷贝，由 server 回落到同级的 `packages/panel/dist/`。
- `files` 只放 `dist` 和 `panel`；LICENSE 由 pnpm 从工作区根复制进包，README 是 `README.md`（中英双语）。
- 依赖的 `@albiagent/*` 要先发到 registry：`workspace:*` 只有在 `pnpm pack` / `pnpm publish` 时才会被改成真实版本。

## 测试

`test/*.test.mjs`：`node --test`，导入 `../dist/`，先 `pnpm build`。`sessions.test.mjs` 里有一个端到端测试：把配置目录挪进临时目录，对一个本地的 OpenAI 兼容假服务器真正跑 `dist/cli.js`（`--prompt`、`--continue`、`--resume`、`--no-save`），检查模型收到了之前的对话。用 `MemoryKeyProtector` 或 `protector: null`，加上 `mkdtemp` 临时目录，不碰真实的用户目录和系统凭据库。真实 TTY 下的不回显提示没有自动化测试。
