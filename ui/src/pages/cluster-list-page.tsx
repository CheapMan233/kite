import { CheckCircle2, Server } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { usePageTitle } from '@/hooks/use-page-title'
import { useCluster } from '@/hooks/use-cluster'

export function ClusterListPage() {
  usePageTitle('集群管理')
  const { clusters, currentCluster, setCurrentCluster } = useCluster()

  return (
    <div className="space-y-4">
      <div>
        <h2 className="text-lg font-semibold">集群管理</h2>
        <p className="text-sm text-muted-foreground">选择集群后，可查看与管理该集群的命名空间、工作负载、服务等资源。</p>
      </div>

      {clusters.length === 0 ? (
        <p className="py-8 text-center text-sm text-muted-foreground">暂无纳管集群</p>
      ) : (
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
          {clusters.map((c) => {
            const active = c.name === currentCluster
            return (
              <div
                key={c.name}
                className={`rounded-lg border p-4 ${active ? 'border-primary bg-accent/40' : 'bg-card'}`}
              >
                <div className="flex items-center justify-between">
                  <div className="flex items-center gap-2">
                    <Server className="h-4 w-4 text-muted-foreground" />
                    <span className="font-medium">{c.name}</span>
                  </div>
                  {active ? <CheckCircle2 className="h-5 w-5 text-primary" /> : null}
                </div>
                <div className="mt-1 text-xs text-muted-foreground">
                  {c.version ? `Kubernetes v${c.version}` : '版本未知'}
                  {c.error ? ` · ${c.error}` : ''}
                </div>
                <Button
                  size="sm"
                  variant={active ? 'outline' : 'default'}
                  className="mt-3 w-full"
                  onClick={() => setCurrentCluster(c.name)}
                  disabled={active}
                >
                  {active ? '当前集群' : '切换到此集群'}
                </Button>
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}
