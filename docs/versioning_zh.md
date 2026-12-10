# 版本与兼容性策略

> 生效日期：2026-12-08
> 适用范围：`github.com/net-agent/flex/v4` 及后续 major
> 配套文档：[Go API 暴露面评估](api_surface_zh.md)、[开发者手册](manual_zh.md)、[安全契约](security_contract_zh.md)

本文是 flex 的**发布版本规则**。每次打 tag 前按 §7 的 checklist 执行，变更分类记录在发布说明中。

## 1. 原则

1. 使用 Semantic Versioning 的 `X.Y.Z` 三数字，但"兼容"以本项目的**承诺面**定义（§3），不按导出符号数量机械判定。
2. 版本号描述**发布事件**，不随提交或合并递增。
3. 已发布的 tag 不追溯。`v4.0.0` / `v4.0.1` 保持原样，从下一次发布起执行本策略。历史说明：`v4.0.0 → v4.0.1` 实际包含了新增公开 API（属于 minor 量级），不回改，但不应重复这种发版方式。
4. 宁可把一次发布做大，也不要把破坏性变更藏进 Z。同一条发布里只要包含一个 Y 变更，整体就是 Y；包含 X 就是 X。
5. Y 允许要求调用方做一行级代码迁移（例如替换一个已删除的 helper）。这是对严格 SemVer 的有意放宽，换取的优先级是**运行时行为/协议兼容优先于源码零改动**；不愿意接受这种迁移时，应按 X 处理。

## 2. 三数字语义

| 位 | 何时递增 | 典型变更 | 重置 |
| --- | --- | --- | --- |
| **X** | 承诺面被破坏且无等价替代 | 删除承诺面 API 且没有等价替代；修改承诺面签名或运行时语义（错误、默认值、状态机）；wire/handshake 不兼容；模块路径迁移（v4 → v5） | `X+1.0.0` |
| **Y** | 向后兼容的增强，或**有迁移路径的源码级删除** | 新增导出 API/配置项/命令；Deprecated 但不删除；删除承诺面 API 但提供等价替代（调用方做一行级迁移）；删除已弃用/空实现占位 API；删除已被生产代码或用户文档引用的附带面符号 | `X.Y+1.0` |
| **Z** | 内部修复与清理 | bug/安全/性能修复；内部重构；日志、测试、文档、依赖升级；删除附带面上的**零引用死代码** | `X.Y.Z+1` |

重置只发生在更高位变化时：

- `4.3.7` + X → `5.0.0`
- `4.3.7` + Y → `4.4.0`
- `4.3.7` + Z → `4.3.8`

### 2.1 预发布

- 候选版本用 `-rc.N`：`v4.1.0-rc.1` → `v4.1.0-rc.2` → `v4.1.0`。
- 大版本灰度用 `-beta.N` / `-alpha.N`：`v5.0.0-beta.1`。
- 正式版不带后缀；预发布序号在转正后消失。
- Go 的 `@latest` 和常规 `go get -u` 不会自动选择预发布版本，适合先给 v5 做小范围验证。
- 构建元数据（`+deadbeef`）不参与排序，不能用来区分发布。

### 2.2 Go module 约束

- v2 及以上必须带路径后缀。`v5.0.0` 要求 `module github.com/net-agent/flex/v5`，不能只是在 `go.mod` 为 `/v4` 的模块上打 `v5.0.0` tag。
- tag 一旦被 Go proxy / sumdb 收录就不可变。发坏了只能发下一个补丁；必要时在 `go.mod` 中 `retract` 坏版本，让 `go get` 避开它。
- 打 tag 前确认 `git describe`、`go.mod` 路径和 `go list -m` 结果一致。

## 3. 承诺面分层

