import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ChevronDown, Copy, Download, Package, RefreshCw, Trash2 } from 'lucide-react'
import { Link } from 'react-router-dom'
import { toast } from 'sonner'

import { apiClient } from '@/lib/api-client'
import { naturalSortBy } from '@/lib/natural-sort'
import { withSubPath } from '@/lib/subpath'
import { useCluster } from '@/hooks/use-cluster'
import { usePageTitle } from '@/hooks/use-page-title'
import { Button } from '@/components/ui/button'

interface TemplateStep {
  type: string
  name: string
  project: string
  chart: string
  version: string
  namespace: string
  script?: string
  builtin?: string
  params?: Record<string, string>
}

interface Template {
  id: number
  name: string
  description: string
  steps: TemplateStep[]
  locked?: boolean
}

interface RepoInfo {
  project: string
  name: string
  type: string
  tags: string[]
}

interface ExportManifest {
  template: string
  charts: { project: string; chart: string; version: string; ref: string }[]
  images: { source: string; localRef: string; found: boolean; err?: string }[]
  missing: string[]
  ok: boolean
}

interface ExportTask {
  id: number
  templateId: number
  templateName: string
  cluster: string
  status: string
  dir: string
  log: string
  createdAt: string
  deleted?: boolean
  available?: boolean
}

const statusMeta: Record<string, { dot: string; text: string; label: string }> = {
  success: { dot: 'bg-emerald-500', text: 'text-emerald-600 dark:text-emerald-400', label: '完成' },
  failed: { dot: 'bg-red-500', text: 'text-red-600 dark:text-red-400', label: '失败' },
  running: { dot: 'bg-blue-500 animate-pulse', text: 'text-blue-600 dark:text-blue-400', label: '构建中' },
  pending: { dot: 'bg-amber-500', text: 'text-amber-600 dark:text-amber-400', label: '排队中' },
}
const unknownStatus = { dot: 'bg-muted-foreground', text: 'text-muted-foreground', label: '未知状态' }

// 日志只渲染尾部，避免构建日志持续增长时卡顿
const LOG_TAIL = 500

// 包级别判定，与后端 templateHasBase/templateHasWorkload 保持一致
function bundleLevel(steps: TemplateStep[]): string {
  const hasBase = steps.some(
    (s) => s.type === 'builtin' && ['base', 'bootstrap', 'kk', 'kubekey'].includes(s.builtin || '')
  )
  const hasWorkload = steps.some((s) => ['helm', 'script', 'sql'].includes(s.type))
  if (hasBase && hasWorkload) return '整包'
  if (hasBase) return '底座包'
  return '单包'
}

