import { useState } from 'react'
import { IconEdit, IconServer } from '@tabler/icons-react'
import { useTranslation } from 'react-i18next'

import { Cluster } from '@/types/api'
import { ClusterCreateRequest, ClusterSSHCreateRequest } from '@/lib/api'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'

export type ClusterSubmitData =
  | { mode: 'kubeconfig'; data: ClusterCreateRequest }
  | { mode: 'ssh'; data: ClusterSSHCreateRequest }

interface ClusterDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  cluster?: Cluster | null
  onSubmit: (submit: ClusterSubmitData) => void
}

function createClusterFormData(cluster?: Cluster | null) {
  return {
    name: cluster?.name || '',
    description: cluster?.description || '',
    config: cluster?.config || '',
    prometheusURL: cluster?.prometheusURL || '',
    enabled: cluster?.enabled ?? true,
    isDefault: cluster?.isDefault ?? false,
    inCluster: cluster?.inCluster ?? false,
  }
}

export function ClusterDialog({
  open,
  onOpenChange,
  cluster,
  onSubmit,
}: ClusterDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      {open ? (
        <ClusterDialogContent
          key={cluster?.id ?? 'new'}
          cluster={cluster}
          onOpenChange={onOpenChange}
          onSubmit={onSubmit}
        />
      ) : null}
    </Dialog>
  )
}

