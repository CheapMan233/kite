import { useEffect, useMemo, useRef, useState } from 'react'
import { ArrowDown, ArrowUp, ArrowUpDown, Box, RefreshCw, Search, Trash2, Upload, X } from 'lucide-react'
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
import { deleteRegistryRepository, deleteRegistryTag, importRegistryImage } from '@/lib/api'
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

type SortKey = 'fullName' | 'project' | 'pullCount' | 'size' | 'pushTime'
type SortDir = 'asc' | 'desc'
type Category = 'all' | 'k8s' | 'longhorn' | 'pess' | 'tbos' | 'middleware'

function imageCategory(project: string): Exclude<Category, 'all'> {
  if (project === 'longhornio') {
    return 'longhorn'
  }
  if (project === 'kubesphereio' || project === 'metrics-server') {
    return 'k8s'
  }
  if (project === 'pess') {
    return 'pess'
  }
  if (project === 'tbos') {
    return 'tbos'
  }
  return 'middleware'
}

export function RegistryPage() {
  usePageTitle('镜像仓库')
  const [repos, setRepos] = useState<RepoInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const [search, setSearch] = useState('')
  const [category, setCategory] = useState<Category>('all')
  const [sortKey, setSortKey] = useState<SortKey>('fullName')
  const [sortDir, setSortDir] = useState<SortDir>('asc')
  const [repoToDelete, setRepoToDelete] = useState<RepoInfo | null>(null)
  const [deleting, setDeleting] = useState(false)
  const [uploadOpen, setUploadOpen] = useState(false)
  const [uploadProject, setUploadProject] = useState('')
  const [uploadRepo, setUploadRepo] = useState('')
  const [tagToDelete, setTagToDelete] = useState<{
    project: string
    repo: string
    tag: string
  } | null>(null)
  const [deletingTag, setDeletingTag] = useState(false)
  const [uploading, setUploading] = useState(false)
  const fileRef = useRef<HTMLInputElement>(null)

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

  const images = useMemo(() => repos.filter((r) => r.type === 'image'), [repos])

  // 可上传的目标项目：Harbor 项目只有一级，从已有仓库里去重
  const uploadProjects = useMemo(
    () =>
      Array.from(new Set(repos.map((r) => r.project).filter(Boolean))).sort((a, b) =>
        a.localeCompare(b)
      ),
    [repos]
  )

  const filtered = useMemo(() => {
    const byCat =
      category === 'all'
        ? images
        : images.filter((r) => imageCategory(r.project) === category)
    const q = search.trim().toLowerCase()
    if (!q) {
      return byCat
    }
    return byCat.filter((r) =>
      [r.fullName, r.project, ...(r.tags || [])].some((v) =>
        v?.toLowerCase().includes(q)
      )
    )
  }, [images, search, category])

  const sorted = useMemo(() => {
    const list = [...filtered]
    list.sort((a, b) => {
      let cmp = 0
      switch (sortKey) {
        case 'fullName':
          cmp = a.fullName.localeCompare(b.fullName)
          break
        case 'project':
          cmp = a.project.localeCompare(b.project)
          break
        case 'pullCount':
          cmp = (a.pullCount || 0) - (b.pullCount || 0)
          break
        case 'size':
          cmp = (a.size || 0) - (b.size || 0)
          break
        case 'pushTime':
          cmp = (a.pushTime || '').localeCompare(b.pushTime || '')
          break
      }
      return sortDir === 'asc' ? cmp : -cmp
    })
    return list
  }, [filtered, sortKey, sortDir])

  const toggleSort = (key: SortKey) => {
    if (sortKey === key) {
      setSortDir((d) => (d === 'asc' ? 'desc' : 'asc'))
    } else {
      setSortKey(key)
      setSortDir('asc')
    }
  }

  const handleDelete = async () => {
    if (!repoToDelete) {
      return
    }
    setDeleting(true)
    try {
      await deleteRegistryRepository(repoToDelete.project, repoToDelete.name)
      toast.success('已删除')
      setRepoToDelete(null)
      await load()
    } catch (e) {
      toast.error((e as Error)?.message || '删除失败')
    } finally {
      setDeleting(false)
    }
  }

  const handleDeleteTag = async () => {
    if (!tagToDelete) {
      return
    }
    setDeletingTag(true)
    try {
      await deleteRegistryTag(tagToDelete.project, tagToDelete.repo, tagToDelete.tag)
      toast.success(`已删除版本 ${tagToDelete.tag}`)
      setTagToDelete(null)
      await load()
    } catch (e) {
      toast.error((e as Error)?.message || '删除版本失败')
    } finally {
      setDeletingTag(false)
    }
  }

  const handleUpload = async () => {
    const file = fileRef.current?.files?.[0]
    if (!uploadProject.trim() || !file) {
      toast.error('请选择 project 和镜像包')
      return
    }
    setUploading(true)
    try {
      const r = await importRegistryImage(uploadProject.trim(), file, uploadRepo)
      const list = r.images?.length ? r.images : r.image ? [r.image] : []
      toast.success(
        list.length > 1 ? `已导入 ${list.length} 个镜像` : `已导入 ${list[0] ?? '镜像'}`
      )
      setUploadOpen(false)
      setUploadProject('')
      setUploadRepo('')
      await load()
    } catch (e) {
      toast.error((e as Error)?.message || '导入失败')
    } finally {
      setUploading(false)
    }
  }

  const SortIcon = ({ column }: { column: SortKey }) => {
    if (sortKey !== column) {
      return <ArrowUpDown className="size-3.5 text-muted-foreground/60" />
    }
    return sortDir === 'asc' ? (
      <ArrowUp className="size-3.5" />
    ) : (
      <ArrowDown className="size-3.5" />
    )
  }

  const Th = ({
    column,
    children,
    className = '',
  }: {
    column: SortKey
    children: React.ReactNode
    className?: string
  }) => (
    <th
      className={`cursor-pointer select-none px-3 py-2 text-left text-xs font-medium text-muted-foreground ${className}`}
      onClick={() => toggleSort(column)}
    >
      <span className="inline-flex items-center gap-1">
        {children}
        <SortIcon column={column} />
      </span>
    </th>
  )

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-lg font-semibold">镜像仓库</h2>
          <p className="text-sm text-muted-foreground">
            共 {images.length} 个镜像（Harbor）
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button onClick={() => setUploadOpen(true)}>
            <Upload className="size-4" />
            上传镜像
          </Button>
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
      </div>

      <div className="flex flex-wrap items-center gap-2">
        {(
          [
            { value: 'all', label: '全部' },
            { value: 'k8s', label: 'K8s' },
            { value: 'longhorn', label: 'Longhorn' },
            { value: 'pess', label: 'pess' },
            { value: 'tbos', label: 'tbos' },
            { value: 'middleware', label: '中间件' },
          ] as { value: Category; label: string }[]
        ).map((c) => (
          <Button
            key={c.value}
            variant={category === c.value ? 'default' : 'outline'}
            size="sm"
            onClick={() => setCategory(c.value)}
          >
            {c.label}
          </Button>
        ))}
      </div>

      <div className="relative w-full sm:w-[320px]">
        <Search className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
        <Input
          placeholder="搜索镜像名 / project / tag"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          className="w-full pl-9"
        />
      </div>

      {loading ? (
        <div className="py-10 text-center text-muted-foreground">加载中…</div>
      ) : error ? (
        <div className="py-10 text-center text-destructive">{error}</div>
      ) : sorted.length === 0 ? (
        <div className="flex h-48 flex-col items-center justify-center text-center">
          <div className="mb-3 rounded-full bg-muted/40 p-5">
            <Box className="size-10 text-muted-foreground" />
          </div>
          <p className="text-sm text-muted-foreground">镜像仓库暂无镜像</p>
        </div>
      ) : (
        <div className="overflow-x-auto rounded-lg border">
          <table className="w-full border-collapse text-sm">
            <thead className="bg-muted/50">
              <tr>
                <Th column="fullName">镜像</Th>
                <Th column="project">项目</Th>
                <th className="px-3 py-2 text-left text-xs font-medium text-muted-foreground">
                  Tag
                </th>
                <Th column="pullCount" className="text-right">
                  拉取次数
                </Th>
                <Th column="size" className="text-right">
                  大小
                </Th>
                <Th column="pushTime">推送时间</Th>
                <th className="w-10 px-2 py-2" />
              </tr>
            </thead>
            <tbody>
              {sorted.map((repo) => (
                <tr key={repo.fullName} className="border-t hover:bg-muted/30">
                  <td className="px-3 py-2 font-mono text-sm">{repo.fullName}</td>
                  <td className="px-3 py-2 text-muted-foreground">
                    {repo.project}
                  </td>
                  <td className="px-3 py-2">
                    <div className="flex flex-wrap gap-1">
                      {(repo.tags || []).length === 0 ? (
                        <span className="text-xs text-muted-foreground">
                          无 tag
                        </span>
                      ) : (
                        repo.tags.map((tag) => (
                          <span
                            key={tag}
                            className="group inline-flex items-center gap-0.5 rounded bg-muted px-1.5 py-0.5 font-mono text-xs"
                          >
                            {tag}
                            <button
                              type="button"
                              title={`删除版本 ${tag}`}
                              className="ml-0.5 opacity-40 transition-opacity hover:text-destructive hover:opacity-100"
                              onClick={() =>
                                setTagToDelete({
                                  project: repo.project,
                                  repo: repo.name,
                                  tag,
                                })
                              }
                            >
                              <X className="size-3" />
                            </button>
                          </span>
                        ))
                      )}
                    </div>
                  </td>
                  <td className="px-3 py-2 text-right tabular-nums">
                    {repo.pullCount || 0}
                  </td>
                  <td className="px-3 py-2 text-right tabular-nums">
                    {formatBytes(repo.size)}
                  </td>
                  <td className="px-3 py-2 text-muted-foreground">
                    {repo.pushTime ? formatDate(repo.pushTime) : '—'}
                  </td>
                  <td className="px-2 py-2">
                    <Button
                      variant="ghost"
                      size="icon"
                      aria-label="删除镜像"
                      onClick={() => setRepoToDelete(repo)}
                    >
                      <Trash2 className="size-4 text-muted-foreground" />
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <DeleteConfirmationDialog
        open={Boolean(repoToDelete)}
        onOpenChange={(open) => {
          if (!open) {
            setRepoToDelete(null)
          }
        }}
        resourceName={repoToDelete?.fullName || ''}
        resourceType="镜像"
        onConfirm={() => void handleDelete()}
        isDeleting={deleting}
        additionalNote="删除后将从 Harbor 移除该镜像仓库及所有 tag（只想删某个版本请直接点该 tag 旁的 ×）。"
      />

      <DeleteConfirmationDialog
        open={Boolean(tagToDelete)}
        onOpenChange={(open) => {
          if (!open) {
            setTagToDelete(null)
          }
        }}
        resourceName={
          tagToDelete ? `${tagToDelete.repo}:${tagToDelete.tag}` : ''
        }
        resourceType="镜像版本"
        onConfirm={() => void handleDeleteTag()}
        isDeleting={deletingTag}
        additionalNote="只删除这一个版本，同仓库其它 tag 不受影响。"
      />

      <Dialog open={uploadOpen} onOpenChange={setUploadOpen}>
        <DialogContent className="sm:max-w-[460px]">
          <DialogHeader>
            <DialogTitle>上传镜像</DialogTitle>
            <DialogDescription>
              支持 docker save 导出的 .tar，也支持含 images/*.tar 的发布补丁包 .tar.gz。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label htmlFor="upload-project">Project（项目）*</Label>
              <select
                id="upload-project"
                className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
                value={uploadProject}
                onChange={(e) => setUploadProject(e.target.value)}
              >
                <option value="">选择项目</option>
                {uploadProjects.map((p) => (
                  <option key={p} value={p}>
                    {p}
                  </option>
                ))}
              </select>
            </div>
            <div className="space-y-2">
              <Label htmlFor="upload-repo">目标仓库名（可选）</Label>
              <Input
                id="upload-repo"
                value={uploadRepo}
                onChange={(e) => setUploadRepo(e.target.value)}
                placeholder="留空则用镜像自带名称；如把 admin-cluster 推到 administration"
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="upload-file">镜像包（.tar / .tar.gz）*</Label>
              <Input
                id="upload-file"
                ref={fileRef}
                type="file"
                accept=".tar,.gz,.tar.gz,.tgz,application/x-tar,application/gzip"
              />
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setUploadOpen(false)}>
              取消
            </Button>
            <Button
              onClick={() => void handleUpload()}
              disabled={uploading || !uploadProject.trim()}
            >
              {uploading ? '导入中…' : '导入'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
