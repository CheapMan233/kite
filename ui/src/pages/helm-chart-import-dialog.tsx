import { useRef, useState } from 'react'
import { Upload } from 'lucide-react'
import { toast } from 'sonner'

import { importHelmChart } from '@/lib/api'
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

export function HelmChartImportDialog({
  open,
  onOpenChange,
  onDone,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  onDone: () => void
}) {
  const [project, setProject] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const fileRef = useRef<HTMLInputElement>(null)

  const submit = async () => {
    const file = fileRef.current?.files?.[0]
    if (!project.trim() || !file) {
      toast.error('请填写 Project 并选择 .tgz 文件')
      return
    }
    setSubmitting(true)
    try {
      const r = await importHelmChart(project.trim(), file)
      toast.success(`已导入 ${r.name}:${r.version}`)
      onOpenChange(false)
      onDone()
    } catch (e) {
      toast.error((e as Error)?.message || '导入失败')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-[460px]">
        <DialogHeader>
          <DialogTitle>导入 Helm 包</DialogTitle>
          <DialogDescription>
            上传 .tgz chart 并推送到 Harbor 的指定 Project（用 Project 做分类，如
            middleware / pess / tbos）。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-2">
            <Label htmlFor="import-project">Project（分类）*</Label>
            <Input
              id="import-project"
              value={project}
              onChange={(e) => setProject(e.target.value)}
              placeholder="如 middleware / pess / tbos"
            />
          </div>
          <div className="space-y-2">
            <Label htmlFor="import-file">Chart 包（.tgz）*</Label>
            <Input
              id="import-file"
              ref={fileRef}
              type="file"
              accept=".tgz,application/gzip,application/x-gzip"
            />
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button
            onClick={() => void submit()}
            disabled={submitting || !project.trim()}
          >
            <Upload className="size-4" />
            {submitting ? '导入中…' : '导入'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
