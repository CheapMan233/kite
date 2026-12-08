import { useCallback, useEffect, useMemo, useState } from 'react'
import { IconEdit, IconPlus, IconServer, IconTrash } from '@tabler/icons-react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { ColumnDef } from '@tanstack/react-table'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Cluster } from '@/types/api'
import { naturalSortBy } from '@/lib/natural-sort'
import { CLUSTERS_CHANGED_EVENT } from '@/contexts/cluster-context'
import {
  getProvisionStatus,
  listProvisionTasks,
  ClusterUpdateRequest,
  createCluster,
  createClusterViaSSH,
  deleteCluster,
  updateCluster,
  useClusterList,
} from '@/lib/api'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@/components/ui/tooltip'
import { DeleteConfirmationDialog } from '@/components/delete-confirmation-dialog'

import { Action, ActionTable } from '../action-table'
import { ClusterDialog, type ClusterSubmitData } from './cluster-dialog'
import { ProvisionClusterDialog } from './provision-cluster-dialog'
import { UninstallClusterDialog } from './uninstall-cluster-dialog'

export function ClusterManagement() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()

  const { data: clusters = [], isLoading, error } = useClusterList()
  // 自然排序：192.168.173.8 < 192.168.173.11 < 192.168.173.86
  const sortedClusters = useMemo(
    () => naturalSortBy(clusters, (c) => c.name),
    [clusters]
  )

  const [showClusterDialog, setShowClusterDialog] = useState(false)
  const [showProvisionDialog, setShowProvisionDialog] = useState(false)
  const [editingCluster, setEditingCluster] = useState<Cluster | null>(null)
  const [deletingCluster, setDeletingCluster] = useState<Cluster | null>(null)
  const [uninstallingCluster, setUninstallingCluster] = useState<Cluster | null>(
    null
  )
  // 下发任务（provision）列表：落库后页面关掉/刷新都能看到
  const [provTasks, setProvTasks] = useState<
    { id: number; name: string; status: string; createdAt: string }[]
  >([])
  const [provLogTask, setProvLogTask] = useState<{ id: number; name: string } | null>(null)
  const [provLog, setProvLog] = useState('')
  const [provLogStatus, setProvLogStatus] = useState('')

  const refreshProvTasks = useCallback(async () => {
    try {
      setProvTasks(await listProvisionTasks())
    } catch {
      /* ignore */
    }
  }, [])

  useEffect(() => {
    void refreshProvTasks()
    const timer = window.setInterval(() => void refreshProvTasks(), 10000)
    return () => window.clearInterval(timer)
  }, [refreshProvTasks])

  const openProvLog = async (id: number, name: string) => {
    setProvLogTask({ id, name })
    setProvLog('')
    setProvLogStatus('')
    try {
      const s = await getProvisionStatus(String(id))
      setProvLog(s.log || '')
      setProvLogStatus(s.status)
    } catch (e) {
      toast.error((e as Error)?.message || '加载日志失败')
    }
  }

  const getClusterTypeBadge = useCallback(
    (cluster: Cluster) => {
      if (cluster.inCluster) {
        return (
          <Badge
            variant="outline"
            className="bg-blue-50 text-blue-700 border-blue-200"
          >
            {t('clusterManagement.type.inCluster', 'In-Cluster')}
          </Badge>
        )
      }
      return (
        <Badge
          variant="outline"
          className="bg-gray-50 text-gray-700 border-gray-200"
        >
          {t('clusterManagement.type.external', 'External')}
        </Badge>
      )
    },
    [t]
  )

  const getStatusBadge = useCallback(
    (cluster: Cluster) => {
      if (!cluster.enabled) {
        return (
          <Badge variant="secondary">{t('status.disabled', 'Disabled')}</Badge>
        )
      }
      return <Badge variant="default">{t('status.enabled', 'Enabled')}</Badge>
    },
    [t]
  )

  const columns = useMemo<ColumnDef<Cluster>[]>(
    () => [
      {
        id: 'name',
        header: t('common.fields.name', 'Name'),
        cell: ({ row: { original: cluster } }) => (
          <div>
            <div className="flex items-center gap-2">
              <span className="font-medium">{cluster.name}</span>
              {cluster.isDefault && <Badge variant="secondary">Default</Badge>}
            </div>
            {cluster.description && (
              <div className="text-sm text-muted-foreground">
                {cluster.description}
              </div>
            )}
          </div>
        ),
      },
      {
        id: 'version',
        header: t('common.fields.version', 'Version'),
        cell: ({ row: { original: cluster } }) => {
          if (cluster.error) {
            return (
              <Tooltip>
                <TooltipTrigger asChild>
                  <Badge variant="destructive">Error</Badge>
                </TooltipTrigger>
                <TooltipContent>
                  <p className="max-w-xs break-all">{cluster.error}</p>
                </TooltipContent>
              </Tooltip>
            )
          }
          return (
            <Badge variant="secondary" className="font-mono">
              {cluster.version || '-'}
            </Badge>
          )
        },
      },
      {
        id: 'type',
        header: t('common.fields.type', 'Type'),
        cell: ({ row: { original: cluster } }) => getClusterTypeBadge(cluster),
      },
      {
        id: 'status',
        header: t('common.fields.status', 'Status'),
        cell: ({ row: { original: cluster } }) => (
          <div className="flex items-center gap-3">
            {getStatusBadge(cluster)}
          </div>
        ),
      },
      {
        id: 'Prometheus',
        header: t('common.fields.prometheus', 'Prometheus'),
        cell: ({ row: { original: cluster } }) => (
          <div className="text-sm text-muted-foreground">
            {cluster.prometheusURL ? 'Yes' : 'No'}
          </div>
        ),
      },
    ],
    [getClusterTypeBadge, getStatusBadge, t]
  )

  const actions = useMemo<Action<Cluster>[]>(
    () => [
      {
        label: (
          <>
            <IconEdit className="h-4 w-4" />
            {t('common.actions.edit', 'Edit')}
          </>
        ),
        onClick: (cluster) => {
          setEditingCluster(cluster)
          setShowClusterDialog(true)
        },
      },
      {
        label: (
          <div className="inline-flex items-center gap-2 text-orange-600 dark:text-orange-400">
            <IconTrash className="h-4 w-4" />
            卸载集群
          </div>
        ),
        shouldDisable: (cluster) => cluster.isDefault,
        onClick: (cluster) => {
          setUninstallingCluster(cluster)
        },
      },
      {
        label: (
          <div className="inline-flex items-center gap-2 text-destructive">
            <IconTrash className="h-4 w-4" />
            {t('common.actions.delete', 'Delete')}
          </div>
        ),
        shouldDisable: (cluster) => cluster.isDefault,
        onClick: (cluster) => {
          setDeletingCluster(cluster)
        },
      },
    ],
    [t]
  )

  const createMutation = useMutation({
    mutationFn: createCluster,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
      toast.success(
        t('clusterManagement.messages.created', 'Cluster created successfully')
      )
      setShowClusterDialog(false)
    },
    onError: (error: Error) => {
      toast.error(
        error.message ||
          t(
            'clusterManagement.messages.createError',
            'Failed to create cluster'
          )
      )
    },
  })

  const sshCreateMutation = useMutation({
    mutationFn: createClusterViaSSH,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
      toast.success('集群纳管成功')
      setShowClusterDialog(false)
    },
    onError: (error: Error) => {
      toast.error(error.message || 'SSH 纳管失败')
    },
  })

  // Update cluster mutation
  const updateMutation = useMutation({
    mutationFn: ({ id, data }: { id: number; data: ClusterUpdateRequest }) =>
      updateCluster(id, data),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
      toast.success(
        t('clusterManagement.messages.updated', 'Cluster updated successfully')
      )
      setShowClusterDialog(false)
      setEditingCluster(null)
    },
    onError: (error: Error) => {
      toast.error(
        error.message ||
          t(
            'clusterManagement.messages.updateError',
            'Failed to update cluster'
          )
      )
    },
  })

  // Delete cluster mutation
  const deleteMutation = useMutation({
    mutationFn: deleteCluster,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
      toast.success(
        t('clusterManagement.messages.deleted', 'Cluster deleted successfully')
      )
      setDeletingCluster(null)
    },
    onError: (error: Error) => {
      toast.error(
        error.message ||
          t(
            'clusterManagement.messages.deleteError',
            'Failed to delete cluster'
          )
      )
    },
  })

  const handleSubmitCluster = (submit: ClusterSubmitData) => {
    if (submit.mode === 'ssh') {
      sshCreateMutation.mutate(submit.data)
      return
    }
    if (editingCluster) {
      // Update existing cluster - use the form data directly
      updateMutation.mutate({
        id: editingCluster.id,
        data: submit.data,
      })
    } else {
      // Create new cluster
      createMutation.mutate(submit.data)
    }
  }

  const handleDeleteCluster = () => {
    if (!deletingCluster) return
    deleteMutation.mutate(deletingCluster.id)
  }

  if (isLoading) {
    return (
      <div className="flex items-center justify-center py-8">
        <div className="text-muted-foreground">
          {t('common.messages.loading', 'Loading...')}
        </div>
      </div>
    )
  }

  if (error) {
    return (
      <div className="flex items-center justify-center py-8">
        <div className="text-destructive">
          {t('clusterManagement.errors.loadFailed', 'Failed to load clusters')}
        </div>
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <Card>
        <CardHeader>
          <div className="flex items-center justify-between">
            <div>
              <CardTitle className="flex items-center gap-2">
                <IconServer className="h-5 w-5" />
                {t('clusterManagement.title', 'Cluster Management')}
              </CardTitle>
            </div>
            <div className="flex gap-2">
              <Button
                variant="outline"
                onClick={() => setShowProvisionDialog(true)}
                className="gap-2"
              >
                <IconServer className="h-4 w-4" />
                下发集群
              </Button>
              <Button
                onClick={() => {
                  setEditingCluster(null)
                  setShowClusterDialog(true)
                }}
                className="gap-2"
              >
                <IconPlus className="h-4 w-4" />
                {t('clusterManagement.actions.add', 'Add Cluster')}
              </Button>
            </div>
          </div>
        </CardHeader>
        <CardContent>
          <ActionTable data={sortedClusters} columns={columns} actions={actions} />
          {clusters.length === 0 && (
            <div className="text-center py-8 text-muted-foreground">
              <IconServer className="h-12 w-12 mx-auto mb-4 opacity-50" />
              <p>
                {t('clusterManagement.empty.title', 'No clusters configured')}
              </p>
              <p className="text-sm mt-1">
                {t(
                  'clusterManagement.empty.description',
                  'Add your first cluster to get started'
                )}
              </p>
            </div>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <IconServer className="h-5 w-5" />
            下发任务
          </CardTitle>
        </CardHeader>
        <CardContent>
          {provTasks.length === 0 ? (
            <div className="py-4 text-center text-sm text-muted-foreground">
              暂无下发任务
            </div>
          ) : (
            <div className="space-y-2">
              {provTasks.map((task) => (
                <div
                  key={task.id}
                  className="flex items-center justify-between rounded-md border px-3 py-2 text-sm"
                >
                  <div className="flex items-center gap-3">
                    <span className="font-mono text-xs text-muted-foreground">
                      #{task.id}
                    </span>
                    <span className="font-medium">{task.name}</span>
                    <Badge
                      variant="outline"
                      className={
                        task.status === 'success'
                          ? 'border-green-200 bg-green-50 text-green-700'
                          : task.status === 'failed'
                            ? 'border-red-200 bg-red-50 text-red-700'
                            : task.status === 'interrupted'
                              ? 'border-gray-200 bg-gray-50 text-gray-700'
                              : 'border-blue-200 bg-blue-50 text-blue-700'
                      }
                    >
                      {task.status === 'running'
                        ? '进行中'
                        : task.status === 'success'
                          ? '成功'
                          : task.status === 'failed'
                            ? '失败'
                            : task.status === 'interrupted'
                              ? '已中断'
                              : task.status}
                    </Badge>
                    <span className="text-xs text-muted-foreground">
                      {task.createdAt ? new Date(task.createdAt).toLocaleString() : ''}
                    </span>
                  </div>
                  <Button
                    size="sm"
                    variant="outline"
                    onClick={() => void openProvLog(task.id, task.name)}
                  >
                    查看日志
                  </Button>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      <Dialog open={!!provLogTask} onOpenChange={(o) => !o && setProvLogTask(null)}>
        <DialogContent className="sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>
              下发任务 #{provLogTask?.id} · {provLogTask?.name} ·{' '}
              {provLogStatus === 'success'
                ? '成功'
                : provLogStatus === 'failed'
                  ? '失败'
                  : provLogStatus === 'interrupted'
                    ? '已中断'
                    : '进行中'}
            </DialogTitle>
          </DialogHeader>
          <pre className="max-h-[60vh] overflow-auto rounded bg-muted/40 p-3 text-[11px] leading-relaxed">
            {provLog || '（暂无日志）'}
          </pre>
        </DialogContent>
      </Dialog>

      {/* Cluster Dialog (Add/Edit) */}
      <ClusterDialog
        open={showClusterDialog}
        onOpenChange={(open) => {
          setShowClusterDialog(open)
          if (!open) {
            setEditingCluster(null)
          }
        }}
        cluster={editingCluster}
        onSubmit={handleSubmitCluster}
      />

      <ProvisionClusterDialog
        open={showProvisionDialog}
        onOpenChange={setShowProvisionDialog}
        onDone={() => {
          setShowProvisionDialog(false)
          queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
        }}
      />

      {/* Delete Confirmation Dialog */}
      <DeleteConfirmationDialog
        open={!!deletingCluster}
        onOpenChange={() => setDeletingCluster(null)}
        onConfirm={handleDeleteCluster}
        resourceName={deletingCluster?.name || ''}
        resourceType="cluster"
        additionalNote={t(
          'clusterManagement.deleteConfirmation',
          "This action will only remove the current cluster's configuration in kite and will not delete any cluster resources."
        )}
      />

      {/* Uninstall Dialog (with progress/log) */}
      <UninstallClusterDialog
        open={!!uninstallingCluster}
        onOpenChange={(open) => {
          if (!open) {
            setUninstallingCluster(null)
          }
        }}
        cluster={
          uninstallingCluster
            ? { id: uninstallingCluster.id, name: uninstallingCluster.name }
            : null
        }
        onDone={() => {
          setUninstallingCluster(null)
          queryClient.invalidateQueries({ queryKey: ['cluster-list'] })
      window.dispatchEvent(new Event(CLUSTERS_CHANGED_EVENT))
        }}
      />
    </div>
  )
}
