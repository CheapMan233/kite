import { useEffect, useState } from 'react'
import { toast } from 'sonner'

import { getUninstallStatus, uninstallCluster } from '@/lib/api'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

export function UninstallClusterDialog({
  open,
  onOpenChange,
  cluster,
  onDone,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  cluster: { id: number; name: string } | null
  onDone: () => void
}) {
  const [taskId, setTaskId] = useState('')
  const [status, setStatus] = useState('')
  const [log, setLog] = useState('')
  const [running, setRunning] = useState(false)

  useEffect(() => {
    if (!open || !cluster) {
      return
    }
    // 打开即开始卸载
    void start()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, cluster])

  const start = async () => {
    if (!cluster) {
      return
    }
    setRunning(true)
    setLog('')
    setStatus('')
    try {
      const r = await uninstallCluster(cluster.id)
      setTaskId(r.taskId)
      setStatus('running')
      const timer = setInterval(async () => {
        try {
          const s = await getUninstallStatus(r.taskId)
          setStatus(s.status)
          setLog(s.log || '')
          if (s.status === 'success') {
            clearInterval(timer)
            setRunning(false)
            toast.success(`集群 ${cluster.name} 已卸载`)
            onDone()
          } else if (s.status === 'failed') {
            clearInterval(timer)
            setRunning(false)
            toast.error(`集群 ${cluster.name} 卸载失败`)
          }
        } catch {
          clearInterval(timer)
          setRunning(false)
        }
      }, 3000)
    } catch (e) {
      toast.error((e as Error)?.message || '卸载提交失败')
      setRunning(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[540px]">
        <DialogHeader>
          <DialogTitle>卸载集群</DialogTitle>
          <DialogDescription>
            销毁集群 {cluster?.name || ''} 的 K8s 资源（kk delete
            cluster），不可恢复。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          {taskId ? (
            <>
              <div className="text-sm">
                任务 ID：<span className="font-mono">{taskId}</span> · 状态：
                {status === 'success'
                  ? '成功'
                  : status === 'failed'
                    ? '失败'
                    : '卸载中'}
              </div>
              {log ? (
                <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded bg-muted p-2 font-mono text-xs">
                  {log}
                </pre>
              ) : null}
            </>
          ) : (
            <div className="text-sm text-muted-foreground">正在提交卸载…</div>
          )}
        </div>
        <DialogFooter>
          <Button
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={running}
          >
            关闭
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
