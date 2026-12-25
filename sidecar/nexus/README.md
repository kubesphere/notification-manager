# Nexus Tenant Sidecar

Sidecar 在 NM Pod 内监听 `127.0.0.1:19094`，目前支持 `container-service`。NM 负责匹配 Receiver，Sidecar 只返回归属 ID。

## 部署

本目录是独立 Go 模块，使用 Kubernetes client-go 和 Nexus API 类型。构建需要 Go 1.26 或更高版本，以及 kubesphere/kubesphere-nexus 私有仓库的读取权限。在 notification-manager 仓库根目录执行以下命令。

```sh
cd sidecar/nexus
export GOPRIVATE="github.com/kubesphere/kubesphere-nexus${GOPRIVATE:+,$GOPRIVATE}"
make test
make tenant-sidecar
make image
```

镜像构建时，Makefile 在临时目录中用 `go mod vendor` 准备依赖，Docker 在构建阶段编译源码，最终镜像以非 root 用户运行 `/nexus-sidecar`。可用 `GO_IMAGE` 指定 Go 1.26 或更高版本的构建镜像。

| 命令 | 用途 |
| --- | --- |
| `make image` | 构建本地镜像，不推送 |
| `make docker-build-amd64 IMG=registry.example.com/nexus-sidecar:v1` | 构建本地 amd64 镜像，标签追加 `-amd64` |
| `make push-amd64 IMG=registry.example.com/nexus-sidecar:v1` | 推送上述 amd64 镜像 |
| `make docker-build IMG=registry.example.com/nexus-sidecar:v1` | 使用 Buildx 构建并推送 amd64 和 arm64 镜像 |

直接执行 `make` 等同于 `make docker-build`，会推送镜像。

将以下配置合并到目标 NotificationManager，保留已有的其他 sidecars。升级时移除旧的 Nexus 地址、Token、CA、定时刷新和缓存过期参数，以及仅为访问 Nexus API 挂载的凭证。

```yaml
spec:
  sidecars:
    tenant:
      type: nexus
      name: tenant-sidecar
      image: kubesphere/notification-tenant-sidecar-nexus:v1.0.0
```

### Kubernetes 读取权限

Sidecar 默认使用 Pod 的 ServiceAccount 访问安装了 Nexus CRD 的 Kubernetes 集群。请为 NM 使用专用账号，保留原有权限，额外绑定 [rbac.yaml](rbac.yaml) 提供的 list 和 watch 权限。无需 Nexus Token 或 SubjectAccessReview 权限。User 对象可能含有敏感字段，授权范围应限于受信任的工作负载。Sidecar 在写入索引前会丢弃用户凭证。

```sh
kubectl apply -f rbac.yaml
kubectl create clusterrolebinding notification-nexus-iam-reader \
  --clusterrole=notification-nexus-iam-reader \
  --serviceaccount="${NM_NAMESPACE}:${NM_SERVICE_ACCOUNT}"
```

如果需要将 IAM 访问权限与主容器隔离，可仅在 Sidecar 中挂载受限的 kubeconfig，指定 `--kubeconfig=/etc/nexus/kubeconfig`。本地调试也可用该参数指定集群。请在 NM 入口验证上报方身份并限制可上报的 Fleet。

## 接口

两个 GET 接口使用相同的可选 JSON 请求体。cluster 可以通过查询参数传递，与标签冲突时返回 400。

```json
{"labels":{"source":"container-service","fleet":"region-01","cluster":"cluster-01","namespace":"prod"},"annotations":{"summary":"Deployment unavailable"}}
```

| 路径 | 响应示例 | 无匹配 |
| --- | --- | --- |
| /api/v2/scopes | `{"tenant":["tenant-uid"]}` | `{}` |
| /api/v2/tenant | `["user-uid"]` | `[]` |

