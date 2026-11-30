import { useEffect, useMemo, useRef, useState } from 'react'
import { Layers, Plus, Pencil, RefreshCw, Trash2 } from 'lucide-react'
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

interface TemplateDef {
  id: 'isolated' | 'original'
  name: string
  description: string
  ns: string
  needsName: boolean
}

interface TemplateOverride {
  name?: string
  description?: string
  removed?: boolean
}

const BUILTIN_TEMPLATES: TemplateDef[] = [
  {
    id: 'isolated',
    name: 'PESS 隔离环境',
    description:
      '在 pess-<名称> 命名空间部署 PESS + TBOS + 中间件，并执行 SQL 初始化，全部走中心仓。',
    ns: 'pess-<名称>',
    needsName: true,
  },
  {
    id: 'original',
    name: 'PESS + TBOS 原版独立',
    description:
      '固定 pess / tbos 两个命名空间，各自独立一套中间件，并执行 SQL 初始化，全部走中心仓。',
    ns: 'pess / tbos',
    needsName: false,
  },
]

const OVERRIDE_KEY = 'clusterone.template-overrides'

function loadOverrides(): Record<string, TemplateOverride> {
  try {
    return JSON.parse(localStorage.getItem(OVERRIDE_KEY) || '{}')
  } catch {
    return {}
  }
}

