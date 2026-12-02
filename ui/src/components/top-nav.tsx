import { useState } from 'react'
import Icon from '@/assets/icon.svg'
import { useAuth } from '@/contexts/auth-context'
import { useTerminal } from '@/contexts/terminal-context'
import { Box, Layers, Package, Plus, Server, Settings, TerminalSquare } from 'lucide-react'
import { NavLink, useLocation, useNavigate } from 'react-router-dom'

import { useIsMobile } from '@/hooks/use-mobile'
import { Button } from '@/components/ui/button'
import { Separator } from '@/components/ui/separator'

import { CreateResourceDialog } from './create-resource-dialog'
import { LanguageToggle } from './language-toggle'
import { ModeToggle } from './mode-toggle'
import { Search } from './search'
import { UserMenu } from './user-menu'
import { VersionInfo } from './version-info'

const tabs = [
  { to: '/registry', label: '镜像仓', icon: Box },
  { to: '/charts', label: 'Helm 模板', icon: Package },
  { to: '/environments', label: '服务部署', icon: Layers },
  { to: '/clusters', label: '集群管理', icon: Server },
]

export function TopNav() {
  const isMobile = useIsMobile()
  const navigate = useNavigate()
  const location = useLocation()
  const { user, capabilities } = useAuth()
  const { toggleTerminal, isOpen } = useTerminal()
  const [createDialogOpen, setCreateDialogOpen] = useState(false)
  const isAdmin = user?.isAdmin() ?? false
  const kubectlEnabled = capabilities.kubectlEnabled

  // 集群内所有页面（Pods/Deployments/crds 等）都算「集群管理」；其余按路径前缀匹配。
  const globalPrefixes = ['/registry', '/charts', '/environments', '/offline-bundle', '/settings', '/search']
  const isTabActive = (to: string) => {
    const path = location.pathname
    // 离线包构建属于服务部署的一环，点亮「服务部署」而不是「集群管理」
    if (to === '/environments') {
      return path === '/environments' || path.startsWith('/environments/') || path === '/offline-bundle'
    }
    if (to === '/clusters') {
      return !globalPrefixes.some(
        (p) => path === p || path.startsWith(p + '/')
      )
    }
    return path === to || path.startsWith(to + '/')
  }

  return (
    <>
      <header className="flex h-12 shrink-0 items-center gap-2 border-b bg-primary/10 px-3 lg:px-4">
        <NavLink to="/clusters" className="flex shrink-0 items-center gap-2">
          <img src={Icon} alt="ClusterOne" className="h-7 w-7" />
          <div className="hidden flex-col leading-tight sm:flex">
            <span className="bg-gradient-to-r from-primary to-primary/70 bg-clip-text text-sm font-semibold text-transparent">
              ClusterOne
            </span>
            <VersionInfo />
          </div>
        </NavLink>
        <nav className="flex min-w-0 items-center gap-1 overflow-x-auto" aria-label="主导航">
          {tabs.map(({ to, label, icon: TabIcon }) => (
            <NavLink
              key={to}
              to={to}
              className={() =>
                `flex shrink-0 items-center gap-1.5 rounded-md px-2.5 py-1.5 text-sm font-medium transition-colors ${
                  isTabActive(to)
                    ? 'bg-primary text-primary-foreground'
                    : 'text-muted-foreground hover:bg-accent hover:text-foreground'
                }`
              }
            >
              <TabIcon className="h-4 w-4" />
              <span className="hidden md:inline">{label}</span>
            </NavLink>
          ))}
        </nav>
        <div className="ml-auto flex shrink-0 items-center gap-2">
          <Search />
          <Plus
            className="h-5 w-5 cursor-pointer text-muted-foreground hover:text-foreground"
            onClick={() => setCreateDialogOpen(true)}
            aria-label="Create new resource"
          />
          {isAdmin && kubectlEnabled && (
            <button
              onClick={toggleTerminal}
              title="Kubectl Terminal"
              aria-label="Toggle Kubectl Terminal"
              className={`flex items-center justify-center rounded-sm p-1 transition-colors ${
                isOpen
                  ? 'text-green-500 hover:text-green-600'
                  : 'text-muted-foreground hover:text-foreground'
              }`}
            >
              <TerminalSquare className="h-5 w-5" />
            </button>
          )}
          {!isMobile && (
            <>
              <Separator
                orientation="vertical"
                className="mx-1 data-[orientation=vertical]:h-4"
              />
              {isAdmin && (
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={() => navigate('/settings')}
                  className="hidden sm:flex"
                >
                  <Settings className="h-5 w-5" />
                  <span className="sr-only">Settings</span>
                </Button>
              )}
              <LanguageToggle />
              <ModeToggle />
            </>
          )}
          <UserMenu />
        </div>
      </header>

      {createDialogOpen ? (
        <CreateResourceDialog
          open={createDialogOpen}
          onOpenChange={setCreateDialogOpen}
        />
      ) : null}
    </>
  )
}
