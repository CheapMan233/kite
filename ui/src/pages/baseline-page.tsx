import { useEffect, useState } from 'react'
import { Download, Layers, RefreshCw } from 'lucide-react'
import { toast } from 'sonner'

import { Button } from '@/components/ui/button'
import { apiClient } from '@/lib/api-client'

interface BaselineInfo {
  kind: string
  version: string
  note?: string
  components?: string[] | null
  images?: string[] | null
  charts?: Record<string, string> | null
  createdAt?: string
  current: boolean
}

export function BaselinePage() {
  const [items, setItems] = useState<BaselineInfo[]>([])
  const [loading, setLoading] = useState(false)

  const load = async () => {
    setLoading(true)
    try {
      setItems(await apiClient.get<BaselineInfo[]>('/admin/baselines'))
    } catch (e) {
      toast.error((e as Error)?.message || '加载基线失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

  const setCurrent = async (kind: string, version: string) => {
    try {
      await apiClient.post(`/admin/baselines/${encodeURIComponent(kind)}/current`, { version })
      toast.success(`已切换 ${kind} 到 ${version}`)
      void load()
    } catch (e) {
      toast.error((e as Error)?.message || '切换失败')
    }
  }

  const download = (kind: string, version: string) => {
    // 两级 kind（如 middleware/mysql）在路径里是两段，改用查询参数下载
    window.open(
      `/api/v1/admin/baselines/download?kind=${encodeURIComponent(kind)}&version=${encodeURIComponent(version)}`,
      '_blank'
    )
  }

  const groups = items.reduce<Record<string, BaselineInfo[]>>((acc, b) => {
    ;(acc[b.kind] ||= []).push(b)
    return acc
  }, {})

  return (
    <div className="space-y-6 p-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">基线管理</h2>
          <p className="text-sm text-muted-foreground">
            基线只增不改；「设为当前」即回退/前进到该版本，导出时会记录当前基线版本。
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading}>
          <RefreshCw className="mr-1 size-3.5" />
          刷新
        </Button>
      </div>

      {loading && items.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">加载基线…</p>
      ) : items.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">还没有基线</p>
      ) : (
        <div className="space-y-4">
          {Object.entries(groups).map(([kind, list]) => (
            <div key={kind} className="rounded-lg border bg-card p-4">
              <div className="flex items-center gap-2 font-medium">
                <Layers className="size-4 text-muted-foreground" />
                {kind}
              </div>
              <div className="mt-3 space-y-2">
                {list.map((b) => (
                  <div
                    key={b.version}
                    className="flex flex-wrap items-center gap-3 rounded border px-3 py-2"
                  >
                    <span className="font-mono text-sm">{b.version}</span>
                    {b.current ? (
                      <span className="rounded bg-green-100 px-1.5 py-0.5 text-[11px] text-green-700">
                        当前
                      </span>
                    ) : (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-6 px-1.5 text-[11px]"
                        onClick={() => void setCurrent(b.kind, b.version)}
                      >
                        设为当前
                      </Button>
                    )}
                    {b.note ? (
                      <span className="text-xs text-muted-foreground">{b.note}</span>
                    ) : null}
                    {b.components && b.components.length > 0 ? (
                      <span className="text-xs text-muted-foreground">
                        组件：{b.components.join(', ')}
                      </span>
                    ) : null}
                    {b.charts && Object.keys(b.charts).length > 0 ? (
                      <span className="text-xs text-muted-foreground">
                        chart：
                        {Object.entries(b.charts)
                          .map(([k, v]) => `${k}:${v}`)
                          .join(', ')}
                      </span>
                    ) : null}
                    {b.createdAt ? (
                      <span className="text-xs text-muted-foreground">
                        {new Date(b.createdAt).toLocaleString()}
                      </span>
                    ) : null}
                    <Button
                      size="sm"
                      variant="outline"
                      className="ml-auto h-7"
                      onClick={() => download(b.kind, b.version)}
                    >
                      <Download className="mr-1 size-3.5" />
                      下载基线包
                    </Button>
                  </div>
                ))}
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
