# Hysteria2 部署逻辑剥离方案（待审核）

> 目标：把 Hysteria2 的「部署杂活」（下载二进制 / 生成配置 / 建 systemd / 启停）从 trojan-go 的主部署链路中剥离出去，做成独立、可选的安装入口；同时保留「认证回调」这一账号耦合线，保证 trojan 与 hysteria 仍是同一套用户体系。

---

## 1. 背景与结论

**结论**：剥离，但不彻底断开。保留 `handleHysteriaAuth`（认证回调），剥离「下载 + 配置 + systemd + 启停」四类部署杂活。

剥离后：
- `install.sh` 只负责 trojan-go 微服务（gateway / admin / control / data-plane）+ 订阅配置；
- Hysteria2 由独立的 shell 脚本（`install-hysteria.sh`）和 trojan CLI 的独立菜单项分别承载；
- 两者共用同一套 MySQL 用户（通过 auth 回调），账号不割裂。

---

## 2. 现状耦合分析

Hysteria2 代码分布与耦合分类：

| 位置 | 内容 | 性质 | 处理 |
|------|------|------|------|
| `internal/webserver/nodes.go` | `handleHysteriaAuth`（认证回调，查 MySQL 用户表） | 核心耦合 | ✅ 保留 |
| `internal/webserver/subscription.go` | 订阅里生成 hysteria 节点 | 核心耦合 | ✅ 保留 |
| `internal/webserver` + `configs` 表 | `hysteria_enabled/port/up/down/masquerade` 配置 + 面板卡片 | 核心耦合 | ✅ 保留 |
| `scripts/install.sh` | `ensure_hysteria_binary` / `generate_hysteria_config` / `create_hysteria_service` / 启停 / 清理 / 端口检查 | 部署杂活 | 🔧 剥离 |
| `cmd/trojan/actions/install.go` | `InitDeployMaster/Worker` 内联 hysteria 下载+配置+启动 | 部署杂活 | 🔧 剥离 |
| `cmd/trojan/actions/deploy_common.go` | `deploymentUnitContents` / `deploymentServiceNames` / `configureAndStartDeployment` 携带 `hysteriaEnabled` 参数 | 部署杂活 | 🔧 剥离 |
| `cmd/trojan/actions/deploy_config.go` | `buildHysteriaConfig`（生成 hysteria.yaml） | 可复用 | ♻️ 复用（移入独立入口） |

关键事实：认证回调接口 `POST /control/v1/hysteria/auth` **不需要内部令牌**，仅靠 control 服务监听在 127.0.0.1 保护，剥离后无需额外鉴权改造。

---

## 3. 方案 A：install.sh 剥离（新增 install-hysteria.sh）

### 3.1 新增 `scripts/install-hysteria.sh`

职责单一，仅四件事（从 install.sh 平移）：

1. **下载/校验二进制**：平移 `ensure_hysteria_binary`（`apernet/hysteria`，按架构判断 + 下载 + 执行校验）。
2. **生成配置**：平移 `generate_hysteria_config`，auth 继续指向 `http://127.0.0.1:8082/control/v1/hysteria/auth`。
3. **建 systemd**：平移 `create_hysteria_service`（`trojan-go-hysteria.service`）。
4. **启停 / 重启 / 卸载**：`start / stop / restart / remove` 子命令。

入参沿用 `--config=config.conf`，从同一份 config 读 `hy2_*` 参数（端口 / 带宽 / 伪装 URL），**不新增配置格式**。证书路径与 control 地址沿用 `install.sh` 的约定（`/mnt/trojan-go/certs`、`127.0.0.1:8082`）。

### 3.2 install.sh 瘦身（删除项）

- 删函数：`ensure_hysteria_binary`、`generate_hysteria_config`、`create_hysteria_service`；
- 删调用点：`detect_or_build_binaries` 里的 `ensure_hysteria_binary`、`generate_service_configs` 里的 `generate_hysteria_config`、`setup_systemd` 里的 `create_hysteria_service`；
- 删 `enable_and_start_services` 里的 `trojan-go-hysteria`；
- 删 `cleanup` 里 hysteria 的 unit 清理与 `hysteria` 进程名 kill；
- 删端口检查里的 `hy2_port`。

### 3.3 install.sh 保留（不删）

