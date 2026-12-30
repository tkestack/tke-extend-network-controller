# 版本说明

## v2.7.1 (2026-12-30)

- 修复：控制器为 OKG `GameServerSet` 添加/移除 finalizer 时会抹掉新版 OKG 字段。此前通过 `Update` 整体写回对象，而对象是按依赖的旧版 kruise-game 结构体反序列化的，结构体中不存在的字段（如 OKG v1.2.0 的 `spec.updateStrategy.rollingUpdate.completionPolicy`）会被静默删除，表现为 `last-applied-configuration` 中有该字段但 `spec` 中没有。现改为带乐观锁的 merge patch，仅修改 `metadata.finalizers`。

## v2.7.0 (2026-12-09)

- 修复：批量更新 Pod 时端口重复分配与冲突不自愈。端口分配记录新增持有者 UID 校验，阻止滚动更新后过期 cleanup 或 status 回滚误释放他人端口；分配失败时事务性释放已分配端口；`EnsureLbIds` 移出 LB 时保留历史占用，避免重新加入后遗忘占用；按需查询跨池 CLB 占用，避免多池共享 CLB 重复分配同一端口；Leader 启动时基于 CPB/CNB `status.portBindings` 重建内存分配表并每 5 分钟全量对账，冲突时保留最早绑定并对其余绑定触发重分配；监听器复用、删除及解绑前校验归属，删除仅按 `status.listenerId` 执行，预创建模式仅解绑本代后端 target；批量 `CreateListener` 按 L4 物理端口前置去重，避免单条重复拖垮整批；`Bound` 状态每 10 分钟周期漂移自愈（冲突冷却 1 分钟），修复 `TCPUDP` / 多池部分冲突丢弃后跳过重分配的问题。
- 修复：删除端口池时误删池外监听器及删池后控制器 panic。清理已有 CLB 监听器时同时校验名称为 `TKE-LISTENER` 且端口完整落在池范围内（未设 `endPort` 时上界取 65535），跨界端口段保留并记录事件；端口池已删除/删除中/分配器未就绪分别处理，删除端口池时按池排空在途操作并保护解绑流程，避免空指针导致进程退出。
- 变更：Webhook 允许同时配置 `spec.listenerQuota` 与 `spec.endPort`（仍保持 `listenerQuota` 与 `autoCreate.enabled=true` 互斥）。
- 变更：开源镜像默认仓库由 `imroc/tke-extend-network-controller` 切换为 `hyzhou/tke-extend-network-controller`。

## v2.6.0 (2026-08-31)

- 变更：新增 `environment` 配置，仅支持 `prod` 与 `test`，默认 `prod`，替代已移除的 `cloudAPI.endpointSuffix`；测试环境无需再通过域名后缀间接表达。
- 修复：云 API 默认改走内网域名 `<service>.internal.tencentcloudapi.com`，并移除 chart 中固定解析云 API 域名的 hostAlias。此前默认使用公网域名并依赖 hostAlias 将其解析到内网 IP，访问密钥网络访问限制策略无法按“专有网络”策略识别该流量；改用内网域名后，可在访问密钥的专有网络策略中选择集群所在地域和 VPC，并放行控制器访问云 API 的 VPC 内网源 IP 或网段。域名解析交给集群 DNS，不再固化内网 API IP。

## v2.5.2 (2026-08-17)

- 修复：chart 内置 CRD 与代码不一致。v2.5.0 升级 controller-tools 到 v0.21.0 并重新生成 CRD（新增 `addressIPVersion` 等字段），但 chart 内置的 CRD 模板未同步，仍为 v0.15.0 版本——通过 chart 安装/升级的集群缺少这些字段，controller 写入 status 时新字段会被 API Server 静默剪枝，只能回退到每次查询 CLB 兜底（额外云 API 调用）。本次将最新 CRD 同步到 chart，升级后自动应用，存量 binding 后续 reconcile 会自动补全字段。
- 新增：支持测试环境云 API 域名。新增 `cloudAPI.endpointSuffix` 配置，非空时（如测试环境填 `test`）SDK 将 clb/vpc/cam/tag 四个云 API client 的 endpoint 指向 `<service>.<suffix>.tencentcloudapi.com`，hostAliases 同步按后缀渲染测试域名；默认留空，行为与现网完全一致。

