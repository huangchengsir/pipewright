# 整套临时环境

在预览环境页面选择一个应用作为入口项目。管理员可以为同一产品的多个应用和空数据服务准备模板。每次创建会分配一个独立实例。它与原有 PR 域名预览、SSH 构建配置及生产发布相互独立。默认关闭，不需要安装 Agent。

## 启用前

1. 准备隔离的 Linux Docker 目标或 Kubernetes 集群。先在目标加载获准的镜像，固定完整摘要及对应源码提交。应用镜像须能以非 root 用户在只读根文件系统启动，通过配置的目录写入临时数据，通过服务名查找依赖。模板不允许任意脚本、变量注入、宿主目录挂载、还原生产数据或自动下载镜像。
2. 将审批后的 JSON 放在进程可读、仅管理员可写的文件中。设置 `PIPEWRIGHT_SANDBOX_CONFIG` 为文件路径并重启控制端。文件上限 2 MiB。未配置时不连接目标。配置无效时停止环境操作，请检查文件路径、字段、依赖和预算。
3. 为每个入口项目设置一个作用域，使用真实的团队 ID、应用 ID、产品 ID 和目标身份。单用户模式团队名为 `__single__`。为各作用域分配彼此独立的预算，分配总量须在目标承载范围内。容量检查依据预算和已预留量，无法代替目标主机的实时磁盘或集群调度监控。
4. 为所有相关应用授予 `project.read`、`sandbox.read`。预检和创建同时需要 `sandbox.create` 与 `sandbox.cleanup`，续期另需 `sandbox.renew`。涉及产品时还须可见所属业务项目和产品。SSH 目标、服务器凭据和仓库凭据沿用原权限。所有模板均会登记回收范围，包括未关联 PR 的本地 Docker 和 Kubernetes 实例。团队模式下，后台每次删除前都复核原团队、各应用的授权和产品归属。撤权或应用转移会停止后续删除并保留资源。

下例使用占位的 ID 和摘要。请替换为实际核准的内容。`identity` 取自目标守护进程 `docker info --format '{{.ID}}'`。

```json
{
  "scopes": [{
    "team": "__single__",
    "projectId": "web-project",
    "target": {"provider": "docker", "identity": "replace-with-daemon-id"},
    "maxInstances": 2,
    "budget": {"cpuMillis": 4000, "memoryMiB": 4096, "diskMiB": 2048},
    "templates": [{
      "id": "shop",
      "name": "商城联调",
      "productId": "shop-product",
      "entry": "web",
      "maxHours": 72,
      "services": [
        {
          "name": "cache",
          "image": "registry.internal/shop/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
          "port": 6379, "health": "tcp", "uid": 1001, "dataPath": "/data",
          "cpuMillis": 200, "memoryMiB": 256, "diskMiB": 64
        },
        {
          "name": "orders", "projectId": "orders-project",
          "ref": "branch:main", "commit": "1111111111111111111111111111111111111111",
          "image": "registry.internal/shop/orders@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
          "artifacts": {
            "2222222222222222222222222222222222222222": "registry.internal/shop/orders@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
          },
          "port": 8080, "health": "/ready", "uid": 1001, "dataPath": "/tmp",
          "cpuMillis": 750, "memoryMiB": 768, "diskMiB": 128, "dependsOn": ["cache"]
        },
        {
          "name": "web", "projectId": "web-project",
          "ref": "artifact", "commit": "3333333333333333333333333333333333333333",
          "image": "registry.internal/shop/web@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
          "port": 8080, "health": "/health", "uid": 1001, "dataPath": "/tmp",
          "cpuMillis": 250, "memoryMiB": 256, "diskMiB": 64, "dependsOn": ["orders"]
        }
      ]
    }]
  }]
}
```

单应用可省略 `productId`。不填 `projectId` 的服务按固定镜像创建空数据目录。每个模板最多 16 个服务。名称须为小写 DNS 标签且不超过 24 字符。入口必须是应用并使用 HTTP 探测。`branch:分支名` 或 `tag:标签名` 会通过当前仓库解析，只有解析的提交等于 `commit` 或存在于 `artifacts` 时才能使用。`artifact` 固定选择本行的 `commit` 和 `image`。镜像与提交的对应关系由管理员审核，用户无法通过创建接口提交自定义镜像。当前不为新提交自动构建。

模板内容或目标变动后重启会产生新的内容修订号。旧实例保留原模板、实际制品和创建回执。模板有变化时旧实例不能续期。停用前先回收环境，也可保留原目标和作用域并将 `templates` 设为空数组以继续处理到期实例。移除作用域或关闭功能会停止自动检查。

## 目标要求

**Docker** 使用专用守护进程和内部桥接网络，容器通过服务别名访问同一环境中的依赖。主机需安装 Docker CLI、curl 和支持 `-z -w` 的 nc。每个服务独占一个限额 tmpfs 卷，重启容器可能丢失其中的数据。Docker 镜像声明的卷须与 `dataPath` 一致。内部入口使用目标宿主可达的私有容器 IP 和端口，不向宿主公网地址发布端口。远程用户需要已有的安全内网访问路径。请隔离宿主本身和 Docker socket，禁止无关写入方更换卷或附加其他业务容器。Docker 的本地卷没有原子按 ID 删除接口，控制端会核对创建时间、随机回执、所有权、挂载和驱动信息，再执行非强制删除。