function ClusterDialogContent({
  cluster,
  onOpenChange,
  onSubmit,
}: Omit<ClusterDialogProps, 'open'>) {
  const { t } = useTranslation()
  const isEditMode = !!cluster

  const [formData, setFormData] = useState(() => createClusterFormData(cluster))
  const [mode, setMode] = useState<'kubeconfig' | 'ssh'>('kubeconfig')
  const [ssh, setSsh] = useState({
    host: '',
    username: 'root',
    password: '',
    port: '22',
  })

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    if (!isEditMode && mode === 'ssh') {
      onSubmit({
        mode: 'ssh',
        data: {
          name: formData.name,
          host: ssh.host,
          username: ssh.username,
          password: ssh.password,
          port: ssh.port ? Number(ssh.port) : 22,
        },
      })
      return
    }
    onSubmit({ mode: 'kubeconfig', data: formData })
  }

  const handleChange = (field: string, value: string | boolean) => {
    setFormData((prev) => ({
      ...prev,
      [field]: value,
    }))
  }

  return (
    <DialogContent className="sm:max-w-[600px]">
      <DialogHeader>
        <DialogTitle className="flex items-center gap-2">
          {isEditMode ? (
            <IconEdit className="h-5 w-5" />
          ) : (
            <IconServer className="h-5 w-5" />
          )}
          {isEditMode
            ? t('clusterManagement.dialog.editTitle', 'Edit Cluster')
            : t('clusterManagement.dialog.createTitle', 'Add New Cluster')}
        </DialogTitle>
      </DialogHeader>

      <form onSubmit={handleSubmit} className="space-y-4">
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <div className="space-y-2">
            <Label htmlFor="cluster-name">
              {t('clusterManagement.dialog.name', 'Cluster Name')} *
            </Label>
            <Input
              id="cluster-name"
              value={formData.name}
              onChange={(e) => handleChange('name', e.target.value)}
              placeholder={t(
                'clusterManagement.dialog.namePlaceholder',
                'e.g., production, staging'
              )}
              required
            />
          </div>

          {!isEditMode && (
            <div className="space-y-2">
              <Label htmlFor="cluster-type">
                {t('clusterManagement.dialog.type', 'Cluster Type')}
              </Label>
              <Select
                value={formData.inCluster ? 'inCluster' : 'external'}
                onValueChange={(value) =>
                  handleChange('inCluster', value === 'inCluster')
                }
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="external">
                    {t('clusterManagement.type.external', 'External Cluster')}
                  </SelectItem>
                  <SelectItem value="inCluster">
                    {t('clusterManagement.type.inCluster', 'In-Cluster')}
                  </SelectItem>
                </SelectContent>
              </Select>
            </div>
          )}
        </div>

        <div className="space-y-2">
          <Label htmlFor="cluster-description">
            {t('clusterManagement.dialog.description', 'Description')}
          </Label>
          <Textarea
            id="cluster-description"
            value={formData.description}
            onChange={(e) => handleChange('description', e.target.value)}
            placeholder={t(
              'clusterManagement.dialog.descriptionPlaceholder',
              'Brief description of this cluster'
            )}
            rows={2}
          />
        </div>

        {!formData.inCluster && !isEditMode && (
          <div className="space-y-2">
            <Label>纳管方式</Label>
            <Select
              value={mode}
              onValueChange={(v) => setMode(v as 'kubeconfig' | 'ssh')}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="ssh">SSH 纳管（IP + 账号密码）</SelectItem>
                <SelectItem value="kubeconfig">粘贴 kubeconfig</SelectItem>
              </SelectContent>
            </Select>
          </div>
        )}

        {!formData.inCluster && mode === 'ssh' && !isEditMode && (
          <div className="space-y-3">
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-2">
                <Label htmlFor="ssh-host">节点 IP *</Label>
                <Input
                  id="ssh-host"
                  value={ssh.host}
                  onChange={(e) => setSsh((p) => ({ ...p, host: e.target.value }))}
                  placeholder="如 192.168.173.2"
                />
              </div>
              <div className="space-y-2">
                <Label htmlFor="ssh-port">SSH 端口</Label>
                <Input
                  id="ssh-port"
                  value={ssh.port}
                  onChange={(e) => setSsh((p) => ({ ...p, port: e.target.value }))}
                  placeholder="22"
                />
              </div>
            </div>
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-2">
                <Label htmlFor="ssh-username">用户名 *</Label>
                <Input
                  id="ssh-username"
                  value={ssh.username}
                  onChange={(e) => setSsh((p) => ({ ...p, username: e.target.value }))}
                  placeholder="root"
                />
              </div>
              <div className="space-y-2">
                <Label htmlFor="ssh-password">密码 *</Label>
                <Input
                  id="ssh-password"
                  type="password"
                  value={ssh.password}
                  onChange={(e) => setSsh((p) => ({ ...p, password: e.target.value }))}
                  placeholder="root 密码"
                />
              </div>
            </div>
            <p className="text-xs text-muted-foreground">
              将自动 SSH 到节点读取 /etc/kubernetes/admin.conf，并把 server 地址改为节点 IP。
            </p>
          </div>
        )}

        {!formData.inCluster && (mode === 'kubeconfig' || isEditMode) && (
          <div className="space-y-2">
            <Label htmlFor="cluster-config">
              {t('clusterManagement.dialog.config', 'Kubeconfig')}
              {!isEditMode && ' *'}
            </Label>
            {isEditMode && (
              <p className="text-xs text-muted-foreground">
                {t(
                  'common.messages.keepCurrentConfiguration',
                  'Leave empty to keep current configuration'
                )}
              </p>
            )}
            <Textarea
              id="cluster-config"
              value={formData.config}
              onChange={(e) => handleChange('config', e.target.value)}
              placeholder={t(
                'clusterManagement.dialog.configPlaceholder',
                'Paste your kubeconfig content here...'
              )}
              rows={8}
              className="text-sm"
              required={!isEditMode && !formData.inCluster}
            />
          </div>
        )}

        <div className="space-y-2">
          <Label htmlFor="prometheus-url">
            {t('clusterManagement.dialog.prometheusUrl', 'Prometheus URL')}
          </Label>
          <Input
            id="prometheus-url"
            value={formData.prometheusURL}
            onChange={(e) => handleChange('prometheusURL', e.target.value)}
            type="url"
          />
        </div>

        {/* Cluster Status Controls */}
        <div className="space-y-4 border-t pt-4">
          {/* Enabled Status */}
          <div className="flex items-center justify-between">
            <div className="space-y-1">
              <Label htmlFor="cluster-enabled">
                {t('clusterManagement.dialog.enabled', 'Enable Cluster')}
              </Label>
            </div>
            <Switch
              id="cluster-enabled"
              checked={formData.enabled}
              onCheckedChange={(checked) => handleChange('enabled', checked)}
            />
          </div>

          {/* Default Status */}
          <div className="flex items-center justify-between">
            <div className="space-y-1">
              <Label htmlFor="cluster-default">
                {t('clusterManagement.dialog.isDefault', 'Set as Default')}
              </Label>
              <p className="text-xs text-muted-foreground">
                {t(
                  'common.messages.defaultClusterDescription',
                  'Use this cluster as the default for new operations'
                )}
              </p>
            </div>
            <Switch
              id="cluster-default"
              checked={formData.isDefault}
              onCheckedChange={(checked) => handleChange('isDefault', checked)}
            />
          </div>
        </div>

        {formData.inCluster && (
          <div className="p-4 bg-blue-50 dark:bg-blue-950/20 rounded-lg border border-blue-200 dark:border-blue-800">
            <p className="text-sm text-blue-700 dark:text-blue-300">
              {t(
                'common.messages.inClusterConfiguration',
                'This cluster uses the in-cluster service account configuration. No additional kubeconfig is required.'
              )}
            </p>
          </div>
        )}
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            onClick={() => onOpenChange(false)}
          >
            {t('common.actions.cancel', 'Cancel')}
          </Button>
          <Button
            type="submit"
            disabled={
              !formData.name ||
              (!isEditMode &&
                !formData.inCluster &&
                mode === 'kubeconfig' &&
                !formData.config) ||
              (!isEditMode &&
                !formData.inCluster &&
                mode === 'ssh' &&
                (!ssh.host || !ssh.username || !ssh.password))
            }
          >
            {isEditMode
              ? t('common.actions.saveChanges', 'Save Changes')
              : t('clusterManagement.actions.add', 'Add Cluster')}
          </Button>
        </DialogFooter>
      </form>
    </DialogContent>
  )
}
