import { useEffect, useMemo, useState } from 'react'
import { Copy, Layers, Pencil, Plus, RefreshCw, Trash2 } from 'lucide-react'
import { toast } from 'sonner'

import { apiClient } from '@/lib/api-client'
import { usePageTitle } from '@/hooks/use-page-title'
import { useCluster } from '@/hooks/use-cluster'
import { Button } from '@/components/ui/button'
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

interface TemplateStep {
  type: 'helm' | 'script' | 'sql'
  name: string
  project: string
  chart: string
  version: string
  namespace: string
  script: string
}

interface Template {
  id: number
  name: string
  description: string
  steps: TemplateStep[]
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
  ready: number
  total: number
  healthy: boolean
}

interface ProvisionStatus {
  status: string
  log: string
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
  usePageTitle('环境模板')
  const { clusters, currentCluster } = useCluster()

  const [templates, setTemplates] = useState<Template[]>([])
  const [envs, setEnvs] = useState<EnvironmentInfo[]>([])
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
  const [deploySteps, setDeploySteps] = useState<TemplateStep[]>([])
  const [batchNS, setBatchNS] = useState('')
  const [batchVersion, setBatchVersion] = useState('')
  const [deploying, setDeploying] = useState(false)
  const [templateToDelete, setTemplateToDelete] = useState<Template | null>(null)
  const [logTask, setLogTask] = useState<DeployTask | null>(null)

  const chartKey = (project: string, chart: string) => `${project}/${chart}`

  const load = async () => {
    setLoading(true)
    setError('')
    try {
      const [tpls, evs, chs, imgs, tks] = await Promise.all([
        apiClient.get<Template[]>('/env-templates'),
        apiClient.get<EnvironmentInfo[]>('/environments').catch(() => []),
        apiClient
          .get<{ items: RegistryChart[] }>('/charts/registry')
          .catch(() => ({ items: [] })),
        apiClient.get<RepoInfo[]>('/registry/repositories').catch(() => []),
        apiClient.get<DeployTask[]>('/deploy-tasks').catch(() => []),
      ])
      setTemplates(tpls || [])
      setEnvs(evs || [])
      setCharts(chs.items || [])
      setImages(imgs || [])
      setTasks(tks || [])
    } catch (e) {
      setError((e as Error)?.message || '加载失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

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
    setTargetCluster(currentCluster || clusters[0]?.name || '')
    setDeploySteps(
      t.steps.map((s) => ({
        ...s,
        namespace: s.namespace || s.project || '',
      }))
    )
  }

  const provision = async () => {
    if (!deployTemplate) return
    if (!targetCluster) {
      toast.error('请选择目标集群')
      return
    }
    setDeploying(true)
    try {
      const r = await apiClient.post<{ taskId: string }>(
        `/_clusters/${encodeURIComponent(targetCluster)}/env-templates/${deployTemplate.id}/provision`,
        { steps: deploySteps }
      )
      toast.success('已提交下发任务')
      const taskId = r.taskId
      const timer = window.setInterval(async () => {
        try {
          const st = await apiClient.get<ProvisionStatus>(
            `/deploy-tasks/${taskId}`
          )
          if (st.status === 'success' || st.status === 'failed') {
            window.clearInterval(timer)
            if (st.status === 'success') toast.success('模板下发完成')
            else toast.error('模板下发失败')
            void load()
          }
        } catch {
          /* 继续轮询 */
        }
      }, 5000)
    } catch (e) {
      toast.error((e as Error)?.message || '下发失败')
    } finally {
      setDeploying(false)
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

  const allImageTags = () => {
    const set = new Set<string>()
    deploySteps.forEach((s) => {
      if (s.type === 'helm') imageTags(s.project, s.chart).forEach((t) => set.add(t))
    })
    return Array.from(set)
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
          <h2 className="text-lg font-semibold">环境模板</h2>
          <p className="text-sm text-muted-foreground">
            模板 = 有序步骤（Helm 部署 / 脚本 / SQL），可编辑、可创建、一键下发到任意集群。
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" size="sm" onClick={() => void load()}>
            <RefreshCw className="mr-1 size-3.5" />
            刷新
          </Button>
          <Button size="sm" onClick={openCreate}>
            <Plus className="mr-1 size-3.5" />
            新建模板
          </Button>
        </div>
      </div>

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
                <Layers className="mt-0.5 size-4 text-muted-foreground" />
                <div className="min-w-0">
                  <div className="font-medium">{t.name}</div>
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
                <Button size="sm" variant="outline" onClick={() => openEdit(t)}>
                  <Pencil className="mr-1 size-3.5" />
                  编辑
                </Button>
                <Button size="sm" variant="outline" onClick={() => void duplicateTemplate(t)}>
                  <Copy className="mr-1 size-3.5" />
                  复制
                </Button>
                <Button size="sm" variant="ghost" onClick={() => setTemplateToDelete(t)}>
                  <Trash2 className="mr-1 size-3.5" />
                  删除
                </Button>
              </div>
            </div>
          ))}
        </div>
      )}

