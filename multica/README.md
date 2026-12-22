# 接入 Multica v0.16.0

目标是上游 [122478446817690efd8a94fa4af77927ed048be3](https://github.com/multica-ai/multica/commit/122478446817690efd8a94fa4af77927ed048be3)。其他版本需要重新核对接入点，不建议对正在运行的源码目录直接打补丁。

准备：Git、Python 3.9+（仅使用标准库生成补丁）、符合上游 `server/go.mod` 的 Go 工具链（1.26.9+）。以下命令适用于 macOS / Linux 的 POSIX shell，在同一个终端依次执行。首次构建可能需要下载上游 Go 依赖。

## 1. 生成与应用

从**本仓库根目录**开始。脚本只从固定文件列表生成补丁，写到标准输出；不操作 Git、不下载文件、不读本机账号。

```sh
set -eu
KIT="$(pwd)"
WORK="$(mktemp -d)"
PATCH="$WORK/first-turn.patch"
python3 "$KIT/multica/patch.py" > "$PATCH"
git clone --depth 1 --branch v0.16.0 https://github.com/multica-ai/multica.git "$WORK/multica"
cd "$WORK/multica"
test "$(git rev-parse HEAD)" = 122478446817690efd8a94fa4af77927ed048be3
git switch -c feature/codex-first-turn
git apply --stat "$PATCH"
git apply --check --whitespace=error "$PATCH"
git apply --whitespace=error "$PATCH"
git status --short
```

已有该版本的干净检出时，可跳过 clone，进入自己的新工作树。不要只应用 `hooks.patch`：它还需要 Go 源文件。通用池以源码形式进入 `server/internal/daemon/firstturn`，不会给上游增加 Go 模块依赖。

## 2. 验证和构建

在刚才的 Multica 根目录中：

```sh
cd server
go test -count=1 ./internal/daemon/firstturn
go test -count=1 -v ./internal/daemon -run '^TestStandby'
go test -count=1 ./pkg/agent -run '^Test(CodexColdAndWarmTurnsShareLifecycle|CodexWarmPoolReuseAndTokenIsolation|WarmSessionPoolLifecycle|TaskEnvFileOverlay)$'
go build -o "$WORK/multica-pool" ./cmd/multica
"$WORK/multica-pool" --version
cd ..
```

集成测试使用合成任务、临时用户目录和本地 stdio 测试进程，没有真实模型请求。应看到 `TestStandbyRunTask` 通过：首次冷启动、空线程接管、原进程追问、新目录补位、重新载入配置、首次 Issue 根评论。还会检查错配与非私有配置。测试进程只在 Unix 测试文件中，生产构建仍由上游选择实际的 Codex 可执行文件。Windows 运行未验证。

## 3. 在自己的测试运行端启用

先按上游说明完成本机 Codex 与 Multica 登录，确认原版运行正常。使用独立测试环境，先停用该运行端原有 Daemon，避免两个执行器同时接单。真实任务可能产生模型费用。不要把试验二进制覆盖到系统安装路径。

```sh
(
  export MULTICA_WARM_POOL=1
  export MULTICA_CODEX_STANDBY=1
  # 可选：需要重启后自动预热时才指定。父目录必须是自己的私有目录。
  install -d -m 700 "$HOME/.multica-pool-demo"
  export MULTICA_CODEX_STANDBY_PROFILE="$HOME/.multica-pool-demo/first.local.json"
  "$WORK/multica-pool" daemon start --foreground
)
```

- 第一次没有配置时，首个符合条件的任务正常冷启动，同时学习这个成员、工作区、运行端、Agent、模型和内置技能的启动参数。每个 Daemon 只保持一个配置和一个空位。
- 不设置 `MULTICA_CODEX_STANDBY_PROFILE` 时只在内存中学习。指定时，先写入权限为 0600 的临时文件，再用同目录硬链接发布完整配置，不覆盖已有文件（文件系统不支持硬链接时只在内存中学习），不保存对话正文或任务凭据。文件含标识信息，请留在本机。不同的运行端请用不同路径。要更换模型或成员，重启并指定新的文件名。
- 配置有效且已缓存所需内置技能时，下一次启动可提前准备空线程。准备失败或空闲进程退出时，请求继续走原路径，后台按 1 至 60 秒退避补位，无需等待下一次请求。预热和正式接管时都会复核配置。
- 在日志中找到 `codex standby ready` 后，用同一成员新建一个会话发消息。出现 `codex first turn using prepared thread` 才表示首轮真的命中。只有 `warm session reused` 不足以证明首轮命中。重启 Daemon 后再做一次。
- 预热仅适用于内置 Codex、明确模型、发起人是运行端主人、首次普通 Chat 消息或符合条件的 Issue 根评论。原有会话继续走上游。自定义启动命令、模型覆盖、外部工具、额外技能、已有工作目录、本地项目目录和自动化任务等不走这条路径。当前支持无技能或单个已缓存的内置 `multica-platform` 技能。
- 登录项或后台服务未必继承终端环境变量。先用前台进程确认命中；不要把任何任务凭据写进配置。预热不会替代 Multica 自身的授权、会话存储和权限策略。

## 4. 关闭与撤回

前台按 Ctrl-C 停下测试 Daemon，再用原有方式启动原版 Daemon。请保留上面命令的圆括号：三个环境变量只在子 Shell 内生效，退出后父终端的原值（包括未设置状态）不变，无需手动 unset。

如需撤回刚才的未提交补丁，回到测试用 Multica 仓库根目录执行：

```sh
git apply --reverse --check "$PATCH"
git apply --reverse "$PATCH"
git status --short
```

如果已提交为独立提交，用 `git revert` 撤回该提交。配置文件在仓库外，撤回源码不会删除它或其他用户数据。

## 接入点

1. `daemon.go`：Daemon 启停、任务环境认领、将本轮运行说明交给 Codex。
2. `agent.go`：在 ExecOptions 上携带一次性线程与首轮说明。
3. `codex_process.go`：预热进程的任务环境保持未激活。
4. `codex.go`：先找原会话，再试空线程，再走正常冷启动。只有接管成功的首轮补入启动时缺少的说明。既有任务调度、工具调用、结果上报和后续会话生命周期沿用上游。

这个适配层基于 [Multica](https://github.com/multica-ai/multica)，遵循 [完整许可](LICENSE) 与 [署名文件](NOTICE)。
