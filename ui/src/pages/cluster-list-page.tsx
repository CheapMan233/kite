import { useState } from 'react'

import { ClusterSelector } from '@/components/cluster-selector'
import { ClusterManagement } from '@/components/settings/cluster-management'
import { usePageTitle } from '@/hooks/use-page-title'
import { Overview } from '@/pages/overview'

type Tab = 'overview' | 'manage'

export function ClusterListPage() {
  usePageTitle('集群管理')
  const [tab, setTab] = useState<Tab>('overview')

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-3">
          <ClusterSelector />
          <span className="text-sm text-muted-foreground">当前集群资源概览与管理</span>
        </div>
        <div className="flex gap-1 rounded-md border bg-muted/40 p-0.5">
          {(
            [
              ['overview', '概览'],
              ['manage', '集群管理'],
            ] as const
          ).map(([key, label]) => (
            <button
              key={key}
              onClick={() => setTab(key)}
              className={`rounded px-3 py-1 text-sm transition-colors ${
                tab === key
                  ? 'bg-primary text-primary-foreground'
                  : 'text-muted-foreground hover:text-foreground'
              }`}
            >
              {label}
            </button>
          ))}
        </div>
      </div>

      {tab === 'overview' ? <Overview /> : <ClusterManagement />}
    </div>
  )
}