## v2.5.1 (2026-08-04)

- 性能优化：大规模 CLB 端口映射收敛速度提升。针对游戏房间场景批量扩容（200~900+ Pod × 16 监听器/Pod）下收敛耗时过长的问题，优化批处理链路：
  - `GetLBAddressIPVersion` 增加 `sync.Map` 缓存 + `singleflight` 并发单飞，消除每次 reconcile 重复调用 `DescribeLoadBalancers`（200 Pod 场景 1700+ 次→0 次）。
  - 去掉 `BatchRegisterTargets`/`BatchDeregisterTargets` 后多余的 `Wait()` 轮询（同步接口无需等待 `DescribeTaskStatus`），每批节省 ≥100ms。
  - 批量粒度 20→500（CLB 侧确认的真实单次上限），减少 per-LB 锁串行批次数。
  - 批处理通道容量 100→800，匹配 `maxAccumulatedTask` 缓冲需求，避免高并发入队阻塞。
- 修复：CLB desState 冲突（`FailedOperation.ResourceInOperating`）导致 CPB 绑定失败。批量 500 后单次操作在 CLB 上执行时间长，per-LB 锁释放后连续写操作撞上 CLB desState 未恢复窗口。`ApiCall` 对写操作增加指数退避重试（最多 5 次，500ms→8s）。
- 修复：大规模缩容时删除监听器竞态导致 CPB 卡在 Deleting 状态。并发批量删除同一 CLB 监听器时部分 `ListenerId` 已被其它批次删除，`ErrOtherListenerNotFound` 被误判为致命错误导致 finalizer 无法移除。改为走按端口慢路径兜底（重新查询最新 listenerId 再删，已不存在则忽略）。

## v2.5.0 (2026-07-29)

- 新特性：支持 IPv6 CLB 全链路。端口池支持创建 IPv6 类型的公网 CLB，自动将后端 Pod/Node 的 IPv6 地址注册到 CLB，实现 CLB VIP (IPv6) → Pod IPv6 地址的全链路 IPv6 通信。既可使用已有 IPv6 CLB（通过 `exsistedLoadBalancerIDs` 指定），也可通过 `addressIPVersion: IPv6FullChain` 自动创建。超级节点场景下 Pod 加注解 `tke.cloud.tencent.com/need-ipv6-addr: "true"` 即可获得 IPv6 地址，无需双栈集群。
- 修复：取消当指定子网（`subnetId`）时自动将 CLB 转换为内网类型的自动创建逻辑。此前指定子网会触发内网 CLB 自动创建，与 IPv6 场景（IPv6 CLB 只支持公网）冲突，现移除该自动转换逻辑。
- 升级：controller-tools 升级到 v0.21.0，重新生成 CRD（`addressIPVersion` 等新字段同步到 CRD schema）。
- 升级：Go 依赖升级到最新版本。
- 升级：Dockerfile 构建镜像升级到 Golang 1.26。

## v2.4.3 (2026-07-09)

- 修复：IP 复用导致 OtherTargetBound 死锁。VPC-CNI 非固定 IP 场景下，Pod 创建后 IP 变更，旧 IP 被其它 Pod 复用时，controller 想把 CLB 后端从旧 IP 更新为新 IP，但发现旧 IP 已属于另一个 Pod，OtherTargetBound 保护逻辑直接放弃纠正，导致端口永久指向错误 Pod，流量不可达。修复方式：收敛冲突判定，只有当持有旧 IP 的对象通过自己的 CLBBinding 合法占用了同一监听器时才保护（真冲突），否则视为历史残留，允许安全清理并替换为当前 Pod 真实 IP。CLBPodBinding 和 CLBNodeBinding 均适用。
- 新增：端到端测试框架（`make e2e`），基于 Ginkgo 在真实 TKE 集群中验证 CLB 端口映射全流程，覆盖 15 个测试用例，包括多协议映射、端口段映射、LB 分配策略、黑名单、自动扩容等场景。