使用既有 SSH 服务器时，在 Docker 的 `target` 对象中再指定 `serverId` 和 `hostKey`。后者是预先核对过的 `SHA256:…` 主机公钥指纹。控制端通过固定 SSH 连接身份运行白名单命令。服务器或凭据变更后会保留现场。

**Kubernetes** 使用独立受管命名空间、服务账号、ResourceQuota、NetworkPolicy、ClusterIP、只读非 root Pod 和限额 emptyDir。目标配置示意如下。

```json
{
  "provider": "kubernetes",
  "identity": "replace-with-kube-system-uid",
  "cluster": {
    "url": "https://kubernetes.default.svc",
    "caFile": "/run/pipewright-sandbox/ca.crt",
    "tokenFile": "/run/pipewright-sandbox/token",
    "ingressNamespace": "qa-gateway"
  }
}
```

仅使用专用、可轮换的投射令牌和可信集群 CA。不要填写令牌原文。`identity` 填 `kube-system` 的 UID。控制端需要读取该命名空间及管理 `pw-` 临时命名空间、配额、网络策略、服务账号、服务和 Pod 的权限，还须能访问 `services/proxy` 做健康探测。回收需要读取 `/api`、`/apis` 及各版本的发现接口，并有权在目标命名空间内列出各版本下全部可列举的资源。仅在专用隔离范围授予这些权限。通过准入策略限制命名空间前缀、控制端身份、可写资源类型和镜像，并禁止其他业务向临时命名空间写入。请先确认网络插件实际执行隔离策略、集群 DNS 标签、内部入口、配额和准入策略均已验证，再由管理员在 `kube-system` 标注 `pipewright.io/sandbox-isolation=enforced`。缺少标注时拒绝创建。标注是运维方的隔离能力声明，程序无法仅凭 API 证明网络插件行为。

清理开始前和删除命名空间前，控制端分别执行完整的 API 发现及分页核对，覆盖 Deployment、Job、Ingress、RoleBinding 和自定义资源等。除关联事件外只请求对象元数据。仅认可登记的资源、可核对的服务派生端点和事件、默认服务账号及集群根证书配置。发现或分页失败、无权限、无法确认归属、API 不支持元数据列表等情况均保留命名空间。最终检查和删除之间仍需要准入策略阻止其他写入方。

只允许可信入口命名空间访问测试服务。入口以 `http://服务名.pw-实例标识.svc:端口` 返回，需要在有权限的集群网络内访问。使用内部入口可避免分配公共 DNS 记录和公开端口。

## 创建和回收

- 调用 `POST /api/delivery/env/list` 取得模板修订号。请求体由 `projectId` 与 `payload` 组成。沿用当前会话、CSRF 和审计规则。
- `preview` 接收 `templateId`、`revision`、`name`、`hours` 和按服务名指定的 `refs`。建议首次申请 24 小时，创建与续期总计不得超过模板上限，最高 720 小时。可选 `prNumber` 关联入口项目已确认处于打开状态的 PR。未指定时不查询 PR。
- `create` 提交上述相同字段及预览的 `digest`、唯一 `requestId`。控制端重新解析版本、检查权限和目标、原子预留预算。按 `list` 返回的实例 ID 和修订号查看状态。依赖就绪后同层并行启动。所有健康检查通过后才显示 `ready`。
- `renew` 提交 `id`、`revision` 和要增加的 `hours`。核对资源清单后向 `cleanup` 提交 `id` 和 `revision`。变更冲突时刷新后重新确认。
- 每分钟检查到期及关联 PR。只有原仓库的 PR 确认已关闭或合并才会提前回收。查询失败不算关闭。到期检查独立进行。权限、目标或回执无法核对时保留资源。
- `failed` 表示创建失败，已登记资源保留至到期或人工回收。`retained` 表示需要核查现场，仍占用预算。核对实例标签、资源 ID、卷引用和历史回执后，可从未完成项重试回收。中断过久、无创建回执、同名异 ID 等情况禁止按名称认领或删除。控制端不会自动重放未知结果的写入。`removed` 表示该实例的已登记资源均已确认删除。
- `delivery_records` 中的 `sandbox` 和 `sandbox-limit` 保存实例、资源回执和作用域预留修订。备份和迁移时一并保留。回收记录用于幂等和审计，不保存 Git 凭据、集群令牌、命令输出或测试数据。

## 验证

`go test ./internal/sandboxenv` 使用隔离数据库与仿真传输。真实测试只可在明确获准的可销毁目标运行。单独提供 `PIPEWRIGHT_SANDBOX_TEST_CONFIG`，团队固定为 `integration`，仅允许一个作用域和一个模板，所有应用都使用已加载的 `artifact`。同时显式设置 `PIPEWRIGHT_SANDBOX_TEST_DISPOSABLE=yes` 后，`go test ./internal/sandboxenv -run '^TestProviderIntegration$' -count=1 -timeout 30m` 才会创建并尝试回收一套真实资源。该测试使用临时数据库，异常中断后应在目标检查残留。不要使用生产配置。

需要验证同名环境间的测试数据隔离时，可在上述本地 Docker 测试条件之外显式设置 `PIPEWRIGHT_SANDBOX_TEST_TWO_TEAMS=yes`。目标必须有两套环境的容量，入口镜像须包含 `touch` 和 `test`。测试会分别创建两套同名环境，向第一套入口卷写入空标记，检查第二套不可见，再回收第一套并核对第二套仍能响应。此模式建议使用至少 60 分钟的测试超时。