export function EnvironmentPage() {
  usePageTitle('环境模板')
  const { clusters, currentCluster } = useCluster()

  const [envs, setEnvs] = useState<EnvironmentInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [overrides, setOverrides] = useState<Record<string, TemplateOverride>>(
    loadOverrides
  )
  const [deployTemplate, setDeployTemplate] = useState<TemplateDef | null>(null)
  const [targetCluster, setTargetCluster] = useState('')
  const [envName, setEnvName] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [editing, setEditing] = useState<TemplateDef | null>(null)
  const [editName, setEditName] = useState('')
  const [editDesc, setEditDesc] = useState('')
  const [envToDelete, setEnvToDelete] = useState<EnvironmentInfo | null>(null)
  const [deleting, setDeleting] = useState(false)
  const pollRef = useRef<number | null>(null)

  const templates = useMemo(
    () =>
      BUILTIN_TEMPLATES.map((t) => ({
        ...t,
        name: overrides[t.id]?.name || t.name,
        description: overrides[t.id]?.description || t.description,
      })).filter((t) => !overrides[t.id]?.removed),
    [overrides]
  )

  const saveOverrides = (next: Record<string, TemplateOverride>) => {
    setOverrides(next)
    localStorage.setItem(OVERRIDE_KEY, JSON.stringify(next))
  }

  const load = async () => {
    setLoading(true)
    setError('')
    try {
      const data = await apiClient.get<EnvironmentInfo[]>('/environments')
      setEnvs(data || [])
    } catch (e) {
      setError((e as Error)?.message || '加载失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
    return () => {
      if (pollRef.current) {
        window.clearInterval(pollRef.current)
      }
    }
  }, [])

  const openDeploy = (t: TemplateDef) => {
    setDeployTemplate(t)
    setEnvName('')
    setTargetCluster(currentCluster || clusters[0]?.name || '')
  }

  const provision = async () => {
    const t = deployTemplate
    if (!t) return
    if (!targetCluster) {
      toast.error('请选择目标集群')
      return
    }
    if (t.needsName) {
      if (!envName.trim()) {
        toast.error('请填写环境名')
        return
      }
    }
    setSubmitting(true)
    try {
      const path = `/_clusters/${encodeURIComponent(targetCluster)}/environments`
      const r = await apiClient.post<{ taskId: string; status: string }>(path, {
        name: envName.trim(),
        mode: t.id,
      })
      setDeployTemplate(null)
      toast.success(`已提交下发「${t.name}」到 ${targetCluster}`)
      const taskId = r.taskId
      pollRef.current = window.setInterval(async () => {
        try {
          const st = await apiClient.get<ProvisionStatus>(
            `/_clusters/${encodeURIComponent(targetCluster)}/environments/provision/${taskId}`
          )
          if (st.status === 'success') {
            window.clearInterval(pollRef.current as number)
            toast.success(`「${t.name}」下发完成`)
            void load()
          } else if (st.status === 'failed') {
            window.clearInterval(pollRef.current as number)
            toast.error(`「${t.name}」下发失败`)
            void load()
          }
        } catch {
          /* 状态未就绪，继续轮询 */
        }
      }, 5000)
    } catch (e) {
      toast.error((e as Error)?.message || '下发失败')
    } finally {
      setSubmitting(false)
    }
  }

  const doDelete = async () => {
    if (!envToDelete) return
    setDeleting(true)
    try {
      await apiClient.delete(`/environments/${encodeURIComponent(envToDelete.name)}`)
      toast.success(`已删除环境「${envToDelete.name}」`)
      setEnvToDelete(null)
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '删除失败')
    } finally {
      setDeleting(false)
    }
  }

  const removeTemplate = (t: TemplateDef) => {
    if (!window.confirm(`确定删除模板「${t.name}」？（仅从列表移除，可恢复默认）`)) return
    saveOverrides({ ...overrides, [t.id]: { ...overrides[t.id], removed: true } })
    toast.success(`已删除模板「${t.name}」`)
  }

  const restoreTemplates = () => {
    saveOverrides({})
    toast.success('已恢复默认模板')
  }

  const startEdit = (t: TemplateDef) => {
    setEditing(t)
    setEditName(t.name)
    setEditDesc(t.description)
  }

  const saveEdit = () => {
    if (!editing) return
    saveOverrides({
      ...overrides,
      [editing.id]: { ...overrides[editing.id], name: editName, description: editDesc },
    })
    setEditing(null)
    toast.success('模板已更新')
  }

  return (
    <div className="space-y-6 p-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">环境模板</h2>
          <p className="text-sm text-muted-foreground">
            固定模板，一键下发到目标集群；下发后可选择删除已部署环境。
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" size="sm" onClick={restoreTemplates}>
            <RefreshCw className="mr-1 size-3.5" />
            恢复默认模板
          </Button>
        </div>
      </div>

      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        {templates.map((t) => (
          <div key={t.id} className="flex flex-col rounded-lg border bg-card p-4">
            <div className="flex items-start gap-2">
              <Layers className="mt-0.5 size-4 text-muted-foreground" />
              <div className="min-w-0">
                <div className="font-medium">{t.name}</div>
                <div className="font-mono text-xs text-muted-foreground">{t.ns}</div>
              </div>
            </div>
            <p className="mt-2 flex-1 text-sm text-muted-foreground">{t.description}</p>
            <div className="mt-4 flex items-center gap-2">
              <Button size="sm" onClick={() => openDeploy(t)}>
                <Plus className="mr-1 size-3.5" />
                下发
              </Button>
              <Button size="sm" variant="outline" onClick={() => startEdit(t)}>
                <Pencil className="mr-1 size-3.5" />
                编辑
              </Button>
              <Button size="sm" variant="ghost" onClick={() => removeTemplate(t)}>
                <Trash2 className="mr-1 size-3.5" />
                删除
              </Button>
            </div>
          </div>
        ))}
      </div>

      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-semibold">已下发环境</h3>
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
            <RefreshCw className="mr-1 size-3.5" />
            刷新
          </Button>
        </div>
        {error ? (
          <p className="text-sm text-destructive">{error}</p>
        ) : loading ? (
          <p className="py-6 text-center text-sm text-muted-foreground">加载环境…</p>
        ) : envs.length === 0 ? (
          <p className="py-6 text-center text-sm text-muted-foreground">
            当前集群暂无已下发环境
          </p>
        ) : (
          <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
            {envs.map((e) => (
              <div key={e.namespace} className="rounded-lg border bg-card p-4">
                <div className="flex items-center justify-between">
                  <div>
                    <div className="font-medium">{e.name}</div>
                    <div className="font-mono text-xs text-muted-foreground">{e.namespace}</div>
                  </div>
                  <span
                    className={`inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-xs ${
                      e.healthy ? 'bg-green-100 text-green-700' : 'bg-amber-100 text-amber-700'
                    }`}
                  >
                    <span className={`size-1.5 rounded-full ${e.healthy ? 'bg-green-500' : 'bg-amber-500'}`} />
                    {e.healthy ? '健康' : '未就绪'}
                  </span>
                </div>
                <div className="mt-3 text-sm text-muted-foreground">
                  Pod 就绪 {e.ready} / {e.total}
                </div>
                <div className="mt-3">
                  <Button variant="ghost" size="sm" onClick={() => setEnvToDelete(e)}>
                    <Trash2 className="mr-1 size-3.5" />
                    删除环境
                  </Button>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      <Dialog open={!!deployTemplate} onOpenChange={(o) => !o && setDeployTemplate(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>下发「{deployTemplate?.name}」</DialogTitle>
            <DialogDescription>{deployTemplate?.description}</DialogDescription>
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
                  {c.version ? ` (v${c.version})` : ''}
                </option>
              ))}
            </select>
          </div>
          {deployTemplate?.needsName ? (
            <div className="space-y-2">
              <Label htmlFor="env-name">环境名（小写字母 / 数字 / 连字符）</Label>
              <Input
                id="env-name"
                value={envName}
                onChange={(e) => setEnvName(e.target.value)}
                placeholder="例如 demo1"
                autoFocus
              />
            </div>
          ) : (
            <p className="text-sm text-muted-foreground">
              原版形态命名空间固定为 <code className="font-mono">pess</code> /{' '}
              <code className="font-mono">tbos</code>，无需环境名。
            </p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeployTemplate(null)} disabled={submitting}>
              取消
            </Button>
            <Button onClick={() => void provision()} disabled={submitting}>
              {submitting ? '提交中…' : '下发'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>编辑模板</DialogTitle>
            <DialogDescription>修改模板名称与描述（不影响已下发环境）。</DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="tpl-name">名称</Label>
            <Input id="tpl-name" value={editName} onChange={(e) => setEditName(e.target.value)} />
          </div>
          <div className="space-y-2">
            <Label htmlFor="tpl-desc">描述</Label>
            <Input id="tpl-desc" value={editDesc} onChange={(e) => setEditDesc(e.target.value)} />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEditing(null)}>
              取消
            </Button>
            <Button onClick={saveEdit}>保存</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!envToDelete} onOpenChange={(o) => !o && setEnvToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>删除环境</DialogTitle>
            <DialogDescription>
              将删除命名空间 <code className="font-mono">{envToDelete?.namespace}</code>{' '}
              及其全部资源，不可恢复。
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEnvToDelete(null)} disabled={deleting}>
              取消
            </Button>
            <Button variant="destructive" onClick={() => void doDelete()} disabled={deleting}>
              {deleting ? '删除中…' : '确认删除'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
