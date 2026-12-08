# Kite 面板使用指南

> 本文档基于 Kite 源码分析生成，描述 Web 控制台各面板功能与操作路径。

---

## 1. 整体布局

Kite 采用经典的三栏布局：

```
┌─────────────────┬─────────────────────────────────────┐
│                 │                                     │
│   侧边栏        │          主内容区                    │
│  (Sidebar)      │        (Main Content)               │
│                 │                                     │
│ • 导航菜单      │   • 资源列表 / 详情页 / 设置         │
│ • 集群切换      │   • YAML 编辑器 / 终端 / 监控图表    │
│ • 全局搜索入口  │                                     │
│ • AI 助手入口   │                                     │
│                 │                                     │
├─────────────────┤                                     │
│  用户信息/设置  │                                     │
└─────────────────┴─────────────────────────────────────┘
```

**文件位置**：
- 布局框架：`ui/src/App.tsx`
- 侧边栏组件：`ui/src/components/app-sidebar.tsx`
- 顶部导航：`ui/src/components/site-header.tsx`

---

## 2. 侧边栏导航 (Sidebar)

### 2.1 默认分组结构

侧边栏资源按功能分组，默认分组如下：

| 分组 | 包含资源 | 代码位置 |
|------|----------|----------|
| **Workloads** | Pod, Deployment, StatefulSet, DaemonSet, Job, CronJob, ReplicaSet, ReplicationController | `resource-catalog.ts` |
| **Network** | Service, Ingress, NetworkPolicy, EndpointSlice | `resource-catalog.ts` |
| **Storage** | PersistentVolume, PersistentVolumeClaim, StorageClass | `resource-catalog.ts` |
| **Config** | ConfigMap, Secret | `resource-catalog.ts` |
| **Access Control** | ServiceAccount, Role, RoleBinding, ClusterRole, ClusterRoleBinding | `resource-catalog.ts` |
| **Other** | Node, Namespace, Event, CRD, ControllerRevision, ... | `resource-catalog.ts` |
| **Application** | Helm Charts, Helm Releases | `resource-catalog.ts` |

**自定义侧边栏**：点击左下角用户头像 → **Customize Sidebar**，可以：
- 显示/隐藏资源菜单
- 拖拽调整顺序
- 创建自定义分组
- 添加 CRD 资源

**代码位置**：`ui/src/components/sidebar-customizer.tsx`

---

## 3. 资源列表页 (Resource List)

### 3.1 页面结构

```
┌─────────────────────────────────────────────┐
│  资源名称                    [Refresh] [Create]  │
├─────────────────────────────────────────────┤
│  [搜索框]  [Namespace 筛选]  [列筛选]         │
├─────────────────────────────────────────────┤
│  Name      Status    Namespace   Age   Actions │
│  ────────────────────────────────────────────  │
│  pod-1     Running   default      2h   [⋯]    │
│  pod-2     Pending   default      5m   [⋯]    │
│  ...                                          │
├─────────────────────────────────────────────┤
│  Showing 1-20 of 100    [<] [1] [2] [3] [>]  │
└─────────────────────────────────────────────┘
```

### 3.2 通用功能

所有资源列表页都支持：

| 功能 | 说明 | 操作 |
|------|------|------|
| **搜索** | 按名称、标签、状态筛选 | 顶部搜索框 |
| **Namespace 筛选** | 按命名空间过滤 | 顶部下拉框 |
| **列排序** | 点击表头排序 | 点击列标题 |
| **批量操作** | 选中多个资源执行操作 | 左侧复选框 |
| **分页** | 大数据集分页展示 | 底部页码 |
| **Create** | 新建资源 | 右上角 Create 按钮 |

### 3.3 特殊列表页

| 资源 | 特殊列/功能 |
|------|-------------|
| **Pod** | 状态、重启次数、节点、IP、CPU/内存指标 |
| **Deployment** | 可用/期望副本数、镜像版本 |
| **Node** | 角色、版本、CPU/内存/磁盘使用率 |
| **PVC** | 绑定状态、存储类、容量、访问模式 |
| **Service** | 类型、ClusterIP、端口映射 |
| **Ingress** | Host、路径、后端服务 |