## v2.4.2 (2026-06-30)

- 修复：预创建监听器模式下，绑定使用了未预创建的协议（如配置 `tcp` 但绑定用 `udp`）时报明确错误而非走动态创建路径。此前预创建监听器会占满 CLB 监听器配额，未预创建协议的绑定会动态创建监听器撞上配额上限，报难以定位的 `LimitExceeded`；现改为直接报 `protocol X is not precreated` 并提示检查 `listenerPrecreate` 配置，且在分配端口阶段即拦截，不占用端口。
- 修复：预创建监听器分批创建，避免数量超过 50（CLB `CreateListener` 单次 `Ports` 上限）导致创建失败。此前仅修复了动态创建监听器场景的分批，本次补齐预创建监听器场景，单 CLB 预创建监听器数量不再受单次 API 限制。
- 修复：端口池扩容逻辑，改为分配端口失败时被动触发扩容。原有基于 `CanAllocate` 的 dry run 只检查能否分配 1 个端口，无法预知下一次分配所需端口数（如单个 Pod 需要 100 个端口），导致端口范围耗尽后无法触发扩容。
- 修复：端口池扩容竞态导致重复创建 CLB。CLB 创建期间（约 10 秒）存在竞态窗口，Binding 持续分配失败会重复触发扩容。改用一次性原子标记吸收竞态请求，CLB 创建后立即加入分配器缓存，既防止重复创建又不阻塞端口真正不足时的合法扩容。
- 修复：显式设置 `endPort`（端口段监听器）时无法扩容 CLB 的问题。
- 修复：`ensureListener` 在 CLB 不存在分支移除 binding 时未清理监听器导致监听器泄露。
- 增强：CLBPortPool 删除时兜底清理已有 CLB 上的监听器。异常场景（Pod force delete、控制器重启中断 cleanup、CLB API 暂时性失败等）下 CLBPodBinding 的 finalizer 可能未清理监听器，端口池删除时增加兜底逻辑，遍历已有 CLB 上名称为 `TKE-LISTENER` 的监听器并删除，避免监听器残留。
- 修复：移除 finalizer 时忽略资源已删除的 NotFound 错误，避免资源已删除时报错。
- 修复：将 CAM 的 API 域名加到 deployment 的 hostAliases 中，避免无公网环境启动 controller 失败。
- 修复：支持 CVM 加成的原生节点（providerID 为 `tencentcloud://ins-` 前缀）。此前 `IsNativeNode` 用 `tencentcloud://kn-` 前缀强匹配判断原生节点，CVM 加成的原生节点被误判为非原生节点，导致其上的 Pod 无法完成 CLB 后端绑定，cpb 卡在 `NodeTypeNotSupported`。改为通过 Machine CR 的 `status.nodeRef.name` 确认原生节点身份。

## v2.4.1 (2025-12-09)

- 主要是一些 bugfix。

## v2.4.0 (2025-12-08)

- 新特性：端口池支持预创监听器，可大幅提升 Pod 的 CLB 端口的映射速度。
- 修复：引入腾讯云标签对账，避免自动创建 CLB 时出现 CLB 泄露问题。
- 修复：解决端口池自动创建 CLB 默认放通安全组不生效问题。

## v2.3.7 (2025-08-13)

- 性能优化：绑定 rs 时无需等待任务成功（BatchRegisterTargets 接口为同步任务，无须调用 DescribeTaskStatus 查询任务状态，移除这个查询，每次绑定 rs 时可减少一次 API 调用）。

## v2.3.6 (2025-08-12)

- 日志优化：调整一些日志级别。
- 性能优化：CLB监听器维度异步任务轮询间隔从1s调整为100ms。
- 修复：分页查询 CLB 信息，避免端口池超 20 个 CLB 时无法正常扩容。

