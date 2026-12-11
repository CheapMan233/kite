import { useEffect, useMemo, useState } from 'react'
import { Copy, Layers, Lock, Pencil, Plus, RefreshCw, Server, Trash2, Unlock } from 'lucide-react'
import { useSearchParams } from 'react-router-dom'
import { toast } from 'sonner'

import { apiClient } from '@/lib/api-client'
import { naturalSortBy } from '@/lib/natural-sort'
import { usePageTitle } from '@/hooks/use-page-title'
import { useCluster } from '@/hooks/use-cluster'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'

interface TemplateStep {
  type: 'helm' | 'script' | 'sql' | 'builtin'
  name: string
  project: string
  chart: string
  version: string
  namespace: string
  script: string
  /** type=builtin 时的内置动作 key，由服务端执行 */
  builtin?: string
  /** script/sql 步骤的占位符取值（{{key}} 会被替换） */
  params?: Record<string, string>
}

interface Template {
  id: number
  name: string
  description: string
  steps: TemplateStep[]
  /** 锁定后禁止编辑/删除，仍可下发和复制 */
  locked?: boolean
}

interface RegistryChart {
  repositoryName: string
  name: string
  version: string
}

interface RepoInfo {
  project: string
  name: string
  type: string
  tags: string[]
}

interface EnvironmentInfo {
  name: string
  namespace: string
  cluster: string
  ready: number
  total: number
  healthy: boolean
  /** 命名空间状态：Active / Terminating（删除中） */
  phase?: string
  /** 环境生命周期：provisioning / active / degraded / deleting */
  state?: string
  owner?: string
  app?: string
  stage?: string
  /** PESS web 对外地址（web-client NodePort） */
  webUrl?: string
  /** TBOS web 对外地址（web NodePort） */
  tbosUrl?: string
}

/** 某个集群下的环境列表（来自跨集群聚合接口 /envs） */
interface ClusterEnvironments {
  cluster: string
  environments: EnvironmentInfo[]
  error?: string
}

/** 离线交付包导出清单 */
interface ExportManifest {
  template: string
  charts: { project: string; chart: string; version: string; ref: string }[]
  images: {
    source: string
    localRef: string
    digest?: string
    found: boolean
    err?: string
  }[]
  missing: string[]
  ok: boolean
}

/** 下发前资源预估结果 */interface PlanResult {
  namespace: string
  steps: {
    name: string
    type: string
    cpu: number
    memory: number
    pods: number
    storage: number
    err?: string
  }[]
  total: { cpu: number; memory: number; pods: number; storage: number }
  cluster: {
    allocatableCpu: number
    allocatableMemory: number
    usedCpu: number
    usedMemory: number
    freeCpu: number
    freeMemory: number
  }
  fits: boolean
  warnings: string[]
}

/** 脚本参数声明 */
interface ScriptParam {
  key: string
  label: string
  default: string
  required: boolean
}

/** 脚本库中的一条脚本/SQL */
interface ScriptInfo {
  id: number
  name: string
  kind: 'script' | 'sql'
  phase: 'pre' | 'post'
  description: string
  content: string
  params: ScriptParam[]
  builtin: boolean
}

interface EnvironmentPod {
  name: string
  phase: string
  ready: boolean
  restarts: number
  message: string
}

interface DeployTask {
  id: number
  templateId: number
  templateName: string
  cluster: string
  namespace: string
  status: string
  log: string
  createdAt: string
}

// PESS/TBOS 共用同一套 13 个业务库，只有卸载这两个环境时「同时清理数据库」才有意义；
// middleware / 其它命名空间不该出现这个选项。
const sharesBusinessDatabase = (name?: string | null) => {
  if (!name) return false
  const n = name.toLowerCase()
  return n === 'pess' || n === 'tbos' || n.startsWith('pess-')
}

const newStep = (type: TemplateStep['type']): TemplateStep => ({
  type,
  name: '',
  project: '',
  chart: '',
  version: '',
  namespace: '',
  script: '',
})

