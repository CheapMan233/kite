import { Box, Layers, Package, Server } from 'lucide-react'
import { NavLink } from 'react-router-dom'

const tabs = [
  { to: '/registry', label: '镜像仓', icon: Box },
  { to: '/charts', label: 'Helm 模板', icon: Package },
  { to: '/environments', label: '环境模板', icon: Layers },
  { to: '/clusters', label: '集群管理', icon: Server },
]

export function TopNav() {
  return (
    <header className="flex shrink-0 items-center gap-4 border-b bg-background px-4 py-2 lg:px-6">
      <NavLink to="/clusters" className="flex items-center gap-2 font-semibold">
        <span className="flex h-6 w-6 items-center justify-center rounded bg-primary text-xs text-primary-foreground">
          C1
        </span>
        <span className="text-sm">ClusterOne</span>
      </NavLink>
      <nav className="flex items-center gap-1" aria-label="主导航">
        {tabs.map(({ to, label, icon: Icon }) => (
          <NavLink
            key={to}
            to={to}
            className={({ isActive }) =>
              `flex items-center gap-2 rounded-md px-3 py-1.5 text-sm font-medium transition-colors ${
                isActive
                  ? 'bg-primary text-primary-foreground'
                  : 'text-muted-foreground hover:bg-accent hover:text-foreground'
              }`
            }
          >
            <Icon className="h-4 w-4" />
            {label}
          </NavLink>
        ))}
      </nav>
    </header>
  )
}
