'use client'

import { useEffect, useState } from 'react'
import Link from 'next/link'
import { usePathname, useRouter } from 'next/navigation'
import {
  LayoutDashboard, Boxes, Server, Network, Database,
  Shield, Gauge, ChevronDown, ChevronRight, Menu, X, Bug, Globe, Zap, TrendingDown,
  Activity, Settings, BarChart2, Search, AlertTriangle
} from 'lucide-react'
import { getApiUrl } from '@/lib/api'

type ThemeChoice = 'graphite' | 'calm-signal' | 'aurora' | 'prism' | 'auto' | 'md-dark' | 'md-light'
const THEME_VALUES: readonly ThemeChoice[] = ['graphite', 'calm-signal', 'aurora', 'prism', 'auto', 'md-dark', 'md-light'] as const
const LEGACY_MIGRATION: Record<string, ThemeChoice> = {
  light:  'graphite',
  dark:   'calm-signal',
  system: 'auto',
}

function resolveTheme(choice: ThemeChoice): 'graphite' | 'calm-signal' | 'aurora' | 'prism' | 'md-dark' | 'md-light' {
  if (choice !== 'auto') return choice
  const prefersDark = typeof window !== 'undefined'
    && window.matchMedia?.('(prefers-color-scheme: dark)').matches
  return prefersDark ? 'calm-signal' : 'graphite'
}

interface NavSection {
  name: string
  icon: React.ReactNode
  items: { label: string; href: string }[]
}

const sections: NavSection[] = [
  {
    name: 'Workloads',
    icon: <Boxes className="w-4 h-4" />,
    items: [
      { label: 'Pods', href: '/workloads/pods?group=core&version=v1' },
      { label: 'Deployments', href: '/workloads/deployments?group=apps&version=v1' },
      { label: 'StatefulSets', href: '/workloads/statefulsets?group=apps&version=v1' },
      { label: 'DaemonSets', href: '/workloads/daemonsets?group=apps&version=v1' },
      { label: 'ReplicaSets', href: '/workloads/replicasets?group=apps&version=v1' },
      { label: 'Jobs', href: '/workloads/jobs?group=batch&version=v1' },
      { label: 'CronJobs', href: '/workloads/cronjobs?group=batch&version=v1' },
    ],
  },
  {
    name: 'Service & Networking',
    icon: <Network className="w-4 h-4" />,
    items: [
      { label: 'Services', href: '/workloads/services?group=core&version=v1' },
      { label: 'Ingresses', href: '/workloads/ingresses?group=networking.k8s.io&version=v1' },
      { label: 'Endpoints', href: '/workloads/endpoints?group=core&version=v1' },
      { label: 'NetworkPolicies', href: '/workloads/networkpolicies?group=networking.k8s.io&version=v1' },
    ],
  },
  {
    name: 'Config & Storage',
    icon: <Database className="w-4 h-4" />,
    items: [
      { label: 'ConfigMaps', href: '/workloads/configmaps?group=core&version=v1' },
      { label: 'Secrets', href: '/workloads/secrets?group=core&version=v1' },
      { label: 'PVCs', href: '/workloads/persistentvolumeclaims?group=core&version=v1' },
    ],
  },
  {
    name: 'Cluster',
    icon: <Server className="w-4 h-4" />,
    items: [
      { label: 'Nodes', href: '/workloads/nodes?group=core&version=v1' },
      { label: 'Namespaces', href: '/workloads/namespaces?group=core&version=v1' },
      { label: 'Events', href: '/workloads/events?group=core&version=v1' },
    ],
  },
  {
    name: 'RBAC',
    icon: <Shield className="w-4 h-4" />,
    items: [
      { label: 'ServiceAccounts', href: '/workloads/serviceaccounts?group=core&version=v1' },
      { label: 'ClusterRoles', href: '/workloads/clusterroles?group=rbac.authorization.k8s.io&version=v1' },
      { label: 'ClusterRoleBindings', href: '/workloads/clusterrolebindings?group=rbac.authorization.k8s.io&version=v1' },
    ],
  },
  {
    name: 'Autoscaling',
    icon: <Gauge className="w-4 h-4" />,
    items: [
      { label: 'HPAs', href: '/workloads/horizontalpodautoscalers?group=autoscaling&version=v2' },
    ],
  },
]

