import { useCallback, useEffect, useMemo, useState } from 'react'
import { Package, RefreshCw } from 'lucide-react'
import { toast } from 'sonner'

import { apiClient } from '@/lib/api-client'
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

interface ExportTask {
  id: number
  templateId: number
  templateName: string
  cluster: string
  status: string
  dir: string
  log: string
  createdAt: string
}

export function OfflineBundlePage() {
  usePageTitle('离线包构建')
  const { currentCluster } = useCluster()
  const [templates, setTemplates] = useState<Template[]>([])
  const [repos, setRepos] = useState<RepoInfo[]>([])
  const [tasks, setTasks] = useState<ExportTask[]>([])
  const [templateId, setTemplateId] = useState<number | ''>('')
  const [batchVersion, setBatchVersion] = useState('')
  const [steps, setSteps] = useState<TemplateStep[]>([])
  const [building, setBuilding] = useState(false)
  const [expanded, setExpanded] = useState<number | null>(null)

  const load = useCallback(async () => {
    try {
      const [ts, rs, es] = await Promise.all([
        apiClient.get<Template[]>('/env-templates'),
        apiClient.get<RepoInfo[]>('/registry/repositories').catch(() => []),
        apiClient.get<ExportTask[]>('/export-tasks').catch(() => []),
      ])
      setTemplates(ts)
      setRepos(rs)
      setTasks(es)
    } catch (e) {
      toast.error((e as Error)?.message || '加载失败')
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  // 有运行中任务时轮询（导出在服务端异步执行，关掉页面也会继续）
  useEffect(() => {
    const timer = window.setInterval(async () => {
      if (!tasks.some((t) => t.status === 'running')) return
      try {
        setTasks(await apiClient.get<ExportTask[]>('/export-tasks'))
      } catch {
        /* ignore */
      }
    }, 2500)
    return () => window.clearInterval(timer)
  }, [tasks])

  const selected = useMemo(() => templates.find((t) => t.id === templateId), [templates, templateId])

  useEffect(() => {
    setSteps(selected ? selected.steps.map((s) => ({ ...s })) : [])
  }, [selected])

  const imageTags = (project: string, chart: string) =>
    repos
      .filter((r) => r.project === project && (r.name === chart || r.name === `${project}/${chart}`))
      .flatMap((r) => r.tags || [])
      .filter((v) => v !== 'latest')

  const updateVersion = (i: number, v: string) =>
    setSteps((prev) => prev.map((s, idx) => (idx === i ? { ...s, version: v } : s)))

  // 全部模块的镜像版本并集（一键应用的下拉来源）
  const allImageTags = useMemo(() => {
    const set = new Set<string>()
    for (const s of steps) {
      if (s.type !== 'helm') continue
      repos
        .filter((r) => r.project === s.project && (r.name === s.chart || r.name === `${s.project}/${s.chart}`))
        .flatMap((r) => r.tags || [])
        .forEach((v) => {
          if (v !== 'latest') set.add(v)
        })
    }
    return [...set].sort()
  }, [steps, repos])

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
      toast.success('已开始构建离线包')
      setExpanded(r.taskId)
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '构建失败')
    } finally {
      setBuilding(false)
    }
  }

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-xl font-semibold">离线包构建</h1>
          <p className="text-sm text-muted-foreground">
            按模板编排导出离线交付包（有底座步骤为整包/底座包，否则为单包）；产物保留 7 天，过期自动清理
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()}>
          <RefreshCw className="mr-1 h-4 w-4" />
          刷新
        </Button>
      </div>

      <div className="rounded-lg border p-4">
        <div className="flex flex-wrap items-end gap-3">
          <label className="flex flex-col gap-1 text-xs">
            模板
            <select
              className="h-9 min-w-56 rounded-md border border-input bg-background px-2 text-sm"
              value={templateId}
              onChange={(e) => setTemplateId(e.target.value ? Number(e.target.value) : '')}
            >
              <option value="">选择模板…</option>
              {templates.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}
                  {t.description ? `（${t.description}）` : ''}
                </option>
              ))}
            </select>
          </label>
          <Button onClick={() => void build()} disabled={!selected || building}>
            <Package className="mr-1 h-4 w-4" />
            {building ? '提交中…' : '开始构建'}
          </Button>
        </div>
      </div>

      {selected && (
        <div className="rounded-lg border">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b px-4 py-2">
            <span className="text-sm font-medium">模板步骤：{selected.name}</span>
            <div className="flex items-center gap-2">
              <select
                className="h-8 w-44 rounded-md border border-input bg-background px-2 text-xs"
                value={batchVersion}
                onChange={(e) => setBatchVersion(e.target.value)}
              >
                <option value="">选择版本…</option>
                {allImageTags.map((v) => (
                  <option key={v} value={v}>
                    {v}
                  </option>
                ))}
              </select>
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  if (!batchVersion) return
                  setSteps((prev) => prev.map((s) => (s.type === 'helm' ? { ...s, version: batchVersion } : s)))
                  toast.success('已应用到全部模块')
                }}
              >
                一键应用
              </Button>
            </div>
          </div>
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b text-left text-xs text-muted-foreground">
                <th className="px-4 py-2">模块</th>
                <th className="px-4 py-2">类型</th>
                <th className="px-4 py-2">命名空间</th>
                <th className="px-4 py-2">镜像版本</th>
              </tr>
            </thead>
            <tbody>
              {steps.map((s, i) => (
                <tr key={`${s.name}-${i}`} className="border-b last:border-0">
                  <td className="px-4 py-2 font-mono text-xs">
                    {s.project ? `${s.project}/${s.chart || s.name}` : s.name}
                  </td>
                  <td className="px-4 py-2 text-xs">{s.type}</td>
                  <td className="px-4 py-2 text-xs">{s.namespace || '—'}</td>
                  <td className="px-4 py-2">
                    {s.type === 'helm' ? (
                      <select
                        className="h-8 w-full min-w-40 rounded-md border border-input bg-background px-2 text-xs"
                        value={s.version}
                        onChange={(e) => updateVersion(i, e.target.value)}
                      >
                        <option value="">默认（chart 最新版本）</option>
                        {imageTags(s.project, s.chart).map((v) => (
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
      )}

      <div className="rounded-lg border">
        <div className="border-b px-4 py-2 text-sm font-medium">构建任务</div>
        {tasks.length === 0 ? (
          <div className="px-4 py-6 text-sm text-muted-foreground">还没有构建任务</div>
        ) : (
          <div className="divide-y">
            {tasks.map((t) => (
              <div key={t.id}>
                <button
                  type="button"
                  className="flex w-full items-center justify-between px-4 py-2 text-left text-sm hover:bg-muted/40"
                  onClick={() => setExpanded(expanded === t.id ? null : t.id)}
                >
                  <span className="flex items-center gap-2">
                    <span
                      className={`inline-block h-2 w-2 rounded-full ${
                        t.status === 'success'
                          ? 'bg-green-500'
                          : t.status === 'failed'
                            ? 'bg-red-500'
                            : 'animate-pulse bg-blue-500'
                      }`}
                    />
                    <span className="font-mono text-xs">#{t.id}</span>
                    <span>{t.templateName}</span>
                  </span>
                  <span className="flex items-center gap-3 text-xs text-muted-foreground">
                    <span>{t.status === 'success' ? '完成' : t.status === 'failed' ? '失败' : '进行中'}</span>
                    <span>{new Date(t.createdAt).toLocaleString()}</span>
                  </span>
                </button>
                {expanded === t.id && (
                  <div className="space-y-1 border-t bg-muted/20 px-4 py-2">
                    <div className="flex items-center justify-between">
                      <span className="font-mono text-xs text-muted-foreground">{t.dir}</span>
                      {t.status === 'success' && (
                        <a
                          className="text-xs font-medium underline"
                          href={`/api/v1/export-tasks/${t.id}/download`}
                        >
                          下载离线包
                        </a>
                      )}
                    </div>
                    {t.status === 'running' && (
                      <div className="h-1 w-full overflow-hidden rounded bg-muted">
                        <div className="h-full w-1/3 animate-pulse rounded bg-primary" />
                      </div>
                    )}
                    <pre className="max-h-40 overflow-auto rounded bg-background p-2 text-[11px] leading-relaxed">
                      {t.log || '（等待日志…）'}
                    </pre>
                  </div>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  )
}
