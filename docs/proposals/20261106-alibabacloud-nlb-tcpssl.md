---
title: AlibabaCloud-NLB TCPSSL 配置支持
creation-date: 2026-11-06
last-updated: 2026-11-12
status: implemented
---

# AlibabaCloud-NLB TCPSSL 配置支持

## 目标与设计选择

为内置 `AlibabaCloud-NLB` 插件增加独立的 `TCPSSL` 开关和 `CertId` 配置。OKG 分配外部端口并生成 Service 注解，由阿里云 CCM 配置 NLB 监听。代码在 `feature/alibabacloud-nlb-tcpssl` 分支实现，尚未在 ACK/NLB 环境完成 TLS 连接验收。

`PortProtocols` 继续表达传输协议，TLS 是独立的监听选项。当前需求为单端口或所有 TCP 端口统一启用 TLS，客户已有实现也采用这一配置形式，因此本期选择全局开关。没有明确的逐端口选择需求，不为假设的混用场景扩展 `PortProtocols` 的语义。

| 维度 | 独立 `TCPSSL=true` | 逐端口 `7070/TCPSSL` |
|---|---|---|
| 配置含义 | 传输协议和 TLS 开关分开 | 同一字段表达传输协议与监听协议 |
| 当前需求 | 简洁，可沿用客户的字段名与配置形式 | 能满足，但需要改变配置写法 |
| 多端口 | 所有 TCP 端口统一启用 TLS，UDP 不受影响 | 可逐个选择哪些 TCP 入口启用 TLS |
| 实现 | 根据 TCP ServicePort 生成注解 | 还需将 TCPSSL 转换为 Service TCP 协议 |
| 动态端口 | 两种方案都必须映射到实际 Service port | 相同 |

只有确认需要同一 Pod 中的普通 TCP 与 TCPSSL 入口并存时，逐端口选择才有实际收益；多端口本身不要求逐端口配置。若后续出现该需求，再评估独立的端口选择参数及其与全局开关的关系。

本期不修改 CRD schema，不增加云 API 调用、TLS 就绪探测或注解模板机制；暂不扩展逐端口证书、SNI、双向 TLS等能力。

## 配置与语义

```yaml
spec:
  network:
    networkType: AlibabaCloud-NLB
    networkConf:
    - name: NlbIds
      value: "nlb-example"
    - name: PortProtocols
      value: "7070/TCP,8080/TCP,9090/UDP"
    - name: TCPSSL
      value: "true"
    - name: CertId
      value: "22293825-cn-hangzhou"
```

### TCPSSL

- 独立布尔配置，默认 `false`，通过现有 Go 布尔解析方式处理，建议填写 `true` 或 `false`；非法值返回参数错误。
- 为 `true` 时，所有 TCP 端口使用 NLB TCPSSL 监听；省略协议的端口按原有默认 TCP 行为处理，同样启用 TLS。UDP 保持 UDP。
- Service 的 `protocol` 和 `network-status` 协议字段保持 TCP/UDP 传输语义。NLB 终止 TLS 后，TCP 后端接收普通 TCP 流量。
- 开启时必须有非空 `CertId`、`NlbIds` 和至少一个 TCP 端口。仅有 UDP 端口时明确报错。
- 关闭只需设为 `false` 或移除该配置。已托管的 TLS 注解会清理，不需要同时删除证书参数。

### CertId

- NLB 使用的证书 ID，不接收证书内容或私钥。每个生成的 Service 内，所有 TCPSSL 监听共享这一证书配置。
- `TCPSSL=true` 时必须非空；启用期间修改证书 ID 会触发 Service 注解更新。
- `TCPSSL=false` 或未配置开关时，可以保留 `CertId`，其值不生效、不参与配置哈希，也不生成证书注解。再次开启时使用保留的证书。
- 证书存在性、权限、有效期和地域可用性由 CCM/NLB 校验，OKG 不增加证书查询逻辑。

### PortProtocols 与校验

