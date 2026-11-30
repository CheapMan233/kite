import { useEffect, useMemo, useRef, useState } from 'react'
import { Plus, RefreshCw, Trash2 } from 'lucide-react'
import { toast } from 'sonner'

import { DeleteConfirmationDialog } from '@/components/delete-confirmation-dialog'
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
import { usePageTitle } from '@/hooks/use-page-title'
import { apiClient } from '@/lib/api-client'

type EnvironmentInfo = {
  name: string
  namespace: string
  ready: number
  total: number
  healthy: boolean
}

type ProvisionStatus = {
  status: 'running' | 'success' | 'failed'
  log?: string
}

export function EnvironmentPage() {
  usePageTitle('环境模板')
  const [envs, setEnvs] = useState<EnvironmentInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [provisionOpen, setProvisionOpen] = useState(false)
  const [name, setName] = useState('')
  const [mode, setMode] = useState<'isolated' | 'original'>('isolated')
  const [submitting, setSubmitting] = useState(false)
  const [envToDelete, setEnvToDelete] = useState<EnvironmentInfo | null>(null)
  const [deleting, setDeleting] = useState(false)
  const pollRef = useRef<number | null>(null)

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

  const provision = async () => {
    const n = name.trim()
    if (!n) {
      toast.error('请填写环境名')
      return
    }
    setSubmitting(true)
    try {
      const r = await apiClient.post<{ taskId: string; status: string }>('/environments', { name: n, mode })
      setProvisionOpen(false)
      setName('')
      toast.success(`已提交下发环境「${n}」的任务`)
      const taskId = r.taskId
      pollRef.current = window.setInterval(async () => {
        try {
          const st = await apiClient.get<ProvisionStatus>(`/environments/provision/${taskId}`)
          if (st.status === 'success') {
            window.clearInterval(pollRef.current as number)
            toast.success(`环境「${n}」下发完成`)
            void load()
          } else if (st.status === 'failed') {
            window.clearInterval(pollRef.current as number)
            toast.error(`环境「${n}」下发失败`)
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
    if (!envToDelete) {
      return
    }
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

  const content = useMemo(() => {
    if (error) {
      return <p className="text-sm text-destructive">{error}</p>
    }
    if (!envs.length) {
      return (
        <p className="py-8 text-center text-sm text-muted-foreground">
          当前集群暂无隔离环境，点击「下发环境」一键部署 pess-&lt;名称&gt; 命名空间（PESS + TBOS + 中间件，全部走中心仓）。
        </p>
      )
    }
    return (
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
    )
  }, [envs, error])

  return (
    <div className="space-y-4 p-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">环境模板</h2>
          <p className="text-sm text-muted-foreground">按固定模板下发隔离环境或原版独立服务，统一走中心仓（Harbor）</p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
            <RefreshCw className="mr-1 size-3.5" />
            刷新
          </Button>
          <Button size="sm" onClick={() => setProvisionOpen(true)}>
            <Plus className="mr-1 size-3.5" />
            下发环境
          </Button>
        </div>
      </div>

      {loading ? (
        <p className="py-8 text-center text-sm text-muted-foreground">加载环境…</p>
      ) : (
        content
      )}

      <Dialog open={provisionOpen} onOpenChange={setProvisionOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>下发环境模板</DialogTitle>
            <DialogDescription>
              选择模板形态，按固定模板下发到目标集群。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="env-name">环境名（小写字母 / 数字 / 连字符）</Label>
            <Input
              id="env-name"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="例如 demo1"
              autoFocus
            />
          </div>
          <div className="space-y-2">
            <Label>模板形态</Label>
            <select
              value={mode}
              onChange={(e) => setMode(e.target.value as 'isolated' | 'original')}
              className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
            >
              <option value="isolated">隔离环境（pess-&lt;名称&gt; 一个 ns：PESS + TBOS + 中间件）</option>
              <option value="original">原版独立（PESS、TBOS 各一个 ns，各自独立中间件）</option>
            </select>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setProvisionOpen(false)} disabled={submitting}>
              取消
            </Button>
            <Button onClick={() => void provision()} disabled={submitting || !name.trim()}>
              {submitting ? '提交中…' : '下发'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <DeleteConfirmationDialog
        open={!!envToDelete}
        onOpenChange={(open) => !open && setEnvToDelete(null)}
        resourceName={envToDelete?.name ?? ''}
        resourceType="隔离环境"
        onConfirm={() => void doDelete()}
        isDeleting={deleting}
        additionalNote="此操作不可逆，将删除整个 namespace 及其全部资源与数据。"
      />
    </div>
  )
}
