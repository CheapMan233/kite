import { useState } from 'react'
import { Rocket } from 'lucide-react'
import { toast } from 'sonner'

import { getProvisionStatus, provisionCluster } from '@/lib/api'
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
import { Textarea } from '@/components/ui/textarea'

export function ProvisionClusterDialog({
  open,
  onOpenChange,
  onDone,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  onDone: () => void
}) {
  const [name, setName] = useState('')
  const [nodesText, setNodesText] = useState('')
  const [version, setVersion] = useState('')
  const [packageDir, setPackageDir] = useState('')
  const [taskId, setTaskId] = useState('')
  const [status, setStatus] = useState('')
  const [log, setLog] = useState('')
  const [submitting, setSubmitting] = useState(false)

  const parseNodes = () =>
    nodesText
      .split('\n')
      .map((l) => l.trim())
      .filter(Boolean)
      .map((l) => {
        const parts = l.split(/\s+/)
        return { address: parts[0] || '', user: parts[1] || 'root', password: parts[2] || '' }
      })
      .filter((n) => n.address && n.password)

  const submit = async () => {
    const nodes = parseNodes()
    if (!name || nodes.length === 0) {
      toast.error('请填写集群名和至少一个节点（IP 用户名 密码）')
      return
    }
    setSubmitting(true)
    setLog('')
    setStatus('')
    try {
      const r = await provisionCluster({
        name,
        nodes,
        version: version.trim() || undefined,
        packageDir: packageDir.trim() || undefined,
      })
      setTaskId(r.taskId)
      setStatus('running')
      const timer = setInterval(async () => {
        try {
          const s = await getProvisionStatus(r.taskId)
          setStatus(s.status)
          setLog(s.log || '')
          if (s.status === 'success') {
            clearInterval(timer)
            setSubmitting(false)
            toast.success(`集群 ${name} 底座下发成功`)
            onDone()
          } else if (s.status === 'failed') {
            clearInterval(timer)
            setSubmitting(false)
            toast.error(`集群 ${name} 底座下发失败`)
          }
        } catch {
          clearInterval(timer)
          setSubmitting(false)
        }
      }, 3000)
    } catch (e) {
      toast.error((e as Error)?.message || '提交失败')
      setSubmitting(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[540px]">
        <DialogHeader>
          <DialogTitle>下发 K8s 集群底座</DialogTitle>
          <DialogDescription>
            输入节点 IP + 账号密码，后端生成 KubeKey 配置并调用 deploy 建集群（异步）。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          <div className="space-y-2">
            <Label htmlFor="prov-name">集群名 *</Label>
            <Input
              id="prov-name"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="如 prod"
            />
          </div>
          <div className="space-y-2">
            <Label htmlFor="prov-nodes">节点列表 *（每行：IP 用户名 密码）</Label>
            <Textarea
              id="prov-nodes"
              value={nodesText}
              onChange={(e) => setNodesText(e.target.value)}
              placeholder={'192.168.173.2 root password1\n192.168.173.3 root password2\n192.168.173.4 root password3'}
              rows={5}
              className="font-mono text-xs"
            />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-2">
              <Label htmlFor="prov-version">K8s 版本</Label>
              <Input
                id="prov-version"
                value={version}
                onChange={(e) => setVersion(e.target.value)}
                placeholder="v1.28.8"
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="prov-pkg">制品目录</Label>
              <Input
                id="prov-pkg"
                value={packageDir}
                onChange={(e) => setPackageDir(e.target.value)}
                placeholder="/data/pkg"
              />
            </div>
          </div>
          {taskId ? (
            <div className="space-y-2">
              <div className="text-sm">
                任务 ID：<span className="font-mono">{taskId}</span> · 状态：
                {status === 'success'
                  ? '成功'
                  : status === 'failed'
                    ? '失败'
                    : '下发中'}
              </div>
              {log ? (
                <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded bg-muted p-2 font-mono text-xs">
                  {log}
                </pre>
              ) : null}
            </div>
          ) : null}
        </div>
        <DialogFooter>
          <Button
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={submitting && status !== 'success' && status !== 'failed'}
          >
            关闭
          </Button>
          <Button onClick={() => void submit()} disabled={submitting || !name}>
            <Rocket className="size-4" />
            {submitting ? '下发中…' : '下发'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
