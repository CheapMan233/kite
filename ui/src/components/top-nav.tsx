import { Box, LayoutDashboard, Layers, Server } from 'lucide-react'
import { NavLink } from 'react-router-dom'

const tabs = [
  { to: '/dashboard', label: '概览', icon: LayoutDashboard },
  { to: '/registry', label: '镜像仓', icon: Box },
  { to: '/environments', label: '环境模板', icon: Layers },
  { to: '/clusters', label: '集群管理', icon: Server },
]

export function TopNav() {
  return (
    <nav className="flex items-center gap-1 border-b px-4 py-1.5 lg:px-6" aria-label="主导航">
      {tabs.map(({ to, label, icon: Icon }) => (
        <NavLink
          key={to}
          to={to}
          className={({ isActive }) =>
            `flex items-center gap-2 rounded-md px-3 py-1.5 text-sm font-medium transition-colors ${
              isActive
                ? 'bg-accent text-accent-foreground'
                : 'text-muted-foreground hover:bg-accent/50 hover:text-foreground'
            }`
          }
        >
          <Icon className="h-4 w-4" />
          {label}
        </NavLink>
      ))}
    </nav>
  )
}