**代码位置**：`ui/src/components/resource-table.tsx`

---

## 4. 资源详情页 (Resource Detail)

### 4.1 通用详情页结构 (SimpleResourceDetail)

大多数资源使用通用详情页，包含以下 Tab：

```
┌─────────────────────────────────────────────┐
│  资源名                               [操作]  │
│  Namespace: default                           │
├─────────────────────────────────────────────┤
│  Overview | YAML | Related | Events | History │
├─────────────────────────────────────────────┤
│                                               │
│  [当前 Tab 内容]                              │
│                                               │
└─────────────────────────────────────────────┘
```

### 4.2 各 Tab 功能

| Tab | 内容 | 功能 |
|-----|------|------|
| **Overview** | 资源基本信息卡片 | 展示 metadata、spec、status 等关键字段 |
| **YAML** | 完整 YAML 配置 | 查看、编辑、保存资源定义 |
| **Related** | 关联资源 | 展示与该资源相关的其他 K8s 资源 |
| **Events** | K8s 事件 | 展示该资源相关的 Warning/Normal 事件 |
| **History** | 操作历史 | 展示通过 Kite 对该资源的操作记录 |
| **Describe** | kubectl describe | 展示 kubectl describe 输出 |

### 4.3 顶部操作按钮

| 按钮 | 功能 | 说明 |
|------|------|------|
| **Refresh** | 刷新数据 | 重新获取最新资源状态 |
| **Describe** | kubectl describe | 弹窗展示 describe 输出 |
| **Clone** | 克隆资源 | 复制资源并生成新的 YAML |
| **Delete** | 删除资源 | 弹出确认对话框后删除 |

### 4.4 特殊资源的详情页

部分资源有自定义详情页，功能更丰富：

| 资源 | 额外 Tab | 特殊功能 |
|------|----------|----------|
| **Pod** | Containers, Logs, Terminal, Monitor | 容器信息、日志查看、进入容器终端、Prometheus 监控 |
| **Deployment** | Pods, Containers, Logs, Terminal, Volumes, Monitor | 关联 Pod 列表、扩缩容按钮、重启按钮、暴露服务按钮 |
| **Node** | Pods, Terminal | 节点上 Pod 列表、SSH 进入节点 |
| **Helm Release** | Values, Manifest, History, Auto Upgrade | Values 编辑、渲染后 YAML、版本历史、自动升级配置 |
| **Helm Chart** | Overview, Values, Template, Versions | Chart 详情、默认 Values、模板文件、版本列表 |

**代码位置**：
- 通用详情页壳：`ui/src/pages/resource-detail-shell.tsx`
- Pod 详情：`ui/src/pages/pod-detail.tsx`
- Deployment 详情：`ui/src/pages/deployment-detail.tsx`
- Helm Release 详情：`ui/src/pages/helmrelease-detail.tsx`

---

## 5. YAML 编辑器

### 5.1 功能

所有资源的 YAML Tab 都使用 Monaco Editor，支持：

- **语法高亮** (YAML)
- **自动补全** (Kubernetes Schema)
- **验证提示** (Schema 校验)
- **Save** 按钮保存修改
- **Diff** 查看变更

### 5.2 使用方式

1. 进入资源详情页 → **YAML Tab**
2. 修改 YAML 内容
3. 点击右上角 **Save** 按钮
4. 系统会发送 Update 请求到 K8s API

**代码位置**：`ui/src/components/yaml-editor.tsx`

---

## 6. Helm 管理 (Application)

### 6.1 Helm Charts (App Catalog)

**入口**：侧边栏 → Application → Helm Charts

```
┌─────────────────────────────────────────────┐
│  Helm Charts                                  │
│  [搜索]  [ArtifactHub] [Repositories]        │
├─────────────────────────────────────────────┤
│  Name    Version   AppVersion  Description   │
│  ───────────────────────────────────────────  │
│  nginx   18.1.0    1.25.3      NGINX server  │
│  ...                                          │
└─────────────────────────────────────────────┘
```