- 仅按 Fleet 和 Cluster 的源端名称解析资源归属。提供 cluster_uid 时还需匹配集群投影的 spec.externalID。缺少 `fleet` 标签或值为空时，两个接口均返回 HTTP 200，`/scopes` 返回 `{}`，`/tenant` 返回 `[]`。
- 按 Tenant.status.serviceResourceTopology 中容器服务显式关联的 ClusterProjection 匹配租户。仅关联 FleetProjection 不会包含其全部集群。共享集群合并所有匹配的租户和用户，按 UID 去重。Sidecar 忽略 namespace 和 namespace_uid，不查询命名空间投影。同一集群内各命名空间的通知沿用集群可见权限。
- 仅匹配 Active 用户。用户需有该租户的 tenants/topology 读取权限，或通过用户、组关联的租户或项目 Policy 获得 ClusterProjection。仅有项目成员身份不触发通知。
- Policy 引用的 Group 必须属于同一租户。用户必须在 User.spec.groups 中加入该组，并通过租户级 TenantRoleBinding 直接成为租户成员。项目组还要求用户是该项目的成员或管理员。项目级 Policy 仅接受本项目的组。升级时请先更新 ClusterRole，增加对 groups 和 projects 的 list、watch 权限。
- ResourceNode 按当前代且 Resolved=True 的 Policy.status.bindings 展开，校验来源节点。Nexus 当前的集群列表只检查显式引用，因此节点授权的通知范围可能与控制台列表不同。
- 指定 user_uid 时只返回已获授权的该用户，Scope 为空。Global Receiver 仍按 NM 的全局路由处理。

## 缓存与权限刷新

- 通过 Kubernetes Informer 同步 ClusterProjection、Tenant、Project、User、Group、Policy、GlobalRole、GlobalRoleBinding、TenantRole 和 TenantRoleBinding。首次加载后通过 Watch 接收变化，断连由 client-go 自动重连，必要时重新列举资源。
- 请求时按 Fleet 和 Cluster 查找集群投影，再通过投影索引获取租户。scopes 接口直接返回租户 UID。tenant 接口按角色和租户预判拓扑读取权限，再按用户名和用户组索引查找候选人，与 Policy 授权的用户按 UID 去重。指定 user_uid 时只检查该用户。两个接口均不发起远程查询，不缓存归属结果，也不定时全量计算权限。
- 资源变更在对应事件写入索引后生效，各类资源之间为最终一致。首次同步未完成、检测到监听错误尚未恢复、集群匹配不唯一或权限计算超时时返回 503。
- 在内存中判断用户是否可对目标租户执行 `get tenants/topology`，匹配用户、组、角色规则和 Rego。项目范围的角色绑定不能授予整个租户的拓扑权限。Policy 对具体集群的授权独立处理。为避免策略在 Sidecar 内发起外部请求或读取进程信息，不支持调用 `http.send`、`net.lookup_ip_addr` 或 `opa.runtime` 的 Rego 模块。策略无法编译或执行时不会通过该策略授予权限。 按策略原文复用最近 256 组编译结果。
- Rego 部分求值将 input.User 视为未知量。只有确认策略不会授予任何用户权限时才跳过该策略。其他情况仍按用户执行完整求值，包括部分求值失败的情况。若 system:authenticated 绑定可能授予权限，仍需遍历所有用户。

## GitHub Actions 镜像发布

`push-nexus-sidecar-image.yaml` 仅在 `master` 分支的 Nexus Sidecar Go 源码、模块依赖或构建文件变更时运行。竞态测试通过后，工作流执行 `make docker-build`，向 Docker Hub 发布 linux/amd64 和 linux/arm64 镜像。

镜像由本目录 Makefile 的 `IMG` 独立指定，当前为 `kubesphere/notification-tenant-sidecar-nexus:v1.0.0`。同一版本下重新发布会覆盖该标签。发布新版本时同步更新通知服务 Chart 的 `images.sidecar`。NM 的 VERSION 文件和 Git 标签不参与 Sidecar 版本选择。

沿用 Docker Hub 的 `REGISTRY_USER` 和 `REGISTRY_PASSWORD`。另需设置 `NEXUS_REPO_TOKEN`，仅授予 `kubesphere/kubesphere-nexus` 仓库的 Contents 读取权限。工作流通过 `GOPRIVATE` 跳过公共代理和校验数据库，仅在下载 Nexus API 模块时通过 Git 的 `insteadOf` 使用该令牌。