| 层 | 定义 | 版本含义 |
| --- | --- | --- |
| **Contract（承诺面）** | 用户文档（README、manual）中出现的用法、示例、作为文档化入口的参数/返回/回调类型；文档化的行为契约；wire 协议 | 变更需要 X，或满足 §4.1 的 Y 例外 |
| **Incidental（附带面）** | 导出但不在用户文档中，库内生产路径也不依赖；下游可能偶然发现 | 按引用情况归 Y 或 Z |
| **Internal（内部面）** | `internal/` 包、非导出标识符、`_test.go` | Z |

判定细节：

1. **贡献者文档不是用户文档。** 架构、review、logging 设计等文档只描述实现，出现在其中的导出符号默认仍属附带面。
2. **"有 Go doc 注释"不等于承诺面。** 承诺面要求该符号能表达文档化的工作流；仅为了满足导出规范而写的注释不算。
3. **被文档化入口返回或回调传入的类型属于承诺面。** 例如 `*stream.State`（`node.Trace`）、`*switcher.Context`（`OnContextStart/Stop`）。但该类型的**非文档化成员**默认仍属附带面。
4. **文档化的错误哨兵和默认值属于承诺面**（如 `ErrSessionDisconnected`、`SetConnectTimeout` 的默认 15s）；仅因导出而存在的错误属于附带面。
5. **测试专用导出不算承诺面。** 测试引用不构成兼容承诺，但删除时仍要在 changelog 中列出。

## 4. 变更分类流程

按顺序回答，命中即停：

1. 是否改变 wire 格式、握手或新旧节点互通？ → **X**
2. 是否删除/修改承诺面 API？
   - 删除且无等价替代，或修改运行时语义 → **X**
   - 删除但有等价替代且运行时行为不变（源码级迁移）→ **Y**，需满足 §4.1
3. 是否删除附带面符号？
   - 被库内生产代码或用户文档引用 → **Y**
   - 零引用（生产代码与用户文档均为零；测试引用不算） → **Z**
4. 是否新增兼容能力？ → **Y**
5. 其余内部变更 → **Z**

### 4.1 Y 等级的源码级删除

必须同时满足：

- 变更说明给出**等价替代**或明确的删除指引（changelog 中有迁移片段）；
- 不改变任何运行时行为；
- 不涉及 wire / 协议；
- 维护者在 §5 记录该决定。

目标已经过 Deprecated 周期是加分项，但不是硬性条件；反过来，如果维护者不愿意要求调用方迁移，或替代方案会改变调用方式/语义，仍按 X 处理。

### 4.2 判定示例

| 变更 | 分类 | 理由 |
| --- | --- | --- |
| 新增 `Session.WaitOnline(ctx)` / `DialContext` | Y | 纯新增，旧用法继续可用 |
| 删除 `wire.Registry` | **Z** | 附带面；库内生产零引用，用户文档无引用；仅 contributor 文档与自身测试提到（见 §5） |
| 删除 `packet.VERSION`、`node.ErrLocalPortUsed` 等零引用导出 | Z | 附带面死代码 |
| 删除 `Session.WaitReady` | Y | 文档化 API，但文档已给出 `GetState`/`OnStateChange` 替代路径，无运行时行为变化 |
| 删除 `SetEnableFairConn` | Y | 文档化 no-op 占位，调用方只需删掉一行 |
| 修改 `Dial` 在重连中的返回语义 / 默认退避 | X | 行为契约变化 |
| `handshakeVersion` +1，旧节点无法接入 | X | wire 不兼容 |
| 内部 helper / 死代码清理 | Z | 无导出面变化 |
| 把包移入/移出 `internal/` | 改 import 路径（外部可见性变化）→ X；仅内部实现调整 → Z | 模块可见性变化 |

## 5. 已记录的分类决定

追加式记录；新的决定写在最上面。