`PortProtocols` 继续填写后端端口和传输协议，例如 `7070/TCP,9090/UDP`。不接受 `7070/TCPSSL`，解析时给出使用独立开关的提示，不将非法协议提交给 Kubernetes。

开启 TLS 时，在分配端口前校验端口范围 1–65535、格式、TCP/UDP 协议和重复后端端口。现有 ServicePort 按后端端口命名，不支持重复声明同一个后端端口。关闭 TLS 时，已有 TCP/UDP 配置的解析行为及配置哈希保持兼容。

`networkConf` 已有 name/value 结构，无需新增 CRD 字段。本期仅在 `AlibabaCloud-NLB` 插件支持上述参数，不自动扩展到其他插件。

## Service 注解生成

后端 7070 若分配到外部端口 50001，生成：

```yaml
metadata:
  annotations:
    service.beta.kubernetes.io/alibaba-cloud-loadbalancer-protocol-port: "tcpssl:50001"
    service.beta.kubernetes.io/alibaba-cloud-loadbalancer-cert-id: "22293825-cn-hangzhou"
    game.kruise.io/nlb-tls-managed: "true"
spec:
  type: LoadBalancer
  loadBalancerClass: alibabacloud.com/nlb
  ports:
  - name: "7070"
    port: 50001
    targetPort: 7070
    protocol: TCP
```

生成注解时筛选所有 TCP ServicePort，使用已分配的 `port`，不能使用后端 `targetPort`。多个 TCP 端口按 Service 端口顺序生成逗号分隔的 `tcpssl:<port>` 列表，UDP 不加入列表。

Service 更新成功、地址存在或 NetworkReady 均不证明云端 TLS 已就绪。实际异常应查 Service Events / CCM 日志，并通过监听配置与客户端 TLS 连接验收。

## 更新与兼容

保留原 `nlbConfig` 结构与基础配置哈希，TLS 开关和证书不参与哈希。它们通过实际 TLS 注解的差异识别更新，无需重复的哈希检测或逐端口 TLS 映射状态。

纯 TLS 更新直接使用已读取 Service 的端口生成注解，并通过 Merge Patch 修改必要的注解，不进入端口分配或 Service 重建。即使 Controller 重启后该 Service 没有恢复到端口缓存，换证书也不需要空闲端口，Service 的 spec、资源身份和网络禁用状态保持不变。

TLS Patch 携带读取时的 ResourceVersion；若期间 Service 已被其他请求更新，则返回冲突，避免旧请求覆盖新配置。沿用现有调用方的错误处理，不增加插件内部重试。

基础配置变更仍沿用原端口分配与构造逻辑。本期只补齐其更新所需的最小字段保留：将原有管理字段写到已读取的 Service，保留 ResourceVersion、ClusterIP、NodePort 及其他元数据，避免同次修改基础配置和 TLS 时丢失字段。没有新增健康检查清理或端口缓存恢复机制。

TLS 注解归属通过一个 Service 标识处理，避免升级时清理旧手工配置：

| 期望开关 | 已有 `nlb-tls-managed=true` | 行为 |
|---|---|---|
| 开启 | 任意 | 根据所有 TCP 端口写入 TLS 注解并设置标识 |
| 关闭 | 是 | 移除 TLS 协议、证书注解和标识 |
| 关闭 | 否 | 保留存量手工 TLS 注解 |

启用后 TLS 注解由 GSS 配置管理。基础配置与 TLS 分别调谐，注解被手工修改或丢失后恢复。关闭后无需保存旧证书或增加任务状态。

创建时只校验新增 TLS 配置，不提前收紧原 TCP/UDP 和健康检查的创建行为。删除只提取 `Fixed` 并执行原有清理规则，不因错误的 TLS 或健康检查参数拒绝删除；`Fixed=true` 的 GSS 查询和错误处理保持原逻辑。

沿用端口缓存和 Controller 启动恢复逻辑。端口增删或重新排序不属于本次能力扩展；缓存端口不足时返回明确错误，避免越界。