**来源切换**：
- **ArtifactHub**：从 artifacthub.io 搜索公开 Chart（需外网）
- **Repositories**：从已添加的私有仓库搜索

**添加仓库**：页面右上角 **Add Repository**，输入名称和 URL。

### 6.2 Helm Chart 详情

**入口**：Helm Charts 列表 → 点击 Chart 名称

包含四个 Tab：

| Tab | 内容 |
|-----|------|
| **Overview** | README + Chart 详情（版本、appVersion、kubeVersion、Home、Sources、Keywords） |
| **Values** | Chart 的默认 values.yaml |
| **Template** | Chart 的模板文件列表（可展开查看） |
| **Versions** | 可用版本列表 |

**安装**：点击右上角 **Install** 按钮，填写 Release Name、Namespace、Values，支持 Dry Run 预览。

### 6.3 Helm Releases

**入口**：侧边栏 → Application → Helm Releases

**Release 详情页 Tab**：

| Tab | 内容 |
|-----|------|
| **Overview** | Release 基本信息、资源状态、Values 摘要 |
| **Values** | 当前生效的 Values（可编辑） |
| **Manifest** | Helm 渲染后的完整 K8s YAML |
| **History** | Release 版本历史（支持回滚） |
| **Logs** | 关联 Pod 日志 |
| **Monitor** | Prometheus 监控图表 |

**操作**：
- **Upgrade**：升级到新版本或修改 Values
- **Rollback**：回滚到历史版本
- **Uninstall**：卸载 Release
- **Auto Upgrade**：配置自动升级策略

**代码位置**：
- Helm Charts 列表：`ui/src/pages/helm-chart-list-page.tsx`
- Helm Chart 详情：`ui/src/pages/helm-chart-detail-page.tsx`
- Helm Releases 列表：`ui/src/pages/helmrelease-list-page.tsx`
- Helm Release 详情：`ui/src/pages/helmrelease-detail.tsx`

---

## 7. 终端功能 (Terminal)

### 7.1 容器终端 (Pod Terminal)

**入口**：Pod 详情页 → **Terminal Tab**

功能：进入 Pod 内某个容器的 Shell。

**前提**：Pod 内必须包含 `/bin/sh` 或 `/bin/bash`。

### 7.2 节点终端 (Node Terminal)

**入口**：Nodes 列表页 → 点击节点行尾的终端图标

功能：通过创建特权 Pod 进入节点宿主机。

**原理**：创建 `privileged: true` 的 Pod，使用 `nsenter` 进入宿主机 PID 1 的 namespace。

**默认镜像**：`busybox:latest`（可通过 `KITE_NODE_TERMINAL_IMAGE` 环境变量覆盖）

### 7.3 Kubectl 控制台

**入口**：侧边栏底部 / 顶部命令行图标

功能：在浏览器中模拟 kubectl 命令行，执行 kubectl 命令。

**原理**：创建运行 kubectl 镜像的 Pod，配置 kubeconfig，通过 websocket 传输命令和输出。

**默认镜像**：`zzde/kubectl:latest`（可通过 `KITE_KUBECTL_TERMINAL_IMAGE` 环境变量覆盖）

**代码位置**：`pkg/terminal/`

---

## 8. AI 助手

### 8.1 入口

- 页面右下角悬浮按钮
- 侧边栏 AI 图标
- 独立页面 `/ai-chat-box`

### 8.2 功能

- **自然语言查询**："列出 default 命名空间下所有 Pod"
- **资源诊断**："为什么这个 Pod 处于 Pending 状态？"
- **YAML 生成**："创建一个 Nginx Deployment"
- **日志分析**：分析 Pod 日志并给出结论
- **工具调用**：AI 可以调用 Kite 后端工具执行实际操作（创建/修改/删除资源），需要用户授权

### 8.3 配置

在 **Settings → AI Providers** 中配置：
- OpenAI API Key
- 模型选择
- 系统提示词

**代码位置**：`pkg/ai/`

---

## 9. 全局搜索

### 9.1 入口

- 顶部导航栏搜索框
- 快捷键 `Cmd/Ctrl + K`

### 9.2 功能