export function OfflineBundlePage() {
  usePageTitle('离线包构建')
  const { currentCluster } = useCluster()
  const [templates, setTemplates] = useState<Template[]>([])
  const [repos, setRepos] = useState<RepoInfo[]>([])
  const [tasks, setTasks] = useState<ExportTask[]>([])
  const [templateId, setTemplateId] = useState<number | ''>('')
  const [batchVersion, setBatchVersion] = useState('')
  const [batchByGroup, setBatchByGroup] = useState<Record<string, string>>({})
  const [steps, setSteps] = useState<TemplateStep[]>([])
  const [building, setBuilding] = useState(false)
  const [expanded, setExpanded] = useState<number | null>(null)
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [reposError, setReposError] = useState(false)
  const [stale, setStale] = useState(false)
  const lastTemplateId = useRef<number | ''>('')
  const prevStatus = useRef<Record<number, string>>({})

  const applyTasks = useCallback((next: ExportTask[]) => {
    for (const t of next) {
      const prev = prevStatus.current[t.id]
      if (prev && prev !== t.status) {
        if (t.status === 'success') {
          toast.success(`#${t.id} 构建完成，可下载`)
        } else if (t.status === 'failed') {
          toast.error(`#${t.id} 构建失败，已展开日志`)
          setExpanded(t.id)
        }
      }
      prevStatus.current[t.id] = t.status
    }
    setTasks(next)
  }, [])

  const load = useCallback(
    async (silent = false) => {
      if (!silent) setLoading(true)
      setLoadError(null)
      try {
        const [ts, es] = await Promise.all([
          apiClient.get<Template[]>('/env-templates'),
          apiClient.get<ExportTask[]>('/export-tasks').catch(() => {
            setStale(true)
            return []
          }),
        ])
        setTemplates(ts)
        applyTasks(es)
      } catch (e) {
        if (!silent) setLoadError((e as Error)?.message || '加载失败')
      } finally {
        if (!silent) setLoading(false)
      }
      try {
        setRepos(await apiClient.get<RepoInfo[]>('/registry/repositories'))
        setReposError(false)
      } catch {
        setRepos([])
        setReposError(true)
      }
    },
    [applyTasks]
  )

  useEffect(() => {
    void load()
  }, [load])

  // 有运行中任务时轮询（导出在服务端异步执行，关掉页面也会继续）
  useEffect(() => {
    const timer = window.setInterval(async () => {
      if (!tasks.some((t) => ['running', 'pending'].includes(t.status))) return
      try {
        applyTasks(await apiClient.get<ExportTask[]>('/export-tasks'))
        setStale(false)
      } catch {
        setStale(true)
      }
    }, 2500)
    return () => window.clearInterval(timer)
  }, [tasks, applyTasks])

  const selected = useMemo(() => templates.find((t) => t.id === templateId), [templates, templateId])

  const [manifest, setManifest] = useState<ExportManifest | null>(null)
  const [manifestLoading, setManifestLoading] = useState(false)

  // 构建前预检：按模板默认版本解析 chart/镜像/缺失
  useEffect(() => {
    if (!selected || !currentCluster) {
      setManifest(null)
      return
    }
    let cancelled = false
    setManifestLoading(true)
    apiClient
      .get<ExportManifest>(
        `/_clusters/${encodeURIComponent(currentCluster)}/env-templates/${selected.id}/export-manifest`
      )
      .then((m) => {
        if (!cancelled) setManifest(m)
      })
      .catch(() => {
        if (!cancelled) setManifest(null)
      })
      .finally(() => {
        if (!cancelled) setManifestLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [selected, currentCluster])

  // 只在切换模板时重置步骤，刷新列表不覆盖用户已调整的版本
  useEffect(() => {
    if (selected?.id === lastTemplateId.current) return
    lastTemplateId.current = selected?.id ?? ''
    setSteps(selected ? selected.steps.map((s) => ({ ...s })) : [])
    setBatchVersion('')
  }, [selected])

  const imageTags = (project: string, chart: string) =>
    naturalSortBy(
      repos
        .filter(
          (r) =>
            r.type === 'image' &&
            r.project === project &&
            (r.name === chart || r.name === `${project}/${chart}`)
        )
        .flatMap((r) => r.tags || [])
        .filter((v) => v !== 'latest'),
      (v) => v
    ).reverse()

  // 全部模块的镜像版本并集（一键应用的下拉来源），最新在前
  const allImageTags = useMemo(() => {
    const set = new Set<string>()
    for (const s of steps) {
      if (s.type !== 'helm') continue
      imageTags(s.project, s.chart).forEach((v) => set.add(v))
    }
    return naturalSortBy([...set], (v) => v).reverse()
  }, [steps, repos])

  // 按服务分组（pess / tbos / 其他独立服务）：多组时一键应用按组生效
  const groups = useMemo(() => {
    const m = new Map<string, Set<string>>()
    for (const s of steps) {
      if (s.type !== 'helm') continue
      const set = m.get(s.project) || new Set<string>()
      imageTags(s.project, s.chart).forEach((v) => set.add(v))
      m.set(s.project, set)
    }
    return [...m.entries()].map(([project, set]) => ({
      project,
      tags: naturalSortBy([...set], (v) => v).reverse(),
    }))
  }, [steps, repos])

  const applyGroup = (project: string) => {
    const v = batchByGroup[project] || ''
    let count = 0
    const next = steps.map((s) => {
      if (s.type !== 'helm' || s.project !== project) return s
      count++
      return { ...s, version: v }
    })
    setSteps(next)
    toast.success(v ? `已更新 ${project} 的 ${count} 个模块为 ${v}` : `已恢复 ${project} 的默认版本（${count} 个模块）`)
  }

  const updateVersion = (i: number, v: string) =>
    setSteps((prev) => prev.map((s, idx) => (idx === i ? { ...s, version: v } : s)))

  const updateParam = (i: number, key: string, v: string) =>
    setSteps((prev) =>
      prev.map((s, idx) => (idx === i ? { ...s, params: { ...(s.params || {}), [key]: v } } : s))
    )

  // 中间件 builtin 步骤显示名（类型列）
  const builtinLabel: Record<string, string> = {
    'middleware-mysql': 'MySQL/TiDB',
    'middleware-kafka': 'Kafka',
    'middleware-redis': 'Redis',
    'middleware-elasticsearch': 'Elasticsearch',
    'middleware-tdengine': 'TDengine',
    'middleware': '中间件',
  }

  // 可升级版本的中间件组件 → 镜像仓仓库（与后端 ImageRepos 对应）
  const builtinImage = (builtin: string): { project: string; name: string } | null => {
    switch (builtin) {
      case 'middleware-tdengine':
        return { project: 'middleware', name: 'tdengine' }
      case 'middleware-elasticsearch':
        return { project: 'middleware', name: 'elasticsearch-ik' }
      case 'middleware-redis':
        return { project: 'bitnamilegacy', name: 'redis' }
      default:
        return null
    }
  }

  const renderVersion = (s: TemplateStep, i: number) => {
    if (s.type === 'helm') {
      return (
        <select
          aria-label={`${s.project}/${s.chart} 镜像版本`}
          className="h-8 w-full max-w-56 rounded-md border border-input bg-background px-2 text-xs"
          value={s.version}
          onChange={(e) => updateVersion(i, e.target.value)}
        >
          <option value="">默认（chart 最新版本）</option>
          {imageTags(s.project, s.chart).map((v) => (
            <option key={v} value={v}>
              {v}
            </option>
          ))}
          {reposError && <option disabled>镜像仓不可用</option>}
        </select>
      )
    }
    if (s.builtin === 'base') {
      return (
        <select
          aria-label="目标操作系统"
          className="h-8 w-full max-w-48 rounded-md border border-input bg-background px-2 text-xs"
          value={s.params?.os || ''}
          onChange={(e) => updateParam(i, 'os', e.target.value)}
        >
          <option value="">全部（Ubuntu + Euler）</option>
          <option value="ubuntu">Ubuntu 24.04</option>
          <option value="euler">Euler 24.03</option>
        </select>
      )
    }
    if (s.builtin === 'middleware-mysql') {
      return (
        <select
          aria-label="数据库类型"
          className="h-8 w-full max-w-40 rounded-md border border-input bg-background px-2 text-xs"
          value={s.params?.db || 'tidb'}
          onChange={(e) => updateParam(i, 'db', e.target.value)}
        >
          <option value="tidb">TiDB</option>
          <option value="mysql">MySQL</option>
        </select>
      )
    }
    const bi = s.builtin ? builtinImage(s.builtin) : null
    if (bi) {
      return (
        <select
          aria-label={`${bi.project}/${bi.name} 镜像版本`}
          className="h-8 w-full max-w-56 rounded-md border border-input bg-background px-2 text-xs"
          value={s.params?.version || ''}
          onChange={(e) => updateParam(i, 'version', e.target.value)}
        >
          <option value="">默认</option>
          {imageTags(bi.project, bi.name).map((v) => (
            <option key={v} value={v}>
              {v}
            </option>
          ))}
          {reposError && <option disabled>镜像仓不可用</option>}
        </select>
      )
    }
    return <span className="text-xs text-muted-foreground">—</span>
  }

  const applyBatch = () => {
    let count = 0
    let skipped = 0
    const next = steps.map((s) => {
      if (s.type !== 'helm') return s
      if (!batchVersion) {
        count++
        return { ...s, version: '' }
      }
      if (imageTags(s.project, s.chart).includes(batchVersion)) {
        count++
        return { ...s, version: batchVersion }
      }
      skipped++
      return s
    })
    setSteps(next)
    if (!batchVersion) {
      if (count > 0) toast.success(`已恢复默认版本（${count} 个模块）`)
      return
    }
    if (count > 0) toast.success(`已更新 ${count} 个模块${skipped > 0 ? `，${skipped} 个无此版本已跳过` : ''}`)
    if (count === 0 && skipped > 0) toast.warning(`没有模块包含版本 ${batchVersion}，已全部跳过`)
  }

  const build = async () => {
    if (!selected) return
    const cl = currentCluster
    if (!cl) {
      toast.error('未选择集群')
      return
    }
    setBuilding(true)
    try {
      const r = await apiClient.post<{ taskId: number; dir: string }>(
        `/_clusters/${encodeURIComponent(cl)}/env-templates/${selected.id}/export`,
        { steps }
      )
      toast.success('已开始构建，可关闭页面，产物保留 7 天')
      setExpanded(r.taskId)
      void load(true)
      window.setTimeout(() => {
        document.querySelector(`[data-task-id="${r.taskId}"]`)?.scrollIntoView({ block: 'nearest' })
      }, 300)
    } catch (e) {
      toast.error((e as Error)?.message || '构建失败')
    } finally {
      setBuilding(false)
    }
  }

  const downloadTask = async (t: ExportTask) => {
    try {
      toast.info('开始下载…')
      const resp = await fetch(withSubPath(`/api/v1/export-tasks/${t.id}/download`))
      if (!resp.ok) {
        const text = await resp.text().catch(() => '')
        let msg = text
        try {
          msg = JSON.parse(text).error || text
        } catch {
          /* 非 JSON，保留原文 */
        }
        throw new Error(msg || `下载失败（HTTP ${resp.status}）`)
      }
      const blob = await resp.blob()
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = `${t.templateName}-${t.id}.tar.gz`
      document.body.appendChild(a)
      a.click()
      a.remove()
      URL.revokeObjectURL(url)
      toast.success('已开始下载')
    } catch (e) {
      toast.error((e as Error)?.message || '下载失败')
    }
  }

  const deleteTask = async (t: ExportTask) => {
    try {
      await apiClient.delete(`/export-tasks/${t.id}`)
      toast.success(`已删除 #${t.id} 的产物`)
      void load(true)
    } catch (e) {
      toast.error((e as Error)?.message || '删除失败')
    }
  }

  return (
    <div className="space-y-6 p-6">
      <div className="flex items-center justify-between gap-4">
        <div>
          <h1 className="text-lg font-semibold">离线包构建</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            按模板编排导出离线交付包，包级别由模板自动判断。产物保留 7 天，过期自动清理。
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
          <RefreshCw className="mr-1 size-3.5" />
          刷新
        </Button>
      </div>

      {loadError && (
        <div className="flex items-center justify-between rounded-lg border border-destructive/50 bg-destructive/5 px-4 py-3 text-sm text-destructive">
          <span>加载失败：{loadError}</span>
          <Button variant="outline" size="sm" onClick={() => void load()}>
            重试
          </Button>
        </div>
      )}

      <div className="overflow-hidden rounded-lg border bg-card">
        <div className="flex items-center justify-between border-b px-4 py-3">
          <h2 className="text-sm font-medium">
            选择模板
          </h2>
          <span className="text-xs text-muted-foreground">任务记录在当前集群下</span>
        </div>
        <div className="space-y-3 p-4">
          <div className="flex flex-wrap items-center gap-3">
            <select
              id="tpl-select"
              aria-label="选择模板"
              className="h-9 w-full max-w-sm rounded-md border border-input bg-background px-3 text-sm sm:w-80"
              value={templateId}
              onChange={(e) => setTemplateId(e.target.value ? Number(e.target.value) : '')}
            >
              <option value="">选择模板…</option>
              {templates.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}
                </option>
              ))}
            </select>
            {selected?.description && (
              <span className="text-xs text-muted-foreground">{selected.description}</span>
            )}
          </div>
          {!loading && templates.length === 0 && (
            <p className="text-xs text-muted-foreground">
              还没有模板，先去{' '}
              <Link className="text-primary underline-offset-2 hover:underline" to="/environments?section=templates">
                模板管理
              </Link>{' '}
              创建
            </p>
          )}
        </div>
      </div>

      {selected && (
        <div className="overflow-hidden rounded-lg border bg-card">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b px-4 py-3">
            <h2 className="text-sm font-medium">
              模板步骤：{selected.name}
              <span className="ml-2 rounded bg-muted px-1.5 py-0.5 text-[11px] font-normal text-muted-foreground">
                将产出：{bundleLevel(steps)}
              </span>
            </h2>
            {groups.length > 1 ? (
              <div className="flex flex-wrap items-center gap-2">
                {groups.map((g) => (
                  <div key={g.project} className="flex items-center gap-1.5">
                    <span className="text-xs font-medium text-muted-foreground">{g.project.toUpperCase()}</span>
                    <select
                      aria-label={`${g.project} 一键应用的镜像版本`}
                      className="h-8 w-36 rounded-md border border-input bg-background px-2 text-xs"
                      value={batchByGroup[g.project] || ''}
                      onChange={(e) => setBatchByGroup((prev) => ({ ...prev, [g.project]: e.target.value }))}
                    >
                      <option value="">默认</option>
                      {g.tags.map((v) => (
                        <option key={v} value={v}>
                          {v}
                        </option>
                      ))}
                    </select>
                    <Button variant="outline" size="sm" onClick={() => applyGroup(g.project)}>
                      应用
                    </Button>
                  </div>
                ))}
              </div>
            ) : (
              <div className="flex items-center gap-2">
                <select
                  aria-label="一键应用的镜像版本"
                  className="h-8 w-44 rounded-md border border-input bg-background px-2 text-xs"
                  value={batchVersion}
                  onChange={(e) => setBatchVersion(e.target.value)}
                >
                  <option value="">恢复默认（chart 最新）</option>
                  {allImageTags.map((v) => (
                    <option key={v} value={v}>
                      {v}
                    </option>
                  ))}
                </select>
                <Button variant="outline" size="sm" onClick={applyBatch} title="可选「恢复默认」清空版本">
                  一键应用
                </Button>
              </div>
            )}
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead className="bg-muted/50">
                <tr className="border-b text-left text-xs text-muted-foreground">
                  <th className="px-3 py-2 font-medium">模块</th>
                  <th className="px-3 py-2 font-medium">类型</th>
                  <th className="px-3 py-2 font-medium">命名空间</th>
                  <th className="px-3 py-2 font-medium">镜像版本 / 选项</th>
                </tr>
              </thead>
              <tbody>
                {steps.length === 0 ? (
                  <tr>
                    <td colSpan={4} className="px-3 py-8 text-center text-xs text-muted-foreground">
                      该模板没有步骤
                    </td>
                  </tr>
                ) : (
                  steps.map((s, i) => (
                    <tr key={`${s.name}-${i}`} className="border-b last:border-0">
                      <td className="px-3 py-2">
                        <div
                          className="max-w-64 truncate font-mono text-xs text-foreground"
                          title={s.project ? `${s.project}/${s.chart || s.name}` : s.name}
                        >
                          {s.project ? `${s.project}/${s.chart || s.name}` : s.name}
                        </div>
                      </td>
                      <td className="px-3 py-2 text-xs text-muted-foreground">
                        {s.builtin ? builtinLabel[s.builtin] || s.builtin : s.type}
                      </td>
                      <td className="px-3 py-2 text-xs text-muted-foreground">{s.namespace || '—'}</td>
                      <td className="px-3 py-2">{renderVersion(s, i)}</td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-2 border-t px-4 py-3">
            <div className="flex flex-wrap items-center gap-3 text-xs">
              {manifestLoading ? (
                <span className="text-muted-foreground">依赖预检中…</span>
              ) : manifest ? (
                <>
                  <span className="text-muted-foreground">chart {manifest.charts.length}</span>
                  <span className="text-muted-foreground">镜像 {manifest.images.length}</span>
                  {manifest.missing.length > 0 ? (
                    <span className="text-destructive">缺失 {manifest.missing.length} 项</span>
                  ) : (
                    <span className="text-emerald-600 dark:text-emerald-400">依赖完整</span>
                  )}
                </>
              ) : null}
              {!currentCluster && <span className="text-muted-foreground">当前未选择集群</span>}
              {reposError && <span className="text-amber-600 dark:text-amber-400">镜像仓不可用，版本列表为空</span>}
            </div>
            <Button
              onClick={() => void build()}
              disabled={!currentCluster || building || (manifest ? !manifest.ok : false)}
              title={
                !currentCluster
                  ? '当前未选择集群'
                  : manifest && !manifest.ok
                    ? '依赖不完整，无法构建'
                    : undefined
              }
            >
              <Package className="mr-1 size-3.5" />
              {building ? '提交中…' : '开始构建'}
            </Button>
          </div>
        </div>
      )}

      <div className="overflow-hidden rounded-lg border bg-card">
        <div className="flex items-center justify-between border-b px-4 py-3">
          <h2 className="text-sm font-medium">
            构建任务
          </h2>
          <span
            className={
              stale
                ? 'text-xs text-amber-600 dark:text-amber-400'
                : 'text-xs text-muted-foreground'
            }
          >
            {stale ? '数据同步失败，可能已过期' : `共 ${tasks.length} 个`}
          </span>
        </div>
        {loading ? (
          <div className="px-4 py-10 text-center text-sm text-muted-foreground">加载中…</div>
        ) : tasks.length === 0 ? (
          <div className="flex flex-col items-center gap-2 px-4 py-10 text-center">
            <Package className="size-8 text-muted-foreground/40" />
            <p className="text-sm text-muted-foreground">还没有构建任务，选择模板开始构建</p>
            <Button
              variant="outline"
              size="sm"
              onClick={() => document.getElementById('tpl-select')?.scrollIntoView({ block: 'center' })}
            >
              去选择模板
            </Button>
          </div>
        ) : (
          <ul className="divide-y">
            {tasks.map((t) => {
              const meta = statusMeta[t.status] || unknownStatus
              const open = expanded === t.id
              const logTail = (t.log || '').split('\n').slice(-LOG_TAIL).join('\n')
              return (
                <li key={t.id} data-task-id={t.id}>
                  <div className="flex items-center gap-3 px-4 py-3 hover:bg-muted/40">
                    <button
                      type="button"
                      aria-expanded={open}
                      aria-controls={`task-panel-${t.id}`}
                      className="flex min-w-0 flex-1 items-center gap-3 rounded text-left focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50"
                      onClick={() => setExpanded(open ? null : t.id)}
                    >
                      <span className={`h-2 w-2 shrink-0 rounded-full ${meta.dot}`} />
                      <span className="font-mono text-xs text-muted-foreground">#{t.id}</span>
                      <span className="min-w-0 truncate text-sm font-medium">{t.templateName}</span>
                      <span className={`shrink-0 text-xs ${meta.text}`}>{meta.label}</span>
                      <span className="ml-auto shrink-0 text-xs tabular-nums text-muted-foreground">
                        {new Date(t.createdAt).toLocaleString()}
                      </span>
                      <ChevronDown
                        className={`size-4 shrink-0 text-muted-foreground transition-transform ${open ? 'rotate-180' : ''}`}
                      />
                    </button>
                    {t.status === 'success' && (
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={!t.available}
                        title={!t.available ? '产物已删除或过期清理' : '下载离线包（tar.gz）'}
                        onClick={() => void downloadTask(t)}
                      >
                        <Download className="mr-1 size-3.5" />
                        下载
                      </Button>
                    )}
                    {t.status === 'success' && (
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={!t.available}
                        title={!t.available ? '产物已删除或过期清理' : '删除产物（目录 + tar.gz）'}
                        onClick={() => void deleteTask(t)}
                      >
                        <Trash2 className="mr-1 size-3.5" />
                        删除
                      </Button>
                    )}
                  </div>
                  {open && (
                    <div id={`task-panel-${t.id}`} className="space-y-2 border-t bg-muted/30 px-4 py-3">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex min-w-0 items-center gap-1">
                          <span className="truncate font-mono text-[11px] text-muted-foreground" title={t.dir}>
                            {t.dir}
                          </span>
                          <button
                            type="button"
                            aria-label="复制产物路径"
                            className="shrink-0 rounded p-1 text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring/50"
                            onClick={() => {
                              void navigator.clipboard.writeText(t.dir)
                              toast.success('已复制路径')
                            }}
                          >
                            <Copy className="size-3.5" />
                          </button>
                        </div>
                      </div>
                      {t.status === 'failed' && t.log && (
                        <p className="text-xs text-destructive">
                          失败：{t.log.trim().split('\n').pop()}
                        </p>
                      )}
                      {t.status === 'running' && (
                        <div role="progressbar" aria-valuetext="构建中" className="space-y-1">
                          <div className="h-1 w-full overflow-hidden rounded bg-muted">
                            <div className="h-full w-1/3 animate-pulse rounded bg-primary" />
                          </div>
                          <span className="text-xs text-blue-600 dark:text-blue-400">构建进行中…</span>
                        </div>
                      )}
                      <pre
                        tabIndex={0}
                        role="region"
                        aria-label={`构建日志 #${t.id}`}
                        className="max-h-56 overflow-auto whitespace-pre-wrap break-all rounded-md border bg-background p-3 text-[11px] leading-relaxed"
                      >
                        {logTail || '（等待日志…）'}
                      </pre>
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        )}
      </div>
    </div>
  )
}