配置形式与客户自定义版本一致，但没有取得其源码，不能承诺两者配置哈希、托管标识及更新行为完全一致。迁移或回退后需核对 Service 和云端监听状态；旧 upstream 版本不识别开关，也不会自动清理 TLS 注解。CCM/NLB 协议切换和证书更新的流量影响需要实测。

## 验证与验收边界

- 保留原 TCP/UDP 解析和 Service 构造测试，验证启用 TLS、换证书、关闭及保留证书时均保持旧基础配置哈希。
- 验证非法开关、缺证书、仅 UDP、非法/重复端口和 `PortProtocols=TCPSSL` 的错误提示。
- 验证多 TCP 端口统一启用 TLS、默认 TCP、UDP 排除、不同 Pod 动态端口及 Controller 重启恢复。
- 使用本地 envtest API Server 验证创建、开启、换证书、保留证书关闭、再次开启、移除开关、注解漂移恢复与幂等；确认 API 分配字段和无关元数据保持不变，存量手工 TLS 注解保留。
- 回归验证禁用 Service 在 Controller 重启、端口池耗尽后换证书仍成功，且不改变 Service 端口。
- 验证并发换证书时旧 Patch 返回版本冲突、保留新证书，后续调谐仍可正常更新。
- 验证创建拒绝错误 TLS 配置；已存在的错误配置不阻止清理；`Fixed=true/false`、GSS 存在/删除/查询失败时保留原清理规则。
- ACK/NLB 验收仍需确认实际 CCM 版本、监听协议与证书、TLS 握手、后端普通 TCP 请求，以及协议/证书更新的流量影响。本地测试不能替代云端验收。

## 客户现场依据（2026-11-10）

现场集群部署自定义 `kruise-game-manager:tcpssl` 镜像，尚未取得对应源码。

测试 GSS 配置 `PortProtocols=7070/TCP`、`TCPSSL=true` 和证书 ID。其序号 0 Service 使用 `port: 32123`、`targetPort: 7070`、`protocol: TCP`，包含 `protocol-port: tcpssl:32123` 和证书注解。2026-11-06 19:48:05（北京时间）的 CREATE 审计确认，OKG 控制器在创建请求中携带上述注解，响应为 201，证明自动注解和动态端口映射已实现。

stable GSS 未启用 TCPSSL，其序号 0 Service 的 TLS 字段归于 `kubectl-annotate`（2026-11-04 15:08:09，北京时间），序号 1 Service 没有 TLS 注解。这支持存量手工配置的兼容需求，不能据此判断客户开关失效。

本次现场未取得云端监听与 TLS 连接证据，也未修改客户资源。客户源码的多端口、开关更新、证书变更与哈希行为仍待核对；本文明确规定的是本实现的语义。

## 代码与资料依据

- [NLB 插件](../../cloudprovider/alibabacloud/nlb.go)：`parseNlbConfig`、`consSvc`、`OnPodUpdated`、端口缓存及分配。
- [现有 NLB 测试](../../cloudprovider/alibabacloud/nlb_test.go)和 [TLS 测试](../../cloudprovider/alibabacloud/nlb_tls_test.go)。
- [配置深度哈希](../../pkg/util/hash.go)：保留旧结构形态以兼容存量配置。
- [OKG 网络插件文档](https://openkruise.io/zh/kruisegame/user-manuals/network)。
- [阿里云 CCM NLB 监听实现](https://github.com/kubernetes/cloud-provider-alibaba-cloud/blob/master/pkg/controller/service/nlbv2/listeners.go)：按 Service port 匹配 TCPSSL，证书由 Service 注解读取。
- [CCM NLB 监听 E2E](https://github.com/kubernetes/cloud-provider-alibaba-cloud/blob/master/test/e2e/testcase/service/nlbv2/listener.go)：包含 TCPSSL、证书更新与协议切换；作为上游能力依据，不替代目标发行版本验收。