- 跨所有资源类型搜索
- 支持标签选择器搜索（如 `app=nginx`）
- 搜索结果按资源类型分组
- 点击结果直接跳转到资源详情页

**代码位置**：`ui/src/components/global-search.tsx`

---

## 10. 设置 (Settings)

### 10.1 设置分类

**Settings 页面包含以下模块**：

| 模块 | 功能 |
|------|------|
| **Profile** | 用户信息、修改密码、MFA 配置 |
| **Users** | 用户管理（管理员可见）、创建/编辑/删除用户 |
| **Roles** | RBAC 角色管理 |
| **Clusters** | 集群配置、Prometheus 配置 |
| **Helm Repositories** | Helm 仓库管理 |
| **AI Providers** | AI 提供商配置 |
| **Appearance** | 主题切换（Light/Dark/System） |
| **General** | 全局侧边栏偏好设置 |

### 10.2 集群管理

**入口**：Settings → Clusters

- 查看已连接的集群
- 为每个集群配置独立的 Prometheus 地址
- 配置集群访问权限

**代码位置**：`ui/src/pages/settings/`

---

## 11. 监控与可观测性

### 11.1 Prometheus 集成

Kite 支持接入 Prometheus 展示监控图表：

- **Pod 监控**：CPU、内存、网络、磁盘 I/O 使用率
- **Node 监控**：CPU、内存、磁盘使用率
- **Deployment 监控**：聚合的 Pod 指标

**配置**：Settings → Clusters → 编辑集群 → 填写 Prometheus URL

### 11.2 日志查看

**入口**：Pod 详情页 → **Logs Tab**

功能：
- 实时日志流（WebSocket）
- 按容器筛选
- 关键字搜索
- 时间范围选择
- 日志下载

**代码位置**：`ui/src/components/log-viewer.tsx`

---

## 12. 资源操作路径速查

| 操作 | 路径 |
|------|------|
| 查看 Pod 日志 | Workloads → Pod → 点击名称 → Logs Tab |
| 进入容器终端 | Workloads → Pod → 点击名称 → Terminal Tab |
| 扩缩容 Deployment | Workloads → Deployment → 点击名称 → 点击 Scale 按钮 |
| 编辑资源 YAML | 任意资源 → 详情页 → YAML Tab → 修改 → Save |
| 查看资源事件 | 任意资源 → 详情页 → Events Tab |
| 查看关联资源 | 任意资源 → 详情页 → Related Tab |
| 安装 Helm Chart | Application → Helm Charts → 搜索 → Install |
| 升级 Helm Release | Application → Helm Releases → 点击名称 → Upgrade |
| 回滚 Helm Release | Application → Helm Releases → 点击名称 → History Tab → Rollback |
| 进入节点 Shell | Other → Nodes → 点击行尾终端图标 |
| 全局搜索资源 | 顶部搜索框 / Cmd+K |
| 创建资源 | 顶部 Create 按钮 / 列表页 Create 按钮 |

---

## 附录 A：环境变量配置

| 环境变量 | 默认值 | 说明 |
|----------|--------|------|
| `PORT` | `8080` | 服务端口 |
| `JWT_SECRET` | - | JWT 密钥 |
| `KITE_ENCRYPT_KEY` | - | 加密密钥 |
| `DB_TYPE` | `sqlite` | 数据库类型 |
| `DB_DSN` | - | 数据库连接串 |
| `KITE_BASE` | `/` | 基础路径 |
| `KITE_NODE_TERMINAL_IMAGE` | `busybox:latest` | 节点终端镜像 |
| `KITE_KUBECTL_TERMINAL_IMAGE` | `zzde/kubectl:latest` | Kubectl 终端镜像 |

---

## 附录 B：RBAC 权限

Kite 自带 RBAC 系统，支持：

- **Role**：定义对特定资源的操作权限（CRUD）
- **Cluster Role**：集群级资源权限
- **User**：用户管理
- **API Key**：程序化访问

权限检查顺序：
1. 检查用户是否为 SuperUser
2. 检查用户的 Role 是否有对应权限
3. 拒绝访问

---

*文档生成时间：2026-07-28*
*基于 Kite 源码版本分析*