## v2.3.5 (2025-08-11)

- 日志优化：输出必要的 API 调用和耗时统计信息至 INFO 级别，便于问题排查和性能分析。

## v2.3.4 (2025-08-07)

- 修复：避免当 clb 底层性能出问题时绑定 rs 失败（没有错误码）误以为绑定成功而将映射结果写入 pod 注解的问题。

## v2.3.3 (2025-08-04)

- 优化chart：vpc 接口调用走内部地址，不依赖公网。

## v2.3.2 (2025-07-06)

- 修复端口分配冲突问题。
- 修复当端口分配冲突可能导致的 worker 卡住问题。

## v2.3.1 (2025-06-25)

- 改进一些日志打印。
- go modules 重命名为当前 github 仓库地址。
- 完善文档。

## v2.3.0 (2025-06-23)

- 端口池增加 `lbPolicy` 字段，即 CLB 分配策略，控制分配端口时的 CLB 挑选策略（均匀分配策略可减小 DDoS 攻击的影响范围；按顺序分配策略可提升 LB 利用率；无特殊要求可用随机分配策略）。
- 端口池增加 `lbBlacklist` 字段，即 CLB 黑名单，控制分配端口时 CLB 的黑名单，避免某些 CLB 被分配（可用于临时屏蔽被 DDos 攻击的 IP 被分配）。

## v2.2.3 (2025-06-20)

- 优化：当端口池的 CLB 配置错误时（如创建的 CLB 的所在 VPC 不正确导致无法绑定成功），用户可直接更正 CLBPortPool 中的 exsistedLoadBalancerIDs 字段，错误的 CLB 会自动从分配器中移除，已分配的且没有绑定成功的会自动释放并重新对账，然后会自动重新分配正确的 CLB 并绑定成功。

## v2.2.2 (2025-06-19)

- chart：默认使用 tke-extend-network-controller 作为应用名称，与 release 名称不挂钩。
- 修复：动态检查 agones 和 okg 是否安装，仅在安装时才启用对 agones 和 okg 的支持，避免因集群找不到对应的 crd 定义而报错。
- 一些其它小优化。

## v2.2.1 (2025-06-13)

- 修复 `v2.2.0` 引入的 node controller 无法获取 node annotation 问题以及端口段+hostPort映射场景的 annotation key 不正确问题。

## v2.2.0 (2025-06-13)