| 日期 | 变更 | 分类 | 理由 / 约束 |
| --- | --- | --- | --- |
| 2026-12-10 | 新增 `Session.DialContext` / `Session.PingDomainContext` | **Y** | 纯新增：`Dial`/`PingDomain` 的签名、fail-fast 语义和错误面均不变；新接口复用同一份 ctx 化执行路径，仅在 Node 断开时等待重连重试。已写入 manual 与 README，属于承诺面新增 |
| 2026-12-08 | 删除 `wire.Registry` 子系统 | **Z** | 附带面：库内生产代码零引用，用户文档无引用，仅出现在贡献者文档与自身测试中。发布说明必须列出 "removed unused exports: wire.Registry"；若发现下游真实使用，停止发布并重新评估（恢复或按 X 处理） |
| 2026-12-08 | 删除 `Session.WaitReady`、`Session/Server.SetEnableFairConn` | **Y** | 用户文档中出现过，属于承诺面；两者都属于源码级删除：`WaitReady` 的替代是 `GetState`/`OnStateChange`，`SetEnableFairConn` 本身是 no-op。不改变运行时行为，不涉及 wire；changelog 必须给出迁移片段。与 Z 变更一起发布时整体按 Y |

维护者可以在发布 checklist 中显式 override 分类，但必须写明理由并进入本表。

## 6. 协议版本与模块版本

`handshakeVersion`（当前为 4）是 wire 互通版本，与模块 X 相互独立：

| 模块版本 | handshakeVersion | 可互通节点 |
| --- | --- | --- |
| v4.x | 4 | v4.x |
| v5.x（无协议变更） | 4 | v4.x 与 v5.x 在 wire 层互通，Go API 不同 |
| v5.x（协议变更） | 5 | 仅 v5.x |

规则：

- 只有 wire 不兼容时才递增 `handshakeVersion`；API-only 的 major 不强制递增。
- 当前握手是严格相等校验（`req.Version != handshakeVersion` 直接拒绝），所以 wire 变更意味着**全量节点同时升级**。如果希望 minor 也能演进协议，需要先增加 capability / version range 协商；否则一律按 X 处理。
- 大版本发布说明必须写清 relay、agent 的升级顺序和回滚方式。

## 7. 发布 checklist

- [ ] 逐项填写变更分类（§4），确认版本号与最高位一致
- [ ] 承诺面 API 变更已同步更新 [api_surface_zh.md](api_surface_zh.md) 与用户文档
- [ ] 运行 `scripts/verify.sh`（gofmt / vet / race / 覆盖率 ≥95%）
- [ ] 运行 `scripts/check-docs.sh`（陈旧 API、examples、Example 测试）
- [ ] 用 `apidiff` / `gorelease` 对比上一个 tag 的导出 API；逐项对照 §5 分类，无法归入 Y 的删除/签名变化必须升 X
- [ ] 写 CHANGELOG：Breaking、Migration、Added、Fixed 分区；Y 例外必须在 Migration 中给出替换写法
- [ ] 从 `main` 打 annotated tag：`git tag -a vX.Y.Z -m "..."`，推送 tag
- [ ] `go list -m -versions github.com/net-agent/flex/vN` 验证 proxy 可见
- [ ] 发布后不移动 tag；坏版本发新补丁，必要时 `retract`
- [ ] 更新 §5 决策记录与 api_surface 清单

## 8. 当前批次（2026-12）

| 变更 | 分类 |
| --- | --- |
| 内部死代码 / 测试专用 helper 清理 | Z |
| `wire.Registry` 删除 | Z |
| `packet.DNSIP/VERSION/...`、`node.ErrLocalPortUsed/...`、`switcher.ServerError` 等零引用导出删除 | Z |
| `Session.WaitReady`、`SetEnableFairConn` 删除 | Y |
| `Session.DialContext`、`Session.PingDomainContext` 新增 | Y |

结论：

- 整批一起发布 → **`v4.1.0`**（含 Y 变更）。
- 只发 Z 子集 → `v4.0.2`，但必须把两个 Y 变更拆分出去或恢复为 deprecated shim；不能把 Y 混进补丁。
- 下面的 v5 工作（API 暴露面收敛）按 [api_surface_zh.md](api_surface_zh.md) 单独规划。