export function Navigation() {
  const pathname = usePathname()
  const router = useRouter()
  const [openSections, setOpenSections] = useState<Set<string>>(new Set(['Workloads']))
  const [mobileOpen, setMobileOpen] = useState(false)
  const [theme, setTheme] = useState<ThemeChoice>('graphite')
  const [incidentBadge, setIncidentBadge] = useState(0)
  const closeMobile = () => setMobileOpen(false)

  // Issue #21: the drawer must dismiss itself after navigation — previously
  // it stayed over the page until manually closed.
  useEffect(() => {
    setMobileOpen(false)
  }, [pathname])

  useEffect(() => {
    if (!mobileOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMobileOpen(false)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [mobileOpen])

  useEffect(() => {
    try {
      const raw = localStorage.getItem('ci_theme')
      let next: ThemeChoice = 'graphite'
      if (raw) {
        if (LEGACY_MIGRATION[raw]) next = LEGACY_MIGRATION[raw]
        else if ((THEME_VALUES as readonly string[]).includes(raw)) next = raw as ThemeChoice
      }
      setTheme(next)
    } catch {
      // ignore
    }
  }, [])

  useEffect(() => {
    const resolved = resolveTheme(theme)
    document.documentElement.setAttribute('data-theme', resolved)
    document.documentElement.classList.toggle('dark', !['graphite', 'prism', 'md-light'].includes(resolved))
  }, [theme])

  // Sync theme when another browser tab writes to localStorage
  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (e.key !== 'ci_theme' || !e.newValue) return
      const val = e.newValue
      if (LEGACY_MIGRATION[val]) setTheme(LEGACY_MIGRATION[val])
      else if ((THEME_VALUES as readonly string[]).includes(val)) setTheme(val as ThemeChoice)
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [])

  // Redirect first-run unconfigured instances to the Zabbix-style /setup wizard.
  useEffect(() => {
    if (pathname === '/setup') return
    fetch(`${getApiUrl()}/api/v1/setup/status`)
      .then(r => r.ok ? r.json() : null)
      .then(data => {
        if (data?.required === true) router.replace('/setup')
      })
      .catch(() => {})
  }, [pathname, router])

  // Fetch open incident count for nav badge
  useEffect(() => {
    fetch(`${getApiUrl()}/api/v1/incidents`)
      .then(r => r.ok ? r.json() : null)
      .then(data => {
        if (!data) return
        const list: any[] = Array.isArray(data) ? data : (data?.incidents ?? [])
        setIncidentBadge(list.filter(i => i.status !== 'resolved').length)
      })
      .catch(() => {})
  }, [])

  const toggle = (name: string) => {
    setOpenSections(prev => {
      const next = new Set(prev)
      if (next.has(name)) next.delete(name)
      else next.add(name)
      return next
    })
  }

  const isActive = (href: string) => {
    const path = href.split('?')[0]
    return pathname === path || pathname?.startsWith(path + '/')
  }

  const openSearch = () => window.dispatchEvent(new Event('open-global-search'))

  if (pathname === '/setup') return null

  const nav = (
    <nav className="flex flex-col flex-1 min-h-0">
      {/* Top links */}
      <div className="p-4 border-b border-cluster-border">
        <div className="text-xs font-semibold tracking-wide text-cluster-muted uppercase mb-2">
          Navigation
        </div>
        <Link
          href="/"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors ${
            pathname === '/' ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <LayoutDashboard className="w-4 h-4" />
          Overview
        </Link>
        <Link
          href="/issues"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/issues') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <AlertTriangle className="w-4 h-4" />
          Issues
        </Link>
        <Link
          href="/triage"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/triage') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Gauge className="w-4 h-4" />
          Triage
        </Link>
        <Link
          href="/errors"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/errors') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Bug className="w-4 h-4" />
          Errors
        </Link>
        <Link
          href="/lb-logs"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/lb-logs') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Globe className="w-4 h-4" />
          LB Logs
        </Link>
        <Link
          href="/incidents"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/incidents') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Zap className="w-4 h-4" />
          <span className="flex-1">Incidents & RCA</span>
          {incidentBadge > 0 && (
            <span className="text-[10px] font-bold px-1.5 py-0.5 rounded-full bg-red-500/15 text-red-600 dark:text-red-300 border border-red-500/30 leading-none">
              {incidentBadge}
            </span>
          )}
        </Link>
        <Link
          href="/optimization"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/optimization') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <TrendingDown className="w-4 h-4" />
          Optimization
        </Link>
        <Link
          href="/anomalies"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/anomalies') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Activity className="w-4 h-4" />
          Anomalies
        </Link>
        <Link
          href="/security"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/security') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Shield className="w-4 h-4" />
          Security
        </Link>
        <Link
          href="/management"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/management') ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <BarChart2 className="w-4 h-4" />
          Executive Summary
        </Link>
        <Link
          href="/settings"
                    onClick={closeMobile}
          className={`flex items-center gap-2 px-3 py-2 rounded-md text-sm font-medium transition-colors mt-1 ${
            pathname?.startsWith('/settings') ? 'bg-cluster-border/60 text-cluster-text' : 'text-cluster-muted hover:bg-cluster-border/50 hover:text-cluster-text'
          }`}
        >
          <Settings className="w-4 h-4" />
          Settings
        </Link>
      </div>

      {/* Resource sections */}
      <div className="flex-1 overflow-y-auto p-2">
        {sections.map(section => (
          <div key={section.name} className="mb-1">
            <button
              onClick={() => toggle(section.name)}
              className="flex items-center gap-2 w-full px-3 py-2 text-sm text-cluster-muted hover:text-cluster-text rounded-md hover:bg-cluster-border/40 transition-colors"
            >
              {section.icon}
              <span className="flex-1 text-left">{section.name}</span>
              {openSections.has(section.name) ? (
                <ChevronDown className="w-3 h-3" />
              ) : (
                <ChevronRight className="w-3 h-3" />
              )}
            </button>
            {openSections.has(section.name) && (
              <div className="ml-4 mt-1 space-y-0.5">
                {section.items.map(item => (
                  <Link
                    key={item.href}
                    href={item.href}
                    onClick={closeMobile}
                    className={`block px-3 py-1.5 text-sm rounded-md transition-colors ${
                      isActive(item.href)
                        ? 'bg-[rgb(var(--accent)/0.12)] text-[rgb(var(--accent))]'
                        : 'text-cluster-muted hover:text-cluster-text hover:bg-cluster-border/40'
                    }`}
                  >
                    {item.label}
                  </Link>
                ))}
              </div>
            )}
          </div>
        ))}
      </div>

    </nav>
  )

  return (
    <>
      {/* Mobile toggle */}
      <button
        onClick={() => setMobileOpen(!mobileOpen)}
        aria-label="Toggle navigation"
        aria-expanded={mobileOpen}
        aria-controls="mobile-nav"
        className="fixed top-4 left-4 z-[60] p-2.5 rounded-md bg-cluster-card border border-cluster-border text-cluster-text lg:hidden"
      >
        {mobileOpen ? <X className="w-5 h-5" /> : <Menu className="w-5 h-5" />}
      </button>

      {/* Sidebar */}
      <aside
        id="mobile-nav"
        aria-label="Sidebar navigation"
        className={`fixed inset-y-0 left-0 z-[70] w-56 glass-panel border-r border-cluster-border flex flex-col transform transition-transform duration-200 lg:translate-x-0 ${
          mobileOpen ? 'translate-x-0' : '-translate-x-full'
        }`}
      >
        <div className="h-14 flex items-center px-4 border-b border-cluster-border">
          <span className="text-sm font-semibold text-cluster-text">Hetu</span>
        </div>
        {nav}
      </aside>

      {/* Mobile overlay */}
      {mobileOpen && (
        <div
          className="fixed inset-0 z-[65] bg-black/50 lg:hidden"
          onClick={() => setMobileOpen(false)}
        />
      )}
    </>
  )
}
