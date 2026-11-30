# OpenFIR × sing-box 集成 —— 方案工作区

本目录是 OpenFIR 协议适配进 sing-box 的**设计评审与迭代工作区**（不是代码目录）。

## 文件

| 文件 | 说明 |
| :--- | :--- |
| [PLAN.md](PLAN.md) | **主方案**（草案 v0.1，724 行）：范围、架构、线协议 `openfir/2`、配置、文件级改动清单、阶段计划、测试、风险、待确认项 |
| [research/singbox-architecture.md](research/singbox-architecture.md) | 调研：sing-box 架构、注册机制、新增协议的 16 文件清单、schema/docs 管线、build tags |
| [research/singbox-connection-layer.md](research/singbox-connection-layer.md) | 调研：连接/传输层、listener 单端口 TCP+UDP 双栈、TLS/EKM、sing-mux、UoT、GSO 现状 |
| [research/openfir-wire-protocol.md](research/openfir-wire-protocol.md) | 调研：OpenFIR 逐字节协议、握手/密钥、FEC/CC、安全评审 W1–W13、可移植性清单 |

## 状态

- 阶段：**P0–P4 已完成**（2026-11-30）：TCP/UDP 数据道 + FEC/CC + UoT + multiplex + 文档 + 自动化 e2e/fuzz；详见 PLAN.md §16
- 调研：3/3 完成（源码阅读，未经编译验证——本机无 Go 工具链）
- 代码：`protocol/openfir` + `transport/openfir` + `option/openfir.go` + 文档 + `test/openfir_test.go` 已落地；单测/e2e/fuzz/跨平台编译均通过

## 迭代约定

1. 修改方案直接编辑 `PLAN.md`，在 §15 变更日志追加一行（日期 + 版本 + 变更摘要）。
2. 决策变更不要删除旧决策，标注 `superseded by vX` 保留历史。
3. 调研笔记只追加/更正，不随方案改动而重写。