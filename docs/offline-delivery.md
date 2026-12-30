# 私有化离线交付

离线功能默认关闭。发布端和客户侧各自保管独立的 Ed25519 私钥，只交换公钥。客户侧无需登录发布实例，没有主动回传。当前格式为 PWB 1 全量包，单包最多 128 个文件、64 GiB。支持 Linux amd64、arm64 的目标声明。实际安装能力取决于现场运行时。

## 建立信任

从可信源码目录单独构建工具，按客户实际架构选择 GOARCH。将经过独立核验的工具交给客户。不要从待检包中提取并启动程序。

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o pipewright-offline ./cmd/pipewright-offline
```

发行方与客户分别在自己的可信主机运行一次以下命令。将密钥放在独立的密钥挂载或保密目录，避免写入仓库、制品目录和交付目录。下例的目录由管理员事先创建，仅运行账户可访问。私钥文件只允许所有者读取，生成命令拒绝覆盖已有文件。标准输出仅为 Base64 公钥。

```sh
# 发行方
pipewright-offline keygen /run/secrets/offline-issuer > issuer.pub
# 客户方
pipewright-offline keygen /run/secrets/offline-customer > customer.pub
```

双方通过独立可信渠道核对并固定公钥。服务端设置环境变量 `PIPEWRIGHT_OFFLINE_SIGNING_KEY_FILE=/run/secrets/offline-issuer` 并重启。在 Windows 上应通过 ACL 限制访问。私钥内容为 Base64 编码的 32 字节种子，应由现场密钥保管服务提供只读文件引用。

## 发布管理员核准

项目负责人在实际流水线中审批发布。源运行须成功、执行证据为 real、没有未批准的审批门，且有无冲突的完整检出提交。构建产物需要真实归档。未归档的 JAR 或 dist、桩制品、仅有镜像标签、没有核准分发的构建均不能使用。

发布管理员独立核实客户、版本、升级路径、架构、依赖与第三方许可。必须逐层检查镜像、嵌套归档、文档、迁移、客户数据和凭据。达梦驱动由客户自备。内建检查只拦截部分常见风险，不能替代完整审查。只对审核通过的准确摘要签发分发许可。改变任一字节均须重新审核。

在实例数据目录中建立 `offline/assets/`、`offline/catalog.json`，仅允许可信发布管理员维护这些输入。服务账户还需在 `offline/packages/` 创建私有副本。清单由管理员在服务外原子更新，最大 4 MiB，最多 256 条。在线请求只能选择已有条目。以下是字段示意，需补齐文件并换成实际值。

```json
[
  {
    "format": 1,
    "id": "shop-2-north",
    "teamId": "__single__",
    "projectId": "PROJECT_UUID",
    "customer": "华北门店",
    "receiptKey": "CUSTOMER_PUBLIC_KEY_BASE64",
    "version": "2.0.0",
    "baseline": "1.9.0",
    "platform": "compose",
    "arch": "amd64",
    "irreversible": false,
    "redistributable": true,
    "sensitiveReview": "passed",
    "files": [
      {
        "path": "apps/web.tar.gz",
        "projectId": "PROJECT_UUID",
        "runId": "RUN_UUID",
        "artifactId": "ARTIFACT_UUID",
        "commit": "FULL_COMMIT_SHA",
        "sha256": "LOWERCASE_SHA256",
        "size": 12345
      },
      {"path": "deploy.json", "sha256": "LOWERCASE_SHA256", "size": 38}
    ]
  }
]
```

- 单管理员模式使用 `__single__`。启用团队后填实际团队 ID。多应用需填 `batchId`，引用当前身份有权读取且已成功的产品发布批次。应用必须逐项对应批次的项目、运行和提交，每个项目选一个制品。可填 `depends` 数组指向排在前面的项目 ID。单项目可不关联批次。
- JAR、dist 使用 `apps/NAME.jar`、`apps/NAME.tar.gz`，来自制品库现存的内容寻址对象。镜像使用 `apps/NAME.oci.tar`，另填 `imageDigest` 为已推送的 `sha256:…` 单架构镜像清单摘要。镜像文件需提前准备为包含 `index.json`、`oci-layout` 与 `blobs/sha256/` 的单镜像 OCI tar。文件摘要与镜像清单摘要分别校验。服务不会联网补拉。
- 其他文件和 OCI tar 均按文件 SHA-256 的 64 位小写十六进制值存放在 `offline/assets/<sha256>`，只允许普通文件。文件声明中填入精确字节数。缺少任何必需项都无法签发。
- 必需配套文件包括 `pipewright-offline`、`LICENSE`、`THIRD-PARTY`、`prerequisites.md`、`recovery.md`、`variables.md`、`deploy.json`。工具采用目标架构的 Linux ELF。部署模板仅含平台和现场变量名，例如 `{"platform":"compose","variables":[]}`。Kubernetes 的平台名为 `kubernetes`。变量值由现场绑定。
- 可按执行顺序附加 `migrations/001.sql` 等迁移并在恢复手册中注明条件。有不可逆变更时设置 `irreversible`。内置静态站点运行时不执行迁移。
- 每个来源均需要项目读取、离线读取、运行读取和制品下载权限。制作、导出和录入回执分别需要 `offline.create`、`offline.export`、`offline.receipt`。制作时重新验证审批与来源，导出时重查授权。已生成的私有副本独立于 CAS 清理。使用团队权限时，在途交付应保留原运行及授权记录，直至回执入账。

在项目的离线交付入口选择核准条目，核对客户、版本、平台和逐文件摘要后确认制作并导出。发起下载后状态为待回执，传输中断可重新下载。撤销目录条目或轮换签名密钥会阻止相应旧包再次导出。备份数据库时同步备份私有副本和目录。服务不会自动清理已生成的包，按本地保留规则人工处理。

## 客户现场

安装需要 Linux 和管理员控制的本地配置，`stateDir` 为预先创建的私有目录，权限 0700，每个安装目标使用固定目录。以下示例用于已经运行的 Docker Compose 静态站点。

```json
{
  "teamId": "__single__",
  "projectId": "PROJECT_UUID",
  "customer": "华北门店",
  "platform": "compose",
  "baseline": "1.9.0",
  "issuer": "ISSUER_PUBLIC_KEY_BASE64",
  "stateDir": "/var/lib/offline/shop",
  "keyFile": "/run/secrets/offline-customer",
  "backup": "BACKUP_ID",
  "drill": "DRILL_ID",
  "driver": "compose-static",
  "static": {
    "root": "/srv/shop",
    "docker": "/usr/bin/docker",
    "composeFile": "/etc/shop/compose.yaml",
    "service": "web",
    "livePort": 8080,
    "previewPort": 8081
  }
}
```

内置运行时仅接收单个 dist 包，根目录须有 `index.html`。站点目录 `/srv/shop` 由受信任的安装账户独占写入，以只读方式挂到已有容器中。相对符号链接 `live` 指向 `releases/1.9.0`。本机正式监听端口从 `live/` 提供内容，本机预检端口从 `releases/` 提供内容，预检端口须只绑定到 127.0.0.1。目录、挂载、运行态与访问控制由管理员预配置。操作前确保站点盘也有足够的解包空间，保留原目录。工具不会创建容器、联网拉取镜像或加载客户凭据。

安装器只对通过校验的公开静态资源设置读取权限。版本内目录使用 `0755`、文件使用 `0644`，以便非 root 的站点进程在安装账户使用 `umask 077` 时也能读取。请将密钥、回执与安装状态目录放在站点目录之外，安装器不会更改进程的 umask。

工具先核对发行签名、严格文件清单和全部 SHA-256。独立 verify 只验证包。preflight 进一步匹配客户身份和现场密钥、团队、项目、平台、主机架构、基线、暂存空间和运行时。核对变更和恢复手册，确认维护窗口、有效备份与恢复演练。以下命令中的摘要、备份和演练编号需替换为现场真实值，备份及演练编号须与现场管理员写入配置的独立记录一致。

```sh
pipewright-offline verify -issuer issuer.pub release.pwb
pipewright-offline preflight -site site.json release.pwb
pipewright-offline install -site site.json -confirm PACKAGE_SHA256 -maintenance -backup BACKUP_ID -drill DRILL_ID release.pwb > receipt.json
```

安装会重新完成预检和暂存校验，按步骤记录本地日志。静态站点运行时从本机预检端口核对新首页内容，原子切换链接后再从正式端口核对。若验证失败则尝试恢复旧链接并核实内容。不可逆变更还要求 `-irreversible`。备份与演练编号是现场人员确认的引用，工具不自动执行备份或验证备份可恢复性。

完成后本地保存签名回执。相同交付单再次安装会返回原回执，避免重复迁移。成功安装后按现场实际结果更新下一次使用的基线。将回执 JSON 人工带回并在原交付单导入。回执仅含交付单、客户、版本、包摘要、结论和签名。安装失败、已恢复和待核实也可能生成回执，检查标准输出及返回码。待核实时保留 `pending.json`、`history-*.json`、`stage-*`、回执和原资源，禁止盲目重试。由现场管理员按手册核实实际数据库、运行资源及入口，确认恢复或完成后归档未决记录。需要再次实施时重新签发交付单。

## 其他现场运行时

Kubernetes、JAR、OCI 镜像、多应用和数据库迁移需要管理员预装独立可信驱动。将 `driver` 设为受保护的本地可执行文件绝对路径，移除 `static`。缺少适配器时安装被阻止。驱动与安装器共享现场信任边界，须使用本地镜像或受控私有仓库，禁止公网补拉，静态绑定允许的集群、命名空间、挂载和凭据。由现场防火墙限制网络。交付包不能提供驱动路径或可执行命令。

驱动接收唯一位置参数作为阶段名，标准输入为已校验的清单 JSON 和包摘要 `digest`。预检必须只读并核对真实运行时、版本、资源、升级条件及是否离线可用。其余阶段以已校验暂存目录为工作目录。预检、准备、可选迁移、启动、健康检查、切换、验收对应 `preflight`、`prepare`、`migrate`、`start`、`health`、`switch`、`verify`。可逆失败的恢复和恢复核对分别为 `restore`、`verify-restored`。驱动应按摘要幂等，独立核实数据库状态。每阶段上限 15 分钟。

成功时驱动仅输出 `ok PACKAGE_SHA256` 和换行，退出 0。确定失败退出 10，准备阶段的此退出码须保证业务未变。其他退出码、超时或无法核实的回执均视为结果不明。安装器不会自动重跑未决步骤。此接口不包含通用 Kubernetes 部署器或通用数据库迁移器。
