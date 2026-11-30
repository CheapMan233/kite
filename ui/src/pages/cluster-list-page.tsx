import { ClusterManagement } from '@/components/settings/cluster-management'
import { usePageTitle } from '@/hooks/use-page-title'

export function ClusterListPage() {
  usePageTitle('集群管理')

  return (
    <div className="space-y-4">
      <div>
        <h2 className="text-lg font-semibold">集群管理</h2>
        <p className="text-sm text-muted-foreground">纳管 / 下发 / 切换 / 卸载集群</p>
      </div>
      <ClusterManagement />
    </div>
  )
}