      <div className="space-y-3">
        <h3 className="text-sm font-semibold">已下发环境（当前集群）</h3>
        {envs.length === 0 ? (
          <p className="py-4 text-center text-sm text-muted-foreground">暂无</p>
        ) : (
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            {envs.map((e) => (
              <div key={e.namespace} className="rounded-lg border bg-card p-3 text-sm">
                <div className="font-medium">{e.name}</div>
                <div className="font-mono text-xs text-muted-foreground">{e.namespace}</div>
                <div className="mt-1 text-xs">
                  {e.healthy ? '健康' : '未就绪'} · {e.ready}/{e.total}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="space-y-3">
        <h3 className="text-sm font-semibold">下发工单</h3>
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

      <Dialog open={!!logTask} onOpenChange={(o) => !o && setLogTask(null)}>
        <DialogContent className="max-w-3xl">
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
        <DialogContent className="max-h-[80vh] max-w-3xl overflow-y-auto">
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
            <div className="flex items-center justify-between">
              <Label>步骤</Label>
              <div className="flex gap-1">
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
            {steps.map((s, i) => (
              <div key={i} className="space-y-2 rounded-md border p-3">
                <div className="flex items-center justify-between">
                  <span className="text-xs font-medium">第 {i + 1} 步 · {s.type}</span>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setSteps(steps.filter((_, idx) => idx !== i))}
                  >
                    <Trash2 className="size-3.5" />
                  </Button>
                </div>

                {s.type === 'helm' ? (
                  <div className="space-y-2">
                    <div className="grid grid-cols-2 gap-2">
                      <div className="space-y-1">
                        <span className="text-xs text-muted-foreground">模块</span>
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
                      <div className="space-y-1">
                        <span className="text-xs text-muted-foreground">镜像版本</span>
                        <select
                          value={s.version}
                          onChange={(e) => updateStep(i, { version: e.target.value })}
                          className="h-9 w-full rounded-md border border-input bg-background px-2 text-sm"
                        >
                          <option value="">最新（latest）</option>
                          {imageTags(s.project, s.chart).map((v) => (
                            <option key={v} value={v}>
                              {v}
                            </option>
                          ))}
                        </select>
                      </div>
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
                    <span className="text-xs text-muted-foreground">
                      {s.type === 'sql' ? 'SQL 语句' : 'Shell 脚本'}
                    </span>
                    <textarea
                      className="h-24 w-full rounded-md border border-input bg-background p-2 font-mono text-xs"
                      placeholder={s.type === 'sql' ? 'SQL 语句' : 'Shell 脚本'}
                      value={s.script}
                      onChange={(e) => updateStep(i, { script: e.target.value })}
                    />
                  </div>
                )}
              </div>
            ))}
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
        <DialogContent className="max-h-[80vh] max-w-3xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>下发「{deployTemplate?.name}」</DialogTitle>
            <DialogDescription>
              选目标集群，确认每个模块的命名空间和镜像版本，提交后生成工单。
            </DialogDescription>
          </DialogHeader>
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
                onChange={(e) => {
                  const v = e.target.value
                  setBatchVersion(v)
                  if (v) {
                    setDeploySteps((prev) =>
                      prev.map((s) => (s.type === 'helm' ? { ...s, version: v } : s))
                    )
                  }
                }}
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
                  <th className="px-2 py-1.5 text-left">命名空间</th>
                  <th className="px-2 py-1.5 text-left">镜像版本</th>
                </tr>
              </thead>
              <tbody>
                {deploySteps.map((s, i) => (
                  <tr key={i} className="border-t">
                    <td className="px-2 py-1.5 font-mono text-xs">
                      {s.type === 'helm'
                        ? chartKey(s.project, s.chart)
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

          <DialogFooter>
            <Button variant="outline" onClick={() => setDeployTemplate(null)} disabled={deploying}>
              取消
            </Button>
            <Button onClick={() => void provision()} disabled={deploying}>
              {deploying ? '提交中…' : '提交工单'}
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