- `hy2_*` 配置项解析（面板 Hysteria2 卡片 + 订阅还要用）；
- 「订阅是否带 hysteria 节点」逻辑（读 `configs` 表，与部署脚本无关）。

---

## 4. 方案 B：trojan CLI 独立菜单项

### 4.1 新增独立菜单项

在 `cmd/trojan/main.go` 的「服务运维与部署」菜单新增：

```
{ Label: "安装 Hysteria2",   Action: actions.InitHysteria }
{ Label: "卸载 Hysteria2",   Action: actions.UninstallHysteria }
```

### 4.2 新增 `InitHysteria` / `UninstallHysteria`

`InitHysteria()`（新文件 `cmd/trojan/actions/hysteria.go` 或并入 install.go）：
1. 交互读取 hy2 参数（端口 / 上下行带宽 / 伪装 URL），或从已部署的 trojan-go 配置目录读取证书与 control 端口；
2. 复用 `installHysteriaBinary`（下载 + SHA-256 校验）；
3. 复用 `buildHysteriaConfig`（生成 hysteria.yaml）；
4. 写 `hysteria.service` unit；
5. 启动并验证。

`UninstallHysteria()`：停服务 + 删 unit + 删 `/usr/local/bin/hysteria` + 删 `hysteria.yaml`（**不碰数据库与 trojan-go 服务**）。

### 4.3 InitDeployMaster / InitDeployWorker 瘦身

- 删除内联的 hysteria 块（下载 + 生成配置 + 写文件，约 `install.go` 的 401-429 与 659-684 两段）；
- `configureAndStartDeployment` 的 `hysteriaEnabled` 实参改为 `false`（或删除该参数），`ReloadHysteria` 改为 `false`；
- `deploymentUnitContents` / `deploymentServiceNames` 中的 hysteria 分支删除或改为由独立入口单独生成。

> 说明：trojan CLI 的一键部署与 install.sh 是两套平行的部署方式，本次两者都剥离，避免重复维护。

---

## 5. 顺带修复

- **修复**：当前 `hy2_enabled=true` 时，hysteria 二进制下载失败会 `error "部署已中止"`，把整个 trojan-go 部署一起带崩。剥离后此问题自然消失——trojan-go 部署不再依赖 hysteria 下载。
- **卸载能力**：补充此前缺失的 `UninstallHysteria`，可干净移除 hysteria。

---

## 6. 兼容性与迁移

- **43 服务器现状**：hy2 本来就是关闭状态，无需迁移，install.sh 改完即可。
- **已有 hysteria 的机器**：`install-hysteria.sh` 与 `InitHysteria` 对「二进制已存在 / unit 已存在」走复用逻辑（沿用现有判断），重跑安全。
- **账号体系**：认证仍走 `handleHysteriaAuth`，trojan 与 hysteria 用户保持同一套，无割裂。

---

## 7. 风险与回滚

- **风险**：低（纯部署脚本/CLI 菜单拆分，不触碰 trojan-go 服务端逻辑与数据）。
- **回滚**：改动拆成独立提交，`git revert` 单条即可回退。
- **验证点**：
  1. 去掉 hysteria 后，`install.sh` 全流程（主节点 / 从节点）部署 trojan-go 微服务正常；
  2. `install-hysteria.sh --config=... ` 能独立完成 hysteria 安装、启停、卸载；
  3. trojan CLI 菜单「安装 Hysteria2」能独立完成安装，卸载后 trojan-go 不受影响；
  4. 面板 Hysteria2 卡片与订阅节点生成不受影响。

---

## 8. 实施顺序

1. 方案 A（install.sh 剥离 + install-hysteria.sh）；
2. 方案 B（trojan CLI 独立菜单项 + 瘦身）；
3. 顺带修复与卸载能力；
4. 本地 `bash -n` 校验 install.sh / install-hysteria.sh，`go build` 校验 trojan CLI；
5. 提交并推送 buildtest 分支。

---

### 待确认

- [ ] 方案整体是否认可？
- [ ] trojan CLI 菜单项命名（「安装/卸载 Hysteria2」）是否 OK？
- [ ] `install-hysteria.sh` 是否也要支持 `--worker`（从节点也装 hysteria），还是只做主节点？