- 废弃旧版 API（DedicatedCLBListener/DedicatedCLBService），请使用新版的端口池替代，参考 [使用 CLB 端口池为 Pod 映射公网地址](./docs/clb-port-pool.md)。
- 支持将映射信息写入 Agones 的 GameServer，以便通过 GameServerAllocation API 分配 GameServer 时也能直接获取到映射信息。参考视频教程 [在 TKE 使用 Agones 部署游戏服并通过 CLB 为每个游戏服映射独立的公网地址](https://www.bilibili.com/video/BV1vaMAzqEGL/)。
- 移除暂时不需要的 pod webhook。
- 更新 API 文档。
- 安装文档：安装 chart 到 kube-system。
- chart 优化：避免名称拼接导致的长度超限。
- 升级 golang 到 v1.24。
- 升级 kubebuilder 到 v4.6.0。
- 升级 controller-runtime 到 v0.21.0。

## v2.1.1 (2025-06-10)

- enable 注解值为 false 时解绑 rs 但保留监听器实现网络隔离。
- OKG GameServerSet 删除时，清理关联的 CLBPortPool。
- 修复某些删除场景的监听器泄露情况。

## v2.1.0 (2025-06-09)

- 支持为 OKG 的 GameServerSet 的 TencentCloud-CLB 模式的 GameServer 自动创建对应的端口池。
- 自动创建 CLB 默认使用固定 VIP，通过可选的 `dynamicVip` 选项可以改为域名化的 CLB。

## v2.0.9 (2025-06-05)

- 映射结果信息更详细。
- 优化一些 edge case。
- 升级 golang 版本。
- 完善文档。

## v2.0.8 (2025-06-05)

- 重构和优化端口池的端口分配逻辑和 CLB 自动创建逻辑。
- 优化性能。
- 极大的提升了稳定性。

## v2.0.7 (2025-06-03)

- 支持手动配置云 API 限速，避免大规模场景因调用过快导致频繁 API 限速，降低整体对账速度。
- 提升稳定性。

## v2.0.6 (2025-06-03)

- 修复一些 bug

## v2.0.5 (2025-05-29)

- 性能优化：大幅提升 CLBPodBinding 和 CLBNodeBinding 的回收速度。
- 小范围重构：提升健壮性

## v2.0.4 (2025-05-27)

- 修复因 k8s api conflict 导致已创建的监听器 ID 没被记录上后过多失败的重试（在一次调谐周期内尽量保证重要信息记录上，避免下次调谐因信息不对做额外更多的错误重试）。

## v2.0.3 (2025-05-27)

- 大幅提升多线接入场景下的绑定性能。

## v2.0.2 (2025-05-23)

- 支持手动指定实例维度监听器数量配额（大规模场景下提工单调到很大的配额时通常只能实例维度，而非账号维度）。

## v2.0.1 (2025-05-21)

- 支持 TCP_SSL 和 QUIC 协议。
- 优化 clb quota 同步机制。
- 一些其他小优化。

## v2.0.0 (2025-05-16)

- 正式发布端口池 API，用法参考： [使用 CLB 端口池为 Pod 映射公网地址](./docs/clb-port-pool.md)。

## v2.0.0-beta.8 (2025-05-15)

- 修复一些小问题。

## v2.0.0-beta.7 (2025-05-14)

- 一些小优化。
- 输出更多事件日志，方便排查问题。

## v2.0.0-beta.6 (2025-05-13)

- 优化端口分配器。
- 优化自动创建 CLB 逻辑，避免并发对账时 CLB 多创问题。

## v2.0.0-beta.5 (2025-05-12)

- 优化 pod webhook：避免 controller 异常时导致集群范围内 pod 无法正常创建。
- 优化 controller 部署：默认双副本，打散调度。
- 一些 bug fix。

## v2.0.0-beta.4 (2025-05-12)

- 支持 CLB + EIP 映射。
- 一些 bug fix 和优化。
- 优化文档。

## v2.0.0-beta.3 (2025-04-27)

- 完善文档。
- 修复端口段监听器名称。
- 清理监听器时，如果因其它监听器不存在影响本监听器删除失败（批量删除监听器接口），直接重新对账重试，不报错。

## v2.0.0-beta.2 (2025-04-24)

- 进一步优化新 API（端口池）在大规模场景扩容、缩容、发版重建时 CLB 端口映射的性能（所有监听器、后端 rs 的查询、删除、写入的操作请求全部支持自动合并批量操作）。

## v2.0.0-beta.1 (2025-04-23)

- 完善文档。
- 优化大规模快速扩容场景：支持合并请求，通过单个 CLB 云 API 调用实现批量创建监听器和绑定 rs。
- 支持自定义各个 controller 的 worker 并发数量，大规模场景下可根据需求进行调整。

## v2.0.0-beta.0 (2025-04-21)

- 修复若干 bug。
- 当 lb 被删除，自动联动 CLBPortPool 及其关联的 CLBPodBinding 和 CLBNodeBinding 对象，触发 CLB 自动创建和端口重新分配。
- 优化 CLBPortPool 的 status 更新。

## v2.0.0-alpha.5 (2025-04-11)

- 修复端口分配器缓存初始化逻辑，避免 controller 重启后新增 Node 的端口映射分配冲突。

## v2.0.0-alpha.4 (2025-04-11)

- 修复了一些 bug。
- 完善文档。

## v2.0.0-alpha.3 (2025-04-10)

- 支持 HostPort 端口映射，Pod 注解声明 `networking.cloud.tencent.com/enable-clb-hostport-mapping: "true"` 后自动为 container 中声明的 hostPort 从节点已被分配的端口段中算出所有被映射的端口并将映射回写到 pod 注解 `networking.cloud.tencent.com/clb-hostport-mapping-result` 中。

## v2.0.0-alpha.2 (2025-03-27)

- 支持通过定义 CLBNodeBinding 实现从 CLB 端口池中为 Node 端口映射，并将映射结果写入 Node 注解。
- 支持通过定义 Node 注解自动生成 CLBNodeBinding，可结合节点池的 Annotation 配置，为存量和增量节点自动配置注解。

## v2.0.0-alpha.1 (2025-03-25)

- 支持 CLBPortPool 定义 CLB 端口池，用于分配端口映射，支持端口段用单个监听器映射多个端口。
- 支持通过定义 CLBPodBinding 实现从 CLB 端口池中为 Pod 端口映射，并将映射结果写入 Pod 注解。
- 支持通过定义 Pod 注解自动生成 CLBPodBinding，可结合任意工作负载类型使用，实现自动映射。
- 抢先体验参考 [使用 CLB 端口池为 Pod 映射公网地址](./docs/clb-port-pool.md)。

## v1.1.2 (2024-11-4)

- 修复：解决DedicatedCLBListener的TargetPod置为nil后导致pod finalizer泄露问题。

## v1.1.1 (2024-10-28)

- DedicatedCLBListener 校验端口重复时不考虑正在删除的 DedicatedCLBListener。
- 完善文档。

## v1.1.0 (2024-09-09)

- 限制节点类型：超级节点和原生节点
- 内部缓存监听器上限的配额，定期更新，创建新监听器的判断条件也加上监听器配额的判断。
- `DedicatedCLBService` 支持通过 `maxPod` 限制绑定 Pod 数量，minPort/maxPort 支持默认值，使用大范围的端口区间。

## v1.0.1 (2024-09-04)

- 支持将地域作为可选配置，默认通过 TKE 的 metadata 内部接口获取当前地域信息。

## v1.0.0 (2024-08-28)

- 不兼容变更：`DedicatedCLBService` 的 `status` 有不兼容变更。
- 优化：做了大量重构和优化，代码更简洁，性能更优。
- 修复：解决更新资源冲突导致的一些问题。

## v0.1.13 (2024-08-27)

- 新功能：DedicatedCLBService 支持自动创建CLB。
- 修复：解决 DedicatedCLBService 的状态写入失败后状态不一致问题。

## v0.1.12 (2024-08-26)

- clb 接口改为内网调用(以支持 controller 调度到没有公网的节点或超级节点)。
- 展示 DedicatedCLBListener 时增加 Pod 列（增加可读性）。

## v0.1.11 (2024-08-22)

- 完善和优化文档。
- 一些重构和小优化。

## v0.1.10 (2024-08-21)

- 若干优化，提升稳定性

## v0.1.9 (2024-08-19)

修复：

- 修复 clb 不存在时无法删除 DedicatedCLBListener ([#1](https://github.com/tkestack/tke-extend-network-controller/issues/1))。

优化：

- 一些文档优化。

## v0.1.8 (2024-08-12)

优化：

- 增加CLB并发锁(CLB的写接口有实例锁，并发写会导致报错重新入队重试，这里利用golang的锁与CLB接口的锁对齐锁逻辑，避免不必要的报错与重试)。
- 优化 `DedicatedCLBListener` 的事件消息打印。

不兼容变更:

- `DedicatedCLBListener` 中的 `backendPod` 字段改为 `targetPod`。

修复：

- chart修复：将crd使用template渲染，避免升级时无法更新 crd。
  > 参考 [helm官方说明](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/#some-caveats-and-explanations)。
  >
  > There is no support at this time for upgrading or deleting CRDs using
  > Helm. This was an explicit decision after much community discussion due
  > to the danger for unintentional data loss. Furthermore, there is
  > currently no community consensus around how to handle CRDs and their
  > lifecycle. As this evolves, Helm will add support for those use cases.
