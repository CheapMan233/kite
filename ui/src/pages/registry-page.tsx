import { useEffect, useState } from 'react'
import { Box, RefreshCw } from 'lucide-react'

import { Button } from '@/components/ui/button'
import { usePageTitle } from '@/hooks/use-page-title'
import { apiClient } from '@/lib/api-client'
import { formatDate } from '@/lib/utils'

type RepoInfo = {
  project: string
  name: string
  fullName: string
  type: 'image' | 'chart' | 'unknown'
  tags: string[]
  pullCount: number
  pushTime: string
  size: number
  description: string
  version: string
  appVersion: string
  ociRef?: string
}

function formatBytes(n: number) {
  if (n == null || !Number.isFinite(n)) {
    return '—'
  }
  if (n < 1024) {
    return `${n} B`
  }
  const units = ['KB', 'MB', 'GB', 'TB']
  let v = n
  let i = -1
  do {
    v /= 1024
    i += 1
  } while (v >= 1024 && i < units.length - 1)
  return `${v.toFixed(1)} ${units[i]}`
}

function ImageCard({ repo }: { repo: RepoInfo }) {
  return (
    <div className="rounded-lg border bg-card p-4 shadow-sm">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="truncate font-mono text-sm font-medium">
            {repo.fullName}
          </div>
          <div className="mt-0.5 text-xs text-muted-foreground">
            {repo.project}
          </div>
        </div>
        <span className="shrink-0 rounded-full bg-emerald-100 px-2 py-0.5 text-xs font-medium text-emerald-700 dark:bg-emerald-900/40 dark:text-emerald-300">
          镜像
        </span>
      </div>
      <div className="mt-3 flex flex-wrap gap-1">
        {(repo.tags || []).length === 0 ? (
          <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs text-muted-foreground">
            无 tag
          </span>
        ) : (
          repo.tags.map((tag) => (
            <span
              key={tag}
              className="rounded bg-muted px-1.5 py-0.5 font-mono text-xs"
            >
              {tag}
            </span>
          ))
        )}
      </div>
      <div className="mt-3 flex items-center justify-between text-xs text-muted-foreground">
        <span>
          拉取 {repo.pullCount || 0} 次 · {formatBytes(repo.size)}
        </span>
        <span>{repo.pushTime ? formatDate(repo.pushTime) : '—'}</span>
      </div>
    </div>
  )
}

export function RegistryPage() {
  usePageTitle('镜像仓库')
  const [repos, setRepos] = useState<RepoInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')

  const load = async () => {
    setLoading(true)
    setError('')
    try {
      const data = await apiClient.get<RepoInfo[]>('/registry/repositories')
      setRepos(data || [])
    } catch (e) {
      setError((e as Error)?.message || '加载失败')
    } finally {
      setLoading(false)
    }
  }

  useEffect(() => {
    void load()
  }, [])

  const images = repos.filter((r) => r.type === 'image')

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">镜像仓库</h2>
          <p className="text-sm text-muted-foreground">
            共 {images.length} 个镜像（Harbor）
          </p>
        </div>
        <Button
          variant="outline"
          size="icon"
          aria-label="刷新"
          disabled={loading}
          onClick={() => void load()}
        >
          <RefreshCw className="size-4" />
        </Button>
      </div>

      {loading ? (
        <div className="py-10 text-center text-muted-foreground">加载中…</div>
      ) : error ? (
        <div className="py-10 text-center text-destructive">{error}</div>
      ) : images.length === 0 ? (
        <div className="flex h-48 flex-col items-center justify-center text-center">
          <div className="mb-3 rounded-full bg-muted/40 p-5">
            <Box className="size-10 text-muted-foreground" />
          </div>
          <p className="text-sm text-muted-foreground">镜像仓库暂无镜像</p>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          {images.map((repo) => (
            <ImageCard key={repo.fullName} repo={repo} />
          ))}
        </div>
      )}
    </div>
  )
}
