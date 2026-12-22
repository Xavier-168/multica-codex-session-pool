# Multica Codex Session Pool

给 [Multica v0.16.0](https://github.com/multica-ai/multica/tree/v0.16.0) 加一条 **Codex 新会话首轮预热**路径。第三方源码接入包，默认关闭。只改本地 Daemon 和 Agent 后端，不改 Web、数据库或 API 服务。

如果你是看了《从 25 秒到 3 秒》来的，最值得先看的只有两处：

- [一个空位如何被并发请求安全取走](pool/slot.go)：取走即转移所有权，后台补一个新的；拿不到就走原路径。
- [Codex 怎么只启动、不发消息](multica/_overlay/pkg/agent/codex_prepared.go)：提前跑到 `thread/start`，真实任务到达并通过检查后才做 `turn/start`。

**想直接接入？** 看 [安装、测试、启用与撤回](multica/README.md)。想做自己的 Agent 平台？只取 [pool/](pool/) 即可，Go 1.22+，没有外部依赖。

## 原来已经有池，为什么还要多一个空位？

Multica 自带的 [WarmSessionPool](https://github.com/multica-ai/multica/blob/v0.16.0/server/pkg/agent/warm_pool.go) 可以让同一个会话的下一轮继续使用已启动的进程。但新会话还没有可恢复的线程 ID。这里将一部分初始化移到点击发送之前。

```text
空闲时    启动 codex app-server → initialize → initialized → thread/start → 等待
                                                                        │
新消息    真实任务 → 校验人、机器、配置和目录 ── 命中 ──────────────────┘
                        │                         ↓ 取走后立即补位
                        └── 未命中 → 正常冷启动   注入本轮说明和用户消息
                                                  ↓
                                    turn/start → 原生事件流 → Multica
                                                  ↓
                                    追问交给原有的 WarmSessionPool
```

这里的空位只容纳 **一个没发过消息的线程**。已经发过消息的进程不退回空位。两个用户同时开始新会话，也不会轮流使用同一个对话。预热不构造假消息、不提交模型轮次；CLI 初始化仍可能访问服务、加载配置或消耗机器资源。

## 实验里的时间怎么读

| 原工作台实验 | 新会话：消息入库到回复入库 | 同会话追问 |
| --- | ---: | ---: |
| 原始流程 | 24.73 s | — |
| 程序准备上下文、接管回帖 | 11.13 s | 2.01 s |
| 再加空线程预热，第一次 | 2.71 s | 1.26 s |
| 重启后等预热完成，再测 | 3.06 s | 1.22 s |

以上是原工作台的几次单独记录，**不是本仓库的基准测试或性能承诺**。前一段优化减少了让模型逐次读取任务、手工回帖的往返；后一段才是预热。这里发布的是后一段及其首轮输入衔接，沿用上游任务和消息处理，不包含私有工作台、自动回帖服务、业务规则或数据。安装补丁不会自动复现前一段优化。

## 先读代码，不必先部署

在仓库根目录运行：

```sh
go test -v ./pool
```

这个测试只验证单槽并发、补位、失败与关闭，不会拉起任何已安装的模型 CLI。接入后的集成测试会跑 Multica 真正的 `Daemon.runTask`，用本地协议测试进程替代 Codex；详见 [测试说明](multica/README.md#2-验证和构建)。

| 要改什么 | 从哪里看 |
| --- | --- |
| 换成另一个 CLI | [通用 Slot](pool/slot.go) 接受 prepare、dispose、match；已使用进程归调用方 |
| 决定哪些任务可接管 | [standbyKey / takeCodexStandby](multica/_overlay/internal/daemon/codex_standby.go) |
| 保留已经锁定的独立工作目录 | [BindStandby](multica/_overlay/internal/daemon/execenv/standby.go) |
| 看具体插到上游哪几处 | [hooks.patch](multica/hooks.patch)，这只是接线片段，完整补丁由脚本生成 |
| 检查有没有提前发消息、串会话 | [Daemon 集成测试](multica/_overlay/internal/daemon/codex_standby_test.go) |

## 来源和许可

这是基于 [Multica](https://github.com/multica-ai/multica) 的非官方集成，使用 [Codex App Server 协议](https://developers.openai.com/codex/app-server/)。独立的通用会话池按 [MIT](pool/LICENSE) 提供；涉及上游的接入部分遵循完整 [Multica License](multica/LICENSE)，保留 [NOTICE](multica/NOTICE)。请区分两者，尤其是托管、嵌入和署名条款。