export function EnvironmentPage() {
  usePageTitle('环境管理')
  const { clusters, currentCluster } = useCluster()

  const [templates, setTemplates] = useState<Template[]>([])
  const [envs, setEnvs] = useState<EnvironmentInfo[]>([])
  const [clusterEnvs, setClusterEnvs] = useState<ClusterEnvironments[]>([])
  /** 环境管理页当前查看的集群（有环境的集群才会出现分页） */
  const [envCluster, setEnvCluster] = useState('')
  const [scripts, setScripts] = useState<ScriptInfo[]>([])
  const [scriptView, setScriptView] = useState<ScriptInfo | null>(null)
  const [scriptEdit, setScriptEdit] = useState<ScriptInfo | null>(null)
  const [scriptForm, setScriptForm] = useState({
    name: '',
    kind: 'script' as 'script' | 'sql',
    phase: 'post' as 'pre' | 'post',
    description: '',
    content: '',
    params: [] as ScriptParam[],
  })
  const [savingScript, setSavingScript] = useState(false)
  const [tasks, setTasks] = useState<DeployTask[]>([])
  const [charts, setCharts] = useState<RegistryChart[]>([])
  const [images, setImages] = useState<RepoInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  const [editorOpen, setEditorOpen] = useState(false)
  const [editing, setEditing] = useState<Template | null>(null)
  const [name, setName] = useState('')
  const [description, setDescription] = useState('')
  const [steps, setSteps] = useState<TemplateStep[]>([])
  const [saving, setSaving] = useState(false)

  const [deployTemplate, setDeployTemplate] = useState<Template | null>(null)
  const [targetCluster, setTargetCluster] = useState('')
  // 基础底座模板：直接对裸机做 provision（输入节点），不需要选已纳管集群
  const [provName, setProvName] = useState('')
  const [provNodes, setProvNodes] = useState('')
  const [provVersion, setProvVersion] = useState('v1.28.8')
  const [provPkgDir, setProvPkgDir] = useState('/data/clusterone/pkg')
  const [provTaskId, setProvTaskId] = useState('')
  const [provLog, setProvLog] = useState('')
  const [provStatus, setProvStatus] = useState('')
  const isBaseTemplate = !!deployTemplate && deployTemplate.name.includes('基础底座')
  const [deploySteps, setDeploySteps] = useState<TemplateStep[]>([])
  // 中间件模板：下发时勾选要安装的组件（取消勾选的步骤不执行）
  const [excludedSteps, setExcludedSteps] = useState<number[]>([])
  // 中间件模板：下发时选择数据库类型（TiDB / MySQL），覆盖模板里的参数
  const [deployDB, setDeployDB] = useState('tidb')
  const isMiddlewareTemplate = !!deployTemplate && deployTemplate.name.includes('中间件')
  const [batchNS, setBatchNS] = useState('')
  const [batchVersion, setBatchVersion] = useState('')
  const [deploying, setDeploying] = useState(false)
  const [metaEnv, setMetaEnv] = useState<EnvironmentInfo | null>(null)
  const [metaForm, setMetaForm] = useState({ owner: '', app: '', stage: '' })
  const [savingMeta, setSavingMeta] = useState(false)
  const [plan, setPlan] = useState<PlanResult | null>(null)
  const [planning, setPlanning] = useState(false)
  const [manifest, setManifest] = useState<ExportManifest | null>(null)
  const [loadingManifest, setLoadingManifest] = useState(false)
  const [exportTask, setExportTask] = useState<{
    id: number
    status: string
    dir?: string
    log?: string
  } | null>(null)
  const [templateToDelete, setTemplateToDelete] = useState<Template | null>(null)
  const [logTask, setLogTask] = useState<DeployTask | null>(null)
  const [envPods, setEnvPods] = useState<{ env: EnvironmentInfo; pods: EnvironmentPod[] } | null>(null)
  const [envToDelete, setEnvToDelete] = useState<EnvironmentInfo | null>(null)
  // 卸载时是否连 PESS/TBOS 共用的 13 个业务库一起清掉（默认不清，需显式勾选）
  const [dropDbOnDelete, setDropDbOnDelete] = useState(false)
  const [deletingEnv, setDeletingEnv] = useState(false)
  const [cloneOpen, setCloneOpen] = useState(false)
  const [cloneSource, setCloneSource] = useState('demo1')
  const [cloneTarget, setCloneTarget] = useState('')
  const [cloning, setCloning] = useState(false)
  const [searchParams] = useSearchParams()
  const sectionParam = searchParams.get('section')
  const envSection: 'templates' | 'envs' | 'tasks' | 'scripts' =
    sectionParam === 'envs' || sectionParam === 'tasks' || sectionParam === 'scripts'
      ? sectionParam
      : 'templates'

  const chartKey = (project: string, chart: string) => `${project}/${chart}`

  const load = async (silent = false) => {
    if (!silent) setLoading(true)
    setError('')
    try {
      const [tpls, grouped, tks, scrs] = await Promise.all([
        apiClient.get<Template[]>('/env-templates'),
        apiClient.get<ClusterEnvironments[]>('/envs').catch(() => [] as ClusterEnvironments[]),
        apiClient.get<DeployTask[]>('/deploy-tasks').catch(() => []),
        apiClient.get<ScriptInfo[]>('/env-scripts').catch(() => [] as ScriptInfo[]),
      ])
      const groups = (grouped || []).filter((g) => (g.environments || []).length > 0)
      setClusterEnvs(naturalSortBy(groups, (g) => g.cluster))
      setEnvs(naturalSortBy(groups.flatMap((g) => g.environments), (e) => e.namespace))
      setScripts(scrs || [])
      setTemplates(tpls || [])
      setTasks(tks || [])
    } catch (e) {
      setError((e as Error)?.message || '加载失败')
    } finally {
      if (!silent) setLoading(false)
    }
  }

  // 镜像仓数据（chart 列表 / 镜像 tag）只在下发时用得到，放到后台加载，不阻塞页面首屏
  const loadRegistry = async () => {
    try {
      const [chs, imgs] = await Promise.all([
        apiClient
          .get<{ items: RegistryChart[] }>('/charts/registry')
          .catch(() => ({ items: [] })),
        apiClient.get<RepoInfo[]>('/registry/repositories').catch(() => []),
      ])
      setCharts(chs.items || [])
      setImages(imgs || [])
    } catch {
      /* 镜像仓不可用时不影响其它功能 */
    }
  }

  useEffect(() => {
    void load()
    // 镜像仓数据后台加载，不阻塞首屏
    void loadRegistry()
  }, [])

  // 环境分页取自数据本身：某集群新增一套环境后，刷新即自动出现对应分页
  const envTabClusters = clusterEnvs.map((g) => g.cluster)
  const activeEnvCluster =
    envTabClusters.length === 0
      ? ''
      : envCluster && envTabClusters.includes(envCluster)
        ? envCluster
        : envTabClusters.includes(currentCluster || '')
          ? (currentCluster as string)
          : envTabClusters[0]
  const envsInTab = envs.filter((e) => e.cluster === activeEnvCluster)

  // 有环境正在删除时加快轮询，让「删除中 → 消失」更快反映出来
  const hasTerminating = envs.some((e) => e.phase === 'Terminating')
  useEffect(() => {
    if (envSection !== 'envs') return
    const interval = hasTerminating ? 4000 : 15000
    const timer = window.setInterval(() => void load(true), interval)
    return () => window.clearInterval(timer)
  }, [envSection, hasTerminating])

  const openCreate = () => {
    setEditing(null)
    setName('')
    setDescription('')
    setSteps([newStep('helm')])
    setEditorOpen(true)
  }

  const openEdit = (t: Template) => {
    setEditing(t)
    setName(t.name)
    setDescription(t.description)
    setSteps(t.steps.length ? t.steps : [newStep('helm')])
    setEditorOpen(true)
  }

  const duplicateTemplate = async (t: Template) => {
    try {
      await apiClient.post('/env-templates', {
        name: `${t.name} - 副本`,
        description: t.description,
        steps: t.steps,
      })
      toast.success('模板已复制')
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '复制失败')
    }
  }

  const toggleLock = async (t: Template) => {
    const next = !t.locked
    try {
      await apiClient.post(`/env-templates/${t.id}/lock`, { locked: next })
      toast.success(next ? '模板已锁定' : '模板已解锁')
      void load(true)
    } catch (e) {
      toast.error((e as Error)?.message || '操作失败')
    }
  }

  const save = async () => {
    if (!name.trim()) {
      toast.error('请填写模板名')
      return
    }
    if (steps.length === 0) {
      toast.error('至少添加一个步骤')
      return
    }
    setSaving(true)
    try {
      const body = { name: name.trim(), description, steps }
      if (editing) {
        await apiClient.put(`/env-templates/${editing.id}`, body)
        toast.success('模板已更新')
      } else {
        await apiClient.post('/env-templates', body)
        toast.success('模板已创建')
      }
      setEditorOpen(false)
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '保存失败')
    } finally {
      setSaving(false)
    }
  }

  const removeTemplate = async () => {
    if (!templateToDelete) return
    try {
      await apiClient.delete(`/env-templates/${templateToDelete.id}`)
      toast.success('模板已删除')
      setTemplateToDelete(null)
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '删除失败')
    }
  }

  const openDeploy = (t: Template) => {
    setDeployTemplate(t)
    setExcludedSteps([])
    // 中间件模板：数据库类型默认取模板里那一步的参数（没有就按 TiDB）
    const mwStep = t.steps.find(
      (s) => s.type === 'builtin' && (s.builtin === 'middleware' || s.builtin === 'middleware-mysql')
    )
    setDeployDB(mwStep?.params?.db || 'tidb')
    setTargetCluster(currentCluster || clusters[0]?.name || '')
    // 默认选中最新的真实镜像版本，避免默认落到空的 latest
    const pickVersion = (s: TemplateStep) => {
      if (s.version) {
        return s.version
      }
      const tags = imageTags(s.project, s.chart).filter((v) => v !== 'latest')
      return tags.length > 0 ? tags[tags.length - 1] : ''
    }
    setDeploySteps(
      t.steps.map((s) => ({
        ...s,
        version: pickVersion(s),
        namespace: s.namespace || s.project || '',
      }))
    )
  }

  const runPlan = async () => {
    if (!deployTemplate) return
    const cl = targetCluster || currentCluster
    if (!cl) {
      toast.error('请选择目标集群')
      return
    }
    setPlanning(true)
    try {
      const r = await apiClient.post<PlanResult>(
        `/_clusters/${encodeURIComponent(cl)}/env-templates/${deployTemplate.id}/plan`,
        { steps: deploySteps }
      )
      setPlan(r)
    } catch (e) {
      toast.error((e as Error)?.message || '资源预估失败')
    } finally {
      setPlanning(false)
    }
  }

  const loadManifest = async () => {
    if (!deployTemplate) return
    const cl = targetCluster || currentCluster
    if (!cl) {
      toast.error('请选择目标集群')
      return
    }
    setLoadingManifest(true)
    try {
      const r = await apiClient.get<ExportManifest>(
        `/_clusters/${encodeURIComponent(cl)}/env-templates/${deployTemplate.id}/export-manifest`
      )
      setManifest(r)
    } catch (e) {
      toast.error((e as Error)?.message || '导出清单失败')
    } finally {
      setLoadingManifest(false)
    }
  }

  const exportBundle = async () => {
    if (!deployTemplate) return
    const cl = targetCluster || currentCluster
    if (!cl) {
      toast.error('请选择目标集群')
      return
    }
    if (!manifest?.ok) {
      toast.error('依赖不完整，请先点「导出清单」确认全部 found')
      return
    }
    try {
      const r = await apiClient.post<{ taskId: number; dir: string }>(
        `/_clusters/${encodeURIComponent(cl)}/env-templates/${deployTemplate.id}/export`,
        { steps: deploySteps }
      )
      setExportTask({ id: r.taskId, status: 'running', dir: r.dir })
      toast.success('导出已开始')
      const timer = window.setInterval(async () => {
        try {
          const t = await apiClient.get<{
            id: number
            status: string
            dir: string
            log: string
          }>(`/export-tasks/${r.taskId}`)
          setExportTask({ id: t.id, status: t.status, dir: t.dir, log: t.log })
          if (t.status === 'success' || t.status === 'failed') {
            window.clearInterval(timer)
            if (t.status === 'success') toast.success('离线包导出完成')
            else toast.error('离线包导出失败，请看日志')
          }
        } catch {
          window.clearInterval(timer)
        }
      }, 2500)
    } catch (e) {
      toast.error((e as Error)?.message || '导出失败')
    }
  }

  const saveMeta = async () => {
    if (!metaEnv) return
    setSavingMeta(true)
    try {
      await apiClient.put(
        `/_clusters/${encodeURIComponent(metaEnv.cluster)}/environments/${encodeURIComponent(metaEnv.name)}/meta`,
        metaForm
      )
      toast.success('标签已保存')
      setMetaEnv(null)
      void load(true)
    } catch (e) {
      toast.error((e as Error)?.message || '保存失败')
    } finally {
      setSavingMeta(false)
    }
  }

  const provision = async () => {
    if (!deployTemplate) return
    if (!targetCluster) {
      toast.error('请选择目标集群')
      return
    }
    const steps = deploySteps
      .filter((_, i) => !excludedSteps.includes(i))
      .map((s) =>
        s.type === 'builtin' && (s.builtin === 'middleware' || s.builtin === 'middleware-mysql')
          ? { ...s, params: { ...(s.params || {}), db: deployDB } }
          : s
      )
    if (steps.length === 0) {
      toast.error('请至少勾选一个组件')
      return
    }
    setDeploying(true)
    try {
      const r = await apiClient.post<{ taskId: number }>(
        `/_clusters/${encodeURIComponent(targetCluster)}/env-templates/${deployTemplate.id}/provision`,
        { steps }
      )
      const taskId = r.taskId
      setDeployTemplate(null)
      toast.success('工单已提交')
      // 立即打开新工单日志
      try {
        const first = await apiClient.get<DeployTask>(`/deploy-tasks/${taskId}`)
        setLogTask(first)
        setTasks((prev) => (prev.some((t) => t.id === first.id) ? prev : [first, ...prev]))
      } catch {
        /* ignore */
      }
      // 轮询刷新工单列表和日志，直到结束
      const timer = window.setInterval(async () => {
        try {
          const st = await apiClient.get<DeployTask>(`/deploy-tasks/${taskId}`)
          setTasks((prev) => {
            const exists = prev.some((t) => t.id === st.id)
            return exists ? prev.map((t) => (t.id === st.id ? st : t)) : [st, ...prev]
          })
          setLogTask((cur) => (cur && cur.id === st.id ? { ...cur, ...st } : cur))
          if (st.status === 'success' || st.status === 'failed') {
            window.clearInterval(timer)
            if (st.status === 'success') toast.success('工单执行完成')
            else toast.error('工单执行失败，请查看日志')
          }
        } catch {
          /* 继续轮询 */
        }
      }, 3000)
    } catch (e) {
      toast.error((e as Error)?.message || '下发失败')
    } finally {
      setDeploying(false)
    }
  }

  // 基础底座模板：直接对裸机 provision（不依赖已纳管集群）
  const submitBaseProvision = async () => {
    const nodes = provNodes
      .split('\n')
      .map((l) => l.trim())
      .filter(Boolean)
      .map((l) => {
        const [address, user, password] = l.split(/\s+/)
        return { address, user, password }
      })
    if (!nodes.length || nodes.some((n) => !n.address || !n.user || !n.password)) {
      toast.error('请按「IP 用户名 密码」填写节点（每行一个）')
      return
    }
    setDeploying(true)
    try {
      const r = await apiClient.post<{ taskId: string }>('/admin/clusters/provision', {
        name: provName || nodes[0].address,
        nodes,
        version: provVersion,
        packageDir: provPkgDir,
      })
      setProvTaskId(r.taskId)
      setProvStatus('running')
      // 任务已落库：关闭对话框，进度到「下发任务」列表看
      setDeployTemplate(null)
      toast.success(`集群 ${provName || nodes[0].address} 底座下发任务已提交，可在「下发任务」列表查看进度`)
      const timer = window.setInterval(async () => {
        try {
          const st = await apiClient.get<{ status: string; log?: string }>(
            `/admin/clusters/provision/${r.taskId}`
          )
          setProvStatus(st.status)
          setProvLog(st.log || '')
          if (st.status === 'success' || st.status === 'failed') {
            window.clearInterval(timer)
            if (st.status === 'success') toast.success('底座下发完成')
            else toast.error('底座下发失败，请查看日志')
          }
        } catch {
          /* 继续轮询 */
        }
      }, 3000)
    } catch (e) {
      toast.error((e as Error)?.message || '提交失败')
    } finally {
      setDeploying(false)
    }
  }

  const openCreateScript = () => {
    setScriptForm({
      name: '',
      kind: 'script',
      phase: 'post',
      description: '',
      content: '',
      params: [],
    })
    setScriptEdit({
      id: 0,
      name: '',
      kind: 'script',
      phase: 'post',
      description: '',
      content: '',
      params: [],
      builtin: false,
    })
  }

  const openEditScript = (s: ScriptInfo) => {
    setScriptForm({
      name: s.name,
      kind: s.kind,
      phase: s.phase,
      description: s.description,
      content: s.content,
      params: s.params || [],
    })
    setScriptEdit(s)
  }

  const saveScript = async () => {
    if (!scriptEdit) return
    if (!scriptForm.name.trim() || !scriptForm.content.trim()) {
      toast.error('脚本名和内容都不能为空')
      return
    }
    setSavingScript(true)
    try {
      if (scriptEdit.id > 0) {
        await apiClient.put(`/env-scripts/${scriptEdit.id}`, scriptForm)
      } else {
        await apiClient.post('/env-scripts', scriptForm)
      }
      toast.success('已保存')
      setScriptEdit(null)
      void load(true)
    } catch (err) {
      toast.error((err as Error)?.message || '保存失败')
    } finally {
      setSavingScript(false)
    }
  }

  const deleteScript = async (s: ScriptInfo) => {
    try {
      await apiClient.delete(`/env-scripts/${s.id}`)
      toast.success('已删除脚本')
      void load(true)
    } catch (err) {
      toast.error((err as Error)?.message || '删除失败')
    }
  }

  const openEnvPods = async (e: EnvironmentInfo) => {
    setEnvPods({ env: e, pods: [] })
    try {
      const pods = await apiClient.get<EnvironmentPod[]>(
        `/_clusters/${encodeURIComponent(e.cluster)}/environments/${encodeURIComponent(e.name)}/pods`
      )
      setEnvPods({ env: e, pods: pods || [] })
    } catch (err) {
      toast.error((err as Error)?.message || '加载 Pod 失败')
    }
  }

  const deleteEnv = async () => {
    if (!envToDelete) return
    setDeletingEnv(true)
    const target = envToDelete
    // 先本地标成删除中，不用等下次轮询
    setEnvs((prev) =>
      prev.map((e) =>
        e.namespace === target.namespace ? { ...e, phase: 'Terminating' } : e
      )
    )
    try {
      const q = dropDbOnDelete ? '?dropDatabases=true' : ''
      await apiClient.delete(
        `/_clusters/${encodeURIComponent(target.cluster)}/environments/${encodeURIComponent(target.name)}${q}`
      )
      toast.success(dropDbOnDelete ? '删除已提交（含清理业务库）' : '删除已提交')
      setEnvToDelete(null)
      setDropDbOnDelete(false)
      void load(true)
    } catch (err) {
      toast.error((err as Error)?.message || '删除失败')
      // 失败时回滚状态
      setEnvs((prev) =>
        prev.map((e) =>
          e.namespace === target.namespace ? { ...e, phase: 'Active' } : e
        )
      )
    } finally {
      setDeletingEnv(false)
    }
  }

  const doClone = async () => {
    if (!cloneTarget.trim()) {
      toast.error('请输入新环境名')
      return
    }
    if (!activeEnvCluster) {
      toast.error('未选择集群')
      return
    }
    setCloning(true)
    try {
      const r = await apiClient.post<{ taskId: number }>(
        `/_clusters/${encodeURIComponent(activeEnvCluster)}/environments/clone`,
        { source: cloneSource, target: cloneTarget.trim() }
      )
      setCloneOpen(false)
      toast.success('克隆工单已提交')
      const taskId = r.taskId
      try {
        const first = await apiClient.get<DeployTask>(`/deploy-tasks/${taskId}`)
        setLogTask(first)
        setTasks((prev) => (prev.some((t) => t.id === first.id) ? prev : [first, ...prev]))
      } catch {
        /* ignore */
      }
      const timer = window.setInterval(async () => {
        try {
          const st = await apiClient.get<DeployTask>(`/deploy-tasks/${taskId}`)
          setTasks((prev) =>
            prev.some((t) => t.id === st.id)
              ? prev.map((t) => (t.id === st.id ? st : t))
              : [st, ...prev]
          )
          setLogTask((cur) => (cur && cur.id === st.id ? { ...cur, ...st } : cur))
          if (st.status === 'success' || st.status === 'failed') {
            window.clearInterval(timer)
            if (st.status === 'success') toast.success('克隆完成')
            else toast.error('克隆失败，请查看日志')
            void load()
          }
        } catch {
          /* 继续轮询 */
        }
      }, 3000)
    } catch (err) {
      toast.error((err as Error)?.message || '克隆失败')
    } finally {
      setCloning(false)
    }
  }

  const updateStep = (i: number, patch: Partial<TemplateStep>) => {
    setSteps((prev) => prev.map((s, idx) => (idx === i ? { ...s, ...patch } : s)))
  }

  const updateDeployStep = (i: number, patch: Partial<TemplateStep>) => {
    setDeploySteps((prev) => prev.map((s, idx) => (idx === i ? { ...s, ...patch } : s)))
  }

  const applyBatchNS = () => {
    if (!batchNS.trim()) return
    setDeploySteps((prev) =>
      prev.map((s) => (s.type === 'helm' ? { ...s, namespace: batchNS.trim() } : s))
    )
  }

  // 批量设版本列出所有模块 tag 的并集（去 latest），应用时只对拥有该版本的模块生效
  const allImageTags = () => {
    const set = new Set<string>()
    deploySteps.forEach((s) => {
      if (s.type === 'helm') {
        imageTags(s.project, s.chart).forEach((t) => {
          if (t !== 'latest') {
            set.add(t)
          }
        })
      }
    })
    return Array.from(set).sort().reverse()
  }

  const applyBatchVersion = (v: string) => {
    setBatchVersion(v)
    if (!v) {
      return
    }
    const skipped = deploySteps.filter(
      (s) => s.type === 'helm' && !imageTags(s.project, s.chart).includes(v)
    ).length
    setDeploySteps((prev) =>
      prev.map((s) =>
        s.type === 'helm' && imageTags(s.project, s.chart).includes(v)
          ? { ...s, version: v }
          : s
      )
    )
    if (skipped > 0) {
      toast.warning(`${skipped} 个模块没有版本 ${v}，已跳过`)
    }
  }

  const chartOptions = useMemo(() => {
    const seen = new Set<string>()
    return charts.filter((c) => {
      const k = chartKey(c.repositoryName, c.name)
      if (seen.has(k)) return false
      seen.add(k)
      return true
    })
  }, [charts])

  // 某模块（project/chart）在镜像仓里的真实镜像版本列表
  const imageTags = (project: string, chart: string) => {
    const repo = images.find(
      (r) => r.project === project && r.name === chart && r.type === 'image'
    )
    return repo?.tags || []
  }

  // 模块默认命名空间：pess -> pess，middleware -> middleware，tbos -> tbos
  const defaultNamespace = (project: string) => project || ''

  return (
    <div className="space-y-6 p-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">
            {envSection === 'templates'
              ? '模板管理'
              : envSection === 'envs'
                ? '环境管理'
                : envSection === 'scripts'
                  ? '脚本管理'
                  : '工单管理'}
          </h2>
          <p className="text-sm text-muted-foreground">
            {envSection === 'templates'
              ? '模板 = 有序步骤（Helm 部署 / 脚本 / SQL），可编辑、可复制、一键下发。'
              : envSection === 'envs'
                ? '已下发的环境：按集群分页查看就绪状态、Pod 明细和访问地址，可删除环境。'
                : envSection === 'scripts'
                  ? '脚本库：一次下发实际执行的脚本与初始化 SQL；脚本可插在模板任意位置，也可声明参数。'
                  : '下发工单：每次下发的执行状态与完整日志。'}
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" size="sm" onClick={() => void load()}>
            <RefreshCw className="mr-1 size-3.5" />
            刷新
          </Button>
          {envSection === 'templates' && (
            <Button size="sm" onClick={openCreate}>
              <Plus className="mr-1 size-3.5" />
              新建模板
            </Button>
          )}
          {envSection === 'scripts' && (
            <Button size="sm" onClick={openCreateScript}>
              <Plus className="mr-1 size-3.5" />
              新建脚本
            </Button>
          )}
          {envSection === 'envs' && (
            <Button
              size="sm"
              onClick={() => {
                setCloneTarget('')
                setCloneOpen(true)
              }}
            >
              <Copy className="mr-1 size-3.5" />
              克隆环境
            </Button>
          )}
        </div>
      </div>

      {envSection === 'templates' && (
        <>
          {error ? (
        <p className="text-sm text-destructive">{error}</p>
      ) : loading ? (
        <p className="py-8 text-center text-sm text-muted-foreground">加载模板…</p>
      ) : templates.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">
          还没有模板，点击「新建模板」创建一个。
        </p>
      ) : (
        <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
          {templates.map((t) => (
            <div key={t.id} className="flex flex-col rounded-lg border bg-card p-4">
              <div className="flex items-start gap-2">
                {t.locked ? (
                  <Lock className="mt-0.5 size-4 text-amber-600" />
                ) : (
                  <Layers className="mt-0.5 size-4 text-muted-foreground" />
                )}
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="truncate font-medium">{t.name}</span>
                    {t.locked && (
                      <span className="shrink-0 rounded bg-amber-100 px-1.5 py-0.5 text-[10px] text-amber-700">
                        已锁定
                      </span>
                    )}
                  </div>
                  <div className="text-xs text-muted-foreground">
                    {t.steps.length} 个步骤
                  </div>
                </div>
              </div>
              <p className="mt-2 flex-1 text-sm text-muted-foreground line-clamp-2">
                {t.description || '—'}
              </p>
              <ol className="mt-2 space-y-0.5 text-xs text-muted-foreground">
                {t.steps.slice(0, 4).map((s, i) => (
                  <li key={i} className="truncate">
                    {i + 1}. [{s.type}] {s.chart ? `${s.project}/${s.chart}` : s.name || s.script.slice(0, 18)}
                  </li>
                ))}
                {t.steps.length > 4 ? <li>… 共 {t.steps.length} 步</li> : null}
              </ol>
              <div className="mt-4 flex flex-wrap items-center gap-2">
                <Button size="sm" onClick={() => openDeploy(t)}>
                  <Plus className="mr-1 size-3.5" />
                  下发
                </Button>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={t.locked}
                  title={t.locked ? '已锁定，先解锁才能编辑' : undefined}
                  onClick={() => openEdit(t)}
                >
                  <Pencil className="mr-1 size-3.5" />
                  编辑
                </Button>
                <Button size="sm" variant="outline" onClick={() => void duplicateTemplate(t)}>
                  <Copy className="mr-1 size-3.5" />
                  复制
                </Button>
                <Button size="sm" variant="outline" onClick={() => void toggleLock(t)}>
                  {t.locked ? (
                    <>
                      <Unlock className="mr-1 size-3.5" />
                      解锁
                    </>
                  ) : (
                    <>
                      <Lock className="mr-1 size-3.5" />
                      锁定
                    </>
                  )}
                </Button>
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={t.locked}
                  title={t.locked ? '已锁定，先解锁才能删除' : undefined}
                  onClick={() => setTemplateToDelete(t)}
                >
                  <Trash2 className="mr-1 size-3.5" />
                  删除
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}
        </>
      )}

      {envSection === 'envs' && (
      <div className="space-y-3">
        {envTabClusters.length > 1 && (
          <div className="flex flex-wrap items-center gap-1.5">
            {envTabClusters.map((cl) => {
              const count = envs.filter((e) => e.cluster === cl).length
              const active = cl === activeEnvCluster
              return (
                <button
                  key={cl}
                  type="button"
                  onClick={() => setEnvCluster(cl)}
                  className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-xs transition-colors ${
                    active
                      ? 'border-primary/40 bg-primary/10 font-medium text-primary'
                      : 'border-border text-muted-foreground hover:bg-accent/60 hover:text-foreground'
                  }`}
                >
                  <Server className="h-3 w-3" />
                  <span className="font-mono">{cl}</span>
                  <span
                    className={`rounded px-1 text-[10px] ${
                      active ? 'bg-primary/15' : 'bg-muted'
                    }`}
                  >
                    {count}
                  </span>
                </button>
              )
            })}
          </div>
        )}

        {envsInTab.length === 0 ? (
          <p className="py-4 text-center text-sm text-muted-foreground">暂无</p>
        ) : (
          <div className="overflow-hidden rounded-lg border">
            <table className="w-full text-sm">
              <thead className="bg-muted/50 text-xs text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 text-left">环境</th>
                  <th className="px-3 py-2 text-left">命名空间</th>
                  <th className="px-3 py-2 text-left">状态</th>
                  <th className="px-3 py-2 text-left">标签</th>
                  {envsInTab.some((e) => e.webUrl || e.tbosUrl) && (
                    <th className="px-3 py-2 text-left">访问地址</th>
                  )}
                  <th className="px-3 py-2 text-right">操作</th>
                </tr>
              </thead>
              <tbody>
                {envsInTab.map((e) => (
                  <tr key={e.namespace} className="border-t">
                    <td className="px-3 py-2 font-medium">{e.name}</td>
                    <td className="px-3 py-2 font-mono text-xs">{e.namespace}</td>
                    <td className="px-3 py-2">
                      {(() => {
                        const st = e.state || (e.phase === 'Terminating' ? 'deleting' : e.healthy ? 'active' : 'degraded')
                        const map: Record<string, { label: string; cls: string; spin?: boolean }> = {
                          provisioning: { label: '下发中', cls: 'bg-blue-100 text-blue-700', spin: true },
                          active: { label: '运行中', cls: 'bg-green-100 text-green-700' },
                          degraded: { label: '异常', cls: 'bg-amber-100 text-amber-700' },
                          deleting: { label: '删除中', cls: 'bg-muted text-muted-foreground', spin: true },
                        }
                        const v = map[st] || map.active
                        return (
                          <span className={`inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-xs ${v.cls}`}>
                            {v.spin && <RefreshCw className="size-3 animate-spin" />}
                            {v.label}
                            {st === 'degraded' && (
                              <span className="opacity-70">{e.ready}/{e.total}</span>
                            )}
                          </span>
                        )
                      })()}
                    </td>
                    <td className="px-3 py-2">
                      <div className="flex flex-wrap items-center gap-1 text-xs">
                        {e.app && <span className="rounded bg-muted px-1.5 py-0.5">{e.app}</span>}
                        {e.stage && (
                          <span className="rounded border px-1.5 py-0.5 text-muted-foreground">{e.stage}</span>
                        )}
                        {e.owner && <span className="text-muted-foreground">@{e.owner}</span>}
                        {!e.app && !e.stage && !e.owner && (
                          <span className="text-muted-foreground">未打标签</span>
                        )}
                      </div>
                    </td>
                    {envsInTab.some((e) => e.webUrl || e.tbosUrl) && (
                      <td className="px-3 py-2">
                        <div className="flex flex-col gap-0.5 text-xs">
                          {e.webUrl && (
                            <a
                              href={e.webUrl}
                              target="_blank"
                              rel="noreferrer"
                              title="PESS 用自签名证书；浏览器提示不安全时选择「继续前往」即可"
                              className="inline-flex w-fit items-center gap-1 font-mono text-primary hover:underline"
                            >
                              <span className="rounded bg-muted px-1 py-0.5 text-[10px] font-sans text-muted-foreground">
                                PESS
                              </span>
                              {e.webUrl}
                            </a>
                          )}
                          {e.tbosUrl && (
                            <a
                              href={e.tbosUrl}
                              target="_blank"
                              rel="noreferrer"
                              className="inline-flex w-fit items-center gap-1 font-mono text-primary hover:underline"
                            >
                              <span className="rounded bg-muted px-1 py-0.5 text-[10px] font-sans text-muted-foreground">
                                TBOS
                              </span>
                              {e.tbosUrl}
                            </a>
                          )}
                          {!e.webUrl && !e.tbosUrl && (
                            <span className="text-muted-foreground">—</span>
                          )}
                        </div>
                      </td>
                    )}
                    <td className="px-3 py-2 text-right">
                      <Button size="sm" variant="ghost" onClick={() => void openEnvPods(e)}>
                        详情
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => {
                          setMetaEnv(e)
                          setMetaForm({ owner: e.owner || '', app: e.app || '', stage: e.stage || '' })
                        }}
                      >
                        标签
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        className="text-destructive"
                        disabled={e.phase === 'Terminating'}
                        onClick={() => {
                          setDropDbOnDelete(false)
                          setEnvToDelete(e)
                        }}
                      >
                        删除
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      )}

      {envSection === 'scripts' && (
      <div className="space-y-3">
        {scripts.length === 0 ? (
          <p className="py-4 text-center text-sm text-muted-foreground">暂无</p>
        ) : (
          <div className="overflow-hidden rounded-lg border">
            <table className="w-full text-sm">
              <thead className="bg-muted/50 text-xs text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 text-left">名称</th>
                  <th className="w-[80px] px-3 py-2 text-left">类型</th>
                  <th className="px-3 py-2 text-left">说明</th>
                  <th className="w-[90px] px-3 py-2 text-left">来源</th>
                  <th className="w-[200px] px-3 py-2 text-right">操作</th>
                </tr>
              </thead>
              <tbody>
                {scripts.map((s) => (
                  <tr key={s.id} className="border-t">
                    <td className="min-w-[180px] px-3 py-2 font-medium">{s.name}</td>
                    <td className="px-3 py-2">
                      <span className="rounded bg-muted px-1.5 py-0.5 text-xs">
                        {s.kind === 'sql' ? 'SQL' : '脚本'}
                      </span>
                    </td>
                    <td className="px-3 py-2 text-xs text-muted-foreground">{s.description || '—'}</td>
                    <td className="px-3 py-2 text-xs">
                      {s.builtin ? (
                        <span className="text-muted-foreground">内置只读</span>
                      ) : (
                        <span className="text-primary">自建</span>
                      )}
                    </td>
                    <td className="whitespace-nowrap px-3 py-2 text-right">
                      <Button size="sm" variant="ghost" onClick={() => setScriptView(s)}>
                        查看
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => openEditScript(s)}
                      >
                        编辑
                      </Button>
                      <Button
                        size="sm"
                        variant="ghost"
                        className="text-destructive"
                        disabled={s.builtin}
                        title={s.builtin ? '内置脚本不可删除（重启会重新补回）' : undefined}
                        onClick={() => void deleteScript(s)}
                      >
                        删除
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      )}

      <Dialog open={!!scriptView} onOpenChange={(o) => !o && setScriptView(null)}>
        <DialogContent className="sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>{scriptView?.name}</DialogTitle>
            <DialogDescription>
              {scriptView?.kind === 'sql' ? 'SQL' : '脚本'}
              {scriptView?.builtin ? ' · 内置脚本（可改名/改内容）' : ' · 自建'}
            </DialogDescription>
          </DialogHeader>
          {scriptView?.description && (
            <p className="text-sm text-muted-foreground">{scriptView.description}</p>
          )}
          {scriptView && scriptView.params && scriptView.params.length > 0 && (
            <div className="rounded-md border p-2 text-xs">
              <div className="mb-1 text-muted-foreground">参数（内容里用 {'{{key}}'} 占位）</div>
              <div className="flex flex-wrap gap-x-4 gap-y-1">
                {scriptView.params.map((p) => (
                  <span key={p.key} className="font-mono">
                    {`{{${p.key}}}`}
                    <span className="ml-1 font-sans text-muted-foreground">
                      {p.label}
                      {p.default ? `（默认 ${p.default}）` : ''}
                    </span>
                  </span>
                ))}
              </div>
            </div>
          )}
          <pre className="max-h-[55vh] overflow-auto rounded-md border bg-muted/40 p-3 text-xs leading-relaxed">
            {scriptView?.content}
          </pre>
        </DialogContent>
      </Dialog>

      <Dialog open={!!scriptEdit} onOpenChange={(o) => !o && setScriptEdit(null)}>
        <DialogContent className="sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>{scriptEdit && scriptEdit.id > 0 ? '编辑脚本' : '新建脚本'}</DialogTitle>
            <DialogDescription>
              自建脚本可保存到脚本库，并在模板的「脚本 / SQL」步骤里直接引用。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label>名称</Label>
            <Input
              value={scriptForm.name}
              onChange={(e) => setScriptForm((f) => ({ ...f, name: e.target.value }))}
              placeholder="例如 清理过期数据"
            />
            <div className="space-y-2">
              <Label>类型</Label>
              <select
                className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
                value={scriptForm.kind}
                onChange={(e) =>
                  setScriptForm((f) => ({ ...f, kind: e.target.value as 'script' | 'sql' }))
                }
              >
                <option value="script">脚本（shell）</option>
                <option value="sql">SQL</option>
              </select>
            </div>
            <Label>说明</Label>
            <Input
              value={scriptForm.description}
              onChange={(e) => setScriptForm((f) => ({ ...f, description: e.target.value }))}
              placeholder="一句话说明这条脚本做什么"
            />
            <div className="flex items-center justify-between">
              <Label>参数（内容里用 {'{{key}}'} 占位）</Label>
              <Button
                size="sm"
                variant="outline"
                onClick={() =>
                  setScriptForm((f) => ({
                    ...f,
                    params: [...f.params, { key: '', label: '', default: '', required: false }],
                  }))
                }
              >
                <Plus className="mr-1 size-3.5" />
                加参数
              </Button>
            </div>
            {scriptForm.params.length === 0 ? (
              <p className="text-xs text-muted-foreground">
                没有参数。加参数后可在插入模板步骤时填值。
              </p>
            ) : (
              <div className="space-y-2">
                {scriptForm.params.map((p, pi) => (
                  <div key={pi} className="grid grid-cols-[1fr_1fr_1fr_auto] items-center gap-2">
                    <Input
                      placeholder="key，如 NS"
                      value={p.key}
                      onChange={(e) =>
                        setScriptForm((f) => ({
                          ...f,
                          params: f.params.map((x, i) =>
                            i === pi ? { ...x, key: e.target.value } : x
                          ),
                        }))
                      }
                    />
                    <Input
                      placeholder="显示名"
                      value={p.label}
                      onChange={(e) =>
                        setScriptForm((f) => ({
                          ...f,
                          params: f.params.map((x, i) =>
                            i === pi ? { ...x, label: e.target.value } : x
                          ),
                        }))
                      }
                    />
                    <Input
                      placeholder="默认值"
                      value={p.default}
                      onChange={(e) =>
                        setScriptForm((f) => ({
                          ...f,
                          params: f.params.map((x, i) =>
                            i === pi ? { ...x, default: e.target.value } : x
                          ),
                        }))
                      }
                    />
                    <Button
                      size="sm"
                      variant="ghost"
                      onClick={() =>
                        setScriptForm((f) => ({
                          ...f,
                          params: f.params.filter((_, i) => i !== pi),
                        }))
                      }
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
            <Label>内容</Label>
            <textarea
              className="h-64 w-full rounded-md border border-input bg-background p-3 font-mono text-xs"
              value={scriptForm.content}
              onChange={(e) => setScriptForm((f) => ({ ...f, content: e.target.value }))}
              placeholder="shell 命令或 SQL 语句"
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setScriptEdit(null)}>
              取消
            </Button>
            <Button disabled={savingScript} onClick={() => void saveScript()}>
              {savingScript ? '保存中…' : '保存'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!envPods} onOpenChange={(o) => !o && setEnvPods(null)}>
        <DialogContent className="sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>Pod 状态 · {envPods?.env.name}</DialogTitle>
            <DialogDescription>
              {envPods?.env.cluster} / {envPods?.env.namespace}
            </DialogDescription>
          </DialogHeader>
          <div className="max-h-[55vh] overflow-auto rounded-md border">
            <table className="w-full text-sm">
              <thead className="sticky top-0 bg-muted/80 text-xs text-muted-foreground">
                <tr>
                  <th className="px-2 py-1.5 text-left">Pod</th>
                  <th className="px-2 py-1.5 text-left">阶段</th>
                  <th className="px-2 py-1.5 text-left">就绪</th>
                  <th className="px-2 py-1.5 text-left">重启</th>
                  <th className="px-2 py-1.5 text-left">异常</th>
                </tr>
              </thead>
              <tbody>
                {(envPods?.pods || []).map((p) => (
                  <tr key={p.name} className="border-t">
                    <td className="px-2 py-1.5 font-mono text-xs">{p.name}</td>
                    <td className="px-2 py-1.5 text-xs">{p.phase}</td>
                    <td className="px-2 py-1.5">
                      <span className={p.ready ? 'text-green-600' : 'text-red-600'}>
                        {p.ready ? '就绪' : '未就绪'}
                      </span>
                    </td>
                    <td className="px-2 py-1.5 text-xs">{p.restarts}</td>
                    <td className="px-2 py-1.5 text-xs text-muted-foreground">
                      {p.message || '—'}
                    </td>
                  </tr>
                ))}
                {(envPods?.pods || []).length === 0 && (
                  <tr>
                    <td
                      colSpan={5}
                      className="px-2 py-3 text-center text-xs text-muted-foreground"
                    >
                      加载中…
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEnvPods(null)}>
              关闭
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!envToDelete} onOpenChange={(o) => !o && setEnvToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除环境「{envToDelete?.name}」？</DialogTitle>
            <DialogDescription>
              会卸载该环境所有 Helm release 并删除命名空间 {envToDelete?.namespace}，不可恢复。
            </DialogDescription>
          </DialogHeader>
          {sharesBusinessDatabase(envToDelete?.name) && (
            <div className="flex items-start gap-2 rounded-md border border-destructive/40 bg-destructive/5 p-3">
              <Checkbox
                id="drop-db-on-delete"
                checked={dropDbOnDelete}
                onCheckedChange={(v) => setDropDbOnDelete(v === true)}
                disabled={deletingEnv}
              />
              <div className="space-y-1">
                <Label htmlFor="drop-db-on-delete" className="text-sm font-medium">
                  同时清理数据库
                </Label>
                <p className="text-xs text-muted-foreground">
                  删除 PESS/TBOS 共用的 13 个业务库（alarm、asset、base、cloudPESS 等）及全部数据，
                  不可恢复。PESS 和 TBOS 一起卸载时勾选；只卸其中一个请勿勾选，否则另一个会丢数据。
                </p>
              </div>
            </div>
          )}
          <DialogFooter>
            <Button
              variant="outline"
              onClick={() => setEnvToDelete(null)}
              disabled={deletingEnv}
            >
              取消
            </Button>
            <Button variant="destructive" onClick={() => void deleteEnv()} disabled={deletingEnv}>
              {deletingEnv ? '删除中…' : '删除'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {envSection === 'tasks' && (
      <div className="space-y-3">
        {tasks.length === 0 ? (
          <p className="py-4 text-center text-sm text-muted-foreground">暂无工单</p>
        ) : (
          <div className="overflow-hidden rounded-lg border">
            <table className="w-full text-sm">
              <thead className="bg-muted/50 text-xs text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 text-left">模板</th>
                  <th className="px-3 py-2 text-left">集群</th>
                  <th className="px-3 py-2 text-left">命名空间</th>
                  <th className="px-3 py-2 text-left">状态</th>
                  <th className="px-3 py-2 text-left">时间</th>
                  <th className="px-3 py-2 text-right">操作</th>
                </tr>
              </thead>
              <tbody>
                {tasks.map((t) => (
                  <tr key={t.id} className="border-t">
                    <td className="px-3 py-2">{t.templateName}</td>
                    <td className="px-3 py-2 font-mono text-xs">{t.cluster || '—'}</td>
                    <td className="px-3 py-2 font-mono text-xs">{t.namespace || '—'}</td>
                    <td className="px-3 py-2">
                      <span
                        className={`inline-flex rounded-full px-2 py-0.5 text-xs ${
                          t.status === 'success'
                            ? 'bg-green-100 text-green-700'
                            : t.status === 'failed'
                              ? 'bg-red-100 text-red-700'
                              : 'bg-amber-100 text-amber-700'
                        }`}
                      >
                        {t.status}
                      </span>
                    </td>
                    <td className="px-3 py-2 text-xs text-muted-foreground">
                      {new Date(t.createdAt).toLocaleString()}
                    </td>
                    <td className="px-3 py-2 text-right">
                      <Button size="sm" variant="ghost" onClick={() => setLogTask(t)}>
                        日志
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      )}

      <Dialog open={cloneOpen} onOpenChange={setCloneOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>克隆环境</DialogTitle>
            <DialogDescription>
              把源环境的完整资源（中间件、副本数、配置）克隆成一个新环境，适合从 demo1 复刻验收环境。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label>源环境</Label>
            <select
              className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
              value={cloneSource}
              onChange={(e) => setCloneSource(e.target.value)}
            >
              {!envsInTab.some((e) => e.name === cloneSource) && (
                <option value={cloneSource}>{cloneSource}</option>
              )}
              {envsInTab.map((e) => (
                <option key={e.name} value={e.name}>
                  {e.name}（{e.ready}/{e.total}）
                </option>
              ))}
            </select>
            <Label>新环境名</Label>
            <Input
              value={cloneTarget}
              onChange={(e) => setCloneTarget(e.target.value)}
              placeholder="例如 test1（会创建 pess-test1）"
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCloneOpen(false)} disabled={cloning}>
              取消
            </Button>
            <Button onClick={() => void doClone()} disabled={cloning}>
              {cloning ? '提交中…' : '开始克隆'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!logTask} onOpenChange={(o) => !o && setLogTask(null)}>
        <DialogContent className="sm:max-w-4xl">
          <DialogHeader>
            <DialogTitle>工单日志 · {logTask?.templateName}</DialogTitle>
            <DialogDescription>
              {logTask?.cluster} / {logTask?.namespace || '—'} · {logTask?.status}
            </DialogDescription>
          </DialogHeader>
          <pre className="max-h-[50vh] overflow-auto whitespace-pre-wrap rounded-md bg-muted/40 p-3 text-xs">
            {logTask?.log || '(暂无日志)'}
          </pre>
          <DialogFooter>
            <Button variant="outline" onClick={() => setLogTask(null)}>
              关闭
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={editorOpen} onOpenChange={setEditorOpen}>
        <DialogContent className="max-h-[80vh] sm:max-w-4xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing ? '编辑模板' : '新建模板'}</DialogTitle>
            <DialogDescription>
              helm 步骤从中心仓选图表与版本；script/sql 步骤填脚本内容。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label>模板名</Label>
            <Input value={name} onChange={(e) => setName(e.target.value)} />
          </div>
          <div className="space-y-2">
            <Label>描述</Label>
            <Input value={description} onChange={(e) => setDescription(e.target.value)} />
          </div>

          <div className="space-y-2">
            <Label>步骤（共 {steps.length} 步）</Label>
            {steps.map((s, i) => (
              <div key={i} className="space-y-2 rounded-md border p-3">
                <div className="flex items-center justify-between">
                  <span className="text-xs font-medium">
                    第 {i + 1} 步 ·{' '}
                    {s.type === 'builtin'
                      ? `内置动作（${s.name || s.builtin}）`
                      : s.type === 'helm'
                        ? 'Helm 部署'
                        : s.type === 'sql'
                          ? 'SQL'
                          : '脚本'}
                  </span>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setSteps(steps.filter((_, idx) => idx !== i))}
                  >
                    <Trash2 className="size-3.5" />
                  </Button>
                </div>

                {s.type === 'builtin' ? (
                  <div className="space-y-2">
                    <div className="space-y-1">
                      <span className="text-xs text-muted-foreground">步骤名称（可改，仅影响显示）</span>
                      <Input
                        value={s.name}
                        onChange={(e) => updateStep(i, { name: e.target.value })}
                      />
                    </div>
                    {(s.builtin === 'middleware' || s.builtin === 'middleware-mysql') && (
                      <div className="space-y-1">
                        <span className="text-xs text-muted-foreground">数据库类型</span>
                        <select
                          className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
                          value={s.params?.db || 'tidb'}
                          onChange={(e) =>
                            updateStep(i, { params: { ...(s.params || {}), db: e.target.value } })
                          }
                        >
                          <option value="tidb">TiDB（TiDB Operator，默认）</option>
                          <option value="mysql">MySQL（KubeBlocks）</option>
                        </select>
                      </div>
                    )}
                    <p className="rounded-md bg-muted/40 p-2 text-xs text-muted-foreground">
                      由服务端执行，具体命令与 SQL 可在「脚本管理」里查看（
                      <span className="font-mono">{s.builtin}</span>
                      ）。删除此步骤即跳过该动作，位置可任意调整。
                    </p>
                  </div>
                ) : s.type === 'helm' ? (
                  <div className="space-y-2">
                    <div className="space-y-1">
                      <span className="text-xs text-muted-foreground">模块（部署什么）</span>
                      <select
                        value={s.chart ? chartKey(s.project, s.chart) : ''}
                        onChange={(e) => {
                          const [p, c] = e.target.value.split('/')
                          updateStep(i, {
                            project: p || '',
                            chart: c || '',
                            version: '',
                            namespace: p || '',
                          })
                        }}
                        className="h-9 w-full rounded-md border border-input bg-background px-2 text-sm"
                      >
                        <option value="">选择模块</option>
                        {chartOptions.map((c) => {
                          const k = chartKey(c.repositoryName, c.name)
                          return (
                            <option key={k} value={k}>
                              {k}
                            </option>
                          )
                        })}
                      </select>
                    </div>
                    <div className="grid grid-cols-2 gap-2">
                      <div className="space-y-1">
                        <span className="text-xs text-muted-foreground">步骤名称（可留空）</span>
                        <Input
                          placeholder="如 auth"
                          value={s.name}
                          onChange={(e) => updateStep(i, { name: e.target.value })}
                        />
                      </div>
                      <div className="space-y-1">
                        <span className="text-xs text-muted-foreground">命名空间（默认按模块）</span>
                        <Input
                          placeholder={defaultNamespace(s.project) || '例如 pess'}
                          value={s.namespace}
                          onChange={(e) => updateStep(i, { namespace: e.target.value })}
                        />
                      </div>
                    </div>
                    <details className="text-xs">
                      <summary className="cursor-pointer text-muted-foreground">
                        手动输入项目/图表
                      </summary>
                      <div className="mt-2 grid grid-cols-2 gap-2">
                        <Input
                          placeholder="项目，如 pess"
                          value={s.project}
                          onChange={(e) => updateStep(i, { project: e.target.value })}
                        />
                        <Input
                          placeholder="图表，如 auth"
                          value={s.chart}
                          onChange={(e) => updateStep(i, { chart: e.target.value })}
                        />
                      </div>
                    </details>
                  </div>
                ) : (
                  <div className="space-y-1">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs text-muted-foreground">
                        {s.type === 'sql' ? 'SQL 语句' : 'Shell 脚本'}
                      </span>
                      <select
                        className="h-7 max-w-[260px] rounded-md border border-input bg-background px-2 text-xs"
                        value=""
                        onChange={(e) => {
                          const picked = scripts.find((x) => String(x.id) === e.target.value)
                          if (!picked) return
                          const params: Record<string, string> = {}
                          for (const p of picked.params || []) {
                            params[p.key] = p.default || ''
                          }
                          updateStep(i, { script: picked.content, params })
                        }}
                      >
                        <option value="">从脚本库插入…</option>
                        {scripts
                          .filter((x) => (s.type === 'sql' ? x.kind === 'sql' : x.kind === 'script'))
                          .map((x) => (
                            <option key={x.id} value={x.id}>
                              {x.name}
                              {x.builtin ? '（内置）' : ''}
                            </option>
                          ))}
                      </select>
                    </div>
                    <textarea
                      className="h-24 w-full rounded-md border border-input bg-background p-2 font-mono text-xs"
                      placeholder={s.type === 'sql' ? 'SQL 语句' : 'Shell 脚本'}
                      value={s.script}
                      onChange={(e) => updateStep(i, { script: e.target.value })}
                    />
                    {s.params && Object.keys(s.params).length > 0 && (
                      <div className="rounded-md border bg-muted/30 p-2">
                        <div className="mb-1 text-xs text-muted-foreground">
                          参数取值（替换内容里的 {'{{key}}'}）
                        </div>
                        <div className="grid grid-cols-2 gap-2">
                          {Object.entries(s.params).map(([k, v]) => (
                            <div key={k} className="space-y-1">
                              <span className="font-mono text-xs text-muted-foreground">
                                {`{{${k}}}`}
                              </span>
                              <Input
                                value={v}
                                onChange={(e) =>
                                  updateStep(i, {
                                    params: { ...(s.params || {}), [k]: e.target.value },
                                  })
                                }
                              />
                            </div>
                          ))}
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </div>
            ))}
            <div className="flex gap-1 pt-1">
              <Button size="sm" variant="outline" onClick={() => setSteps([...steps, newStep('helm')])}>
                + Helm
              </Button>
              <Button size="sm" variant="outline" onClick={() => setSteps([...steps, newStep('script')])}>
                + 脚本
              </Button>
              <Button size="sm" variant="outline" onClick={() => setSteps([...steps, newStep('sql')])}>
                + SQL
              </Button>
            </div>
          </div>

          <DialogFooter>
            <Button variant="outline" onClick={() => setEditorOpen(false)} disabled={saving}>
              取消
            </Button>
            <Button onClick={() => void save()} disabled={saving}>
              {saving ? '保存中…' : '保存'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!deployTemplate} onOpenChange={(o) => !o && setDeployTemplate(null)}>
        <DialogContent className="max-h-[80vh] sm:max-w-5xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>下发「{deployTemplate?.name}」</DialogTitle>
            <DialogDescription>
              {isBaseTemplate
                ? '输入节点 IP / 账号密码，后端生成 KubeKey 配置并调用 deploy 建集群（异步骤，含 Longhorn）。'
                : '选目标集群，确认每个模块的命名空间和镜像版本，提交后生成工单。'}
            </DialogDescription>
          </DialogHeader>
          {isBaseTemplate ? (
            <>
              <div className="grid grid-cols-2 gap-3">
                <div className="space-y-2">
                  <Label>集群名 *</Label>
                  <Input
                    value={provName}
                    onChange={(e) => setProvName(e.target.value)}
                    placeholder="例如 173.86"
                  />
                </div>
                <div className="space-y-2">
                  <Label>K8s 版本</Label>
                  <Input value={provVersion} onChange={(e) => setProvVersion(e.target.value)} />
                </div>
              </div>
              <div className="space-y-2">
                <Label>节点列表 *（每行：IP 用户名 密码）</Label>
                <Textarea
                  value={provNodes}
                  onChange={(e) => setProvNodes(e.target.value)}
                  rows={5}
                  className="font-mono text-xs"
                  placeholder={
                    '192.168.173.86 root password\n192.168.173.87 root password\n192.168.173.88 root password'
                  }
                />
              </div>
              <div className="space-y-2">
                <Label>制品目录</Label>
                <Input value={provPkgDir} onChange={(e) => setProvPkgDir(e.target.value)} />
              </div>
              {provLog && (
                <div className="space-y-1 rounded-md border p-3 text-xs">
                  <div className="flex items-center justify-between">
                    <span className="font-medium">
                      底座下发{' '}
                      {provStatus === 'success' ? '完成' : provStatus === 'failed' ? '失败' : '进行中…'}
                    </span>
                    <span className="font-mono text-muted-foreground">{provTaskId}</span>
                  </div>
                  <pre className="max-h-40 overflow-auto rounded bg-muted/40 p-2 text-[11px] leading-relaxed">
                    {provLog}
                  </pre>
                </div>
              )}
            </>
          ) : (
            <div className="space-y-2">
              <Label>目标集群</Label>
              <select
                value={targetCluster}
                onChange={(e) => setTargetCluster(e.target.value)}
                className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
              >
                {clusters.map((c) => (
                  <option key={c.name} value={c.name}>
                    {c.name}
                  </option>
                ))}
              </select>
            </div>
          )}

          {isMiddlewareTemplate && deploySteps.length > 0 && (
            <div className="space-y-2 rounded-md border p-3">
              <Label>数据库类型</Label>
              <select
                value={deployDB}
                onChange={(e) => setDeployDB(e.target.value)}
                className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
              >
                <option value="tidb">TiDB（TiDB Operator）</option>
                <option value="mysql">MySQL（chart 下发）</option>
              </select>
              <p className="text-xs text-muted-foreground">
                只影响「数据库（TiDB/MySQL）」这一步；TiDB 资源占用大，节点内存小时建议选 MySQL。
              </p>
            </div>
          )}

          {isMiddlewareTemplate && deploySteps.length > 0 && (
            <div className="space-y-2 rounded-md border p-3">
              <Label>组件选择（取消勾选的组件本次不安装）</Label>
              <div className="grid grid-cols-2 gap-2">
                {deploySteps.map((s, i) => {
                  // 数据库那一步由上面的「数据库类型」控制，不再作为可勾选组件出现，
                  // 否则选了 TiDB 还会看到一个 middleware-mysql。
                  if (s.type === 'builtin' && (s.builtin === 'middleware' || s.builtin === 'middleware-mysql')) {
                    return null
                  }
                  return (
                    <label key={i} className="flex items-center gap-2 text-sm">
                      <input
                        type="checkbox"
                        checked={!excludedSteps.includes(i)}
                        onChange={(e) => {
                          const checked = e.target.checked
                          setExcludedSteps((prev) =>
                            checked ? prev.filter((x) => x !== i) : [...prev, i]
                          )
                        }}
                      />
                      <span className="font-mono text-xs">
                        {s.chart || s.builtin || s.type}
                      </span>
                    </label>
                  )
                })}
              </div>
            </div>
          )}

          <div className="flex flex-wrap items-center gap-2">
            <span className="text-xs text-muted-foreground">
              共 {deploySteps.filter((s) => s.type === 'helm').length} 个 Helm 模块
            </span>
            <div className="ml-auto flex items-center gap-1">
              <Input
                className="h-8 w-32"
                placeholder="批量命名空间"
                value={batchNS}
                onChange={(e) => setBatchNS(e.target.value)}
              />
              <Button size="sm" variant="outline" disabled={!batchNS.trim()} onClick={applyBatchNS}>
                应用
              </Button>
              <select
                className="h-8 rounded-md border border-input bg-background px-2 text-xs"
                value={batchVersion}
                onChange={(e) => applyBatchVersion(e.target.value)}
              >
                <option value="">批量设版本</option>
                {allImageTags().map((v) => (
                  <option key={v} value={v}>
                    {v}
                  </option>
                ))}
              </select>
            </div>
          </div>

          <div className="max-h-[45vh] overflow-auto rounded-md border">
            <table className="w-full text-sm">
              <thead className="sticky top-0 bg-muted/80 text-xs text-muted-foreground">
                <tr>
                  <th className="px-2 py-1.5 text-left">模块</th>
                  <th className="w-[150px] px-2 py-1.5 text-left">命名空间</th>
                  <th className="w-[190px] px-2 py-1.5 text-left">镜像版本</th>
                </tr>
              </thead>
              <tbody>
                {deploySteps.map((s, i) => (
                  <tr key={i} className="border-t">
                    <td className="px-2 py-1.5 font-mono text-xs">
                      {s.type === 'helm'
                        ? chartKey(s.project, s.chart)
                        : s.builtin === 'middleware' || s.builtin === 'middleware-mysql'
                          ? `[builtin] 数据库（${deployDB === 'mysql' ? 'MySQL' : 'TiDB'}）`
                          : `[${s.type}] ${s.name || ''}`}
                    </td>
                    <td className="px-2 py-1.5">
                      {s.type === 'helm' ? (
                        <Input
                          className="h-8"
                          value={s.namespace}
                          onChange={(e) => updateDeployStep(i, { namespace: e.target.value })}
                        />
                      ) : (
                        <span className="text-xs text-muted-foreground">—</span>
                      )}
                    </td>
                    <td className="px-2 py-1.5">
                      {s.type === 'helm' ? (
                        <select
                          className="h-8 w-full rounded-md border border-input bg-background px-2 text-xs"
                          value={s.version}
                          onChange={(e) => updateDeployStep(i, { version: e.target.value })}
                        >
                          <option value="">latest</option>
                          {imageTags(s.project, s.chart)
                            .filter((v) => v !== 'latest')
                            .map((v) => (
                            <option key={v} value={v}>
                              {v}
                            </option>
                          ))}
                        </select>
                      ) : (
                        <span className="text-xs text-muted-foreground">—</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>

          <DialogFooter className="sm:justify-between">
            <Button variant="outline" onClick={() => void runPlan()} disabled={planning}>
              {planning ? '预估中…' : '资源预估'}
            </Button>
            <Button variant="outline" onClick={() => void loadManifest()} disabled={loadingManifest}>
              {loadingManifest ? '解析中…' : '导出清单'}
            </Button>
            <Button
              variant="outline"
              onClick={() => void exportBundle()}
              disabled={!manifest?.ok || exportTask?.status === 'running'}
              title={!manifest?.ok ? '请先点「导出清单」确认依赖完整' : undefined}
            >
              {exportTask?.status === 'running' ? '导出中…' : '导出离线包'}
            </Button>
            <div className="flex gap-2">
              <Button variant="outline" onClick={() => setDeployTemplate(null)} disabled={deploying}>
                取消
              </Button>
              <Button
                onClick={() => void (isBaseTemplate ? submitBaseProvision() : provision())}
                disabled={deploying}
              >
                {deploying ? '提交中…' : isBaseTemplate ? '下发底座' : '提交工单'}
              </Button>
            </div>
          </DialogFooter>

          {exportTask && (
            <div className="space-y-1 rounded-md border p-3 text-xs">
              <div className="flex items-center justify-between">
                <span className="font-medium">
                  离线包导出 {exportTask.status === 'success' ? '完成' : exportTask.status === 'failed' ? '失败' : '进行中…'}
                </span>
                <span className="font-mono text-muted-foreground">{exportTask.dir}</span>
              </div>
              {exportTask.status === 'running' && (
                <div className="h-1 w-full overflow-hidden rounded bg-muted">
                  <div className="h-full w-1/3 animate-pulse rounded bg-primary" />
                </div>
              )}
              {exportTask.log && (
                <pre className="max-h-32 overflow-auto rounded bg-muted/40 p-2 text-[11px] leading-relaxed">
                  {exportTask.log.split('\n').slice(-8).join('\n')}
                </pre>
              )}
            </div>
          )}

          {manifest && (
            <div className="space-y-2 rounded-md border p-3 text-xs">
              <div className="flex items-center justify-between">
                <span className="font-medium">离线交付包清单</span>
                <span className={manifest.ok ? 'text-green-600' : 'text-destructive'}>
                  {manifest.ok
                    ? '依赖完整'
                    : `缺 ${manifest.missing.length} 项`}
                </span>
              </div>
              <div>
                Chart {manifest.charts.length} 个：
                <span className="font-mono">
                  {manifest.charts.map((c) => c.chart + ':' + c.version).join(', ') || '—'}
                </span>
              </div>
              <div>镜像 {manifest.images.length} 个（构建时已指向节点本地仓库，导入时自动映射）</div>
              {manifest.missing.length > 0 && (
                <ul className="max-h-24 list-disc overflow-auto pl-4 text-destructive">
                  {manifest.missing.slice(0, 8).map((m, i) => (
                    <li key={i} className="truncate" title={m}>
                      {m}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}

          {plan && (
            <div className="space-y-2 rounded-md border p-3 text-xs">
              <div className="flex items-center justify-between">
                <span className="font-medium">资源预估（{plan.namespace}）</span>
                <span className={plan.fits ? 'text-green-600' : 'text-destructive'}>
                  {plan.fits ? '资源充足' : '资源不足'}
                </span>
              </div>
              <div className="grid grid-cols-2 gap-x-6 gap-y-1">
                <span>需要 CPU：{plan.total.cpu} 核</span>
                <span>集群剩余：{plan.cluster.freeCpu} / {plan.cluster.allocatableCpu} 核</span>
                <span>需要内存：{plan.total.memory} GiB</span>
                <span>集群剩余：{plan.cluster.freeMemory} / {plan.cluster.allocatableMemory} GiB</span>
                <span>Pod 数：{plan.total.pods}</span>
                <span>存储申请：{plan.total.storage} GiB</span>
              </div>
              {plan.warnings.length > 0 && (
                <ul className="list-disc space-y-0.5 pl-4 text-amber-700">
                  {plan.warnings.map((w, i) => (
                    <li key={i}>{w}</li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!metaEnv} onOpenChange={(o) => !o && setMetaEnv(null)}>
        <DialogContent className="sm:max-w-[420px]">
          <DialogHeader>
            <DialogTitle>环境标签</DialogTitle>
            <DialogDescription>
              {metaEnv?.namespace}　标签写在命名空间的 labels 上，kubectl 也能查到。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1">
              <Label>应用</Label>
              <Input
                value={metaForm.app}
                onChange={(e) => setMetaForm((f) => ({ ...f, app: e.target.value }))}
                placeholder="如 PESS / TBOS"
              />
            </div>
            <div className="space-y-1">
              <Label>阶段</Label>
              <select
                className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
                value={metaForm.stage}
                onChange={(e) => setMetaForm((f) => ({ ...f, stage: e.target.value }))}
              >
                <option value="">未设置</option>
                <option value="dev">dev</option>
                <option value="test">test</option>
                <option value="prod">prod</option>
              </select>
            </div>
            <div className="space-y-1">
              <Label>归属人</Label>
              <Input
                value={metaForm.owner}
                onChange={(e) => setMetaForm((f) => ({ ...f, owner: e.target.value }))}
                placeholder="用户名"
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setMetaEnv(null)} disabled={savingMeta}>
              取消
            </Button>
            <Button onClick={() => void saveMeta()} disabled={savingMeta}>
              {savingMeta ? '保存中…' : '保存'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!templateToDelete} onOpenChange={(o) => !o && setTemplateToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除模板</DialogTitle>
            <DialogDescription>确定删除「{templateToDelete?.name}」？不可恢复。</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setTemplateToDelete(null)}>
              取消
            </Button>
            <Button variant="destructive" onClick={() => void removeTemplate()}>
              删除
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
