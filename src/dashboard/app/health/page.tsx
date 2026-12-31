'use client'

import { useCallback, useEffect, useMemo, useState } from 'react'
import { useRouter, useSearchParams } from 'next/navigation'
import Link from 'next/link'
import { apiFetch } from '@/lib/api'
import {
  Activity, AlertTriangle, Bug, RefreshCw, Shield, Zap,
  Loader2, ChevronRight, Clock, AlertCircle,
} from 'lucide-react'

type TabKey = 'triage' | 'incidents' | 'errors' | 'security'
type SignalFilter = 'all' | 'pods' | 'anomalies' | 'events'

interface HealthReport {
  clusterId?: string
  scores?: { overall: number } | null
  summary?: {
    totalNodes?: number
    totalPods?: number
    unhealthyPods?: number
    pendingPods?: number
    warningEvents?: number
    criticalEvents?: number
  }
  topIssues?: {
    id: string
    severity: string
    category: string
    title: string
    description: string
    affectedResources?: string[] | null
  }[] | null
}

interface Incident {
  id: number
  severity: string
  status: string
  detectedAt: string
  summary: string
  affected?: string[] | null
  signals?: { kind: string }[] | null
  rcaReport?: { summary?: string }
}

interface ErrorGroup {
  id: number
  service: string
  namespace: string
  title: string
  reason: string
  level: string
  count: number
  status: string
  lastSeen: string
  rate?: { count5m?: number }
}

interface Anomaly {
  id: number
  service: string
  namespace: string
  metric: string
  score: number
  expected: number
  observed: number
  severity: string
  detectedAt: string
}

interface SecurityFinding {
  id: number
  category: string
  severity: string
  title: string
  cisControl?: string
  affectedResources?: string[] | null
}

interface SecuritySummary {
  totalFindings?: number
  bySeverity?: { critical?: number; high?: number; medium?: number; low?: number }
}

function sevChipClass(sev: string): string {
  switch ((sev || '').toLowerCase()) {
    case 'critical':
    case 'fatal':
    case 'panic':
      return 'bg-sev-crit/15 text-sev-crit border border-sev-crit/30'
    case 'high':
    case 'error':
      return 'bg-sev-high/15 text-sev-high border border-sev-high/30'
    case 'medium':
    case 'warn':
    case 'warning':
      return 'bg-sev-warn/15 text-sev-warn border border-sev-warn/30'
    default:
      return 'bg-sev-info/15 text-sev-info border border-sev-info/30'
  }
}

function timeAgo(iso?: string): string {
  if (!iso) return '—'
  const s = Math.max(0, Math.floor((Date.now() - new Date(iso).getTime()) / 1000))
  if (s < 60) return `${s}s ago`
  if (s < 3600) return `${Math.floor(s / 60)}m ago`
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`
  return `${Math.floor(s / 86400)}d ago`
}

export default function HealthHubPage() {
  const router = useRouter()
  const searchParams = useSearchParams()
  const initialTab = (searchParams.get('tab') as TabKey) || 'triage'
  const [activeTab, setActiveTab] = useState<TabKey>(
    ['triage', 'incidents', 'errors', 'security'].includes(initialTab) ? initialTab : 'triage'
  )
  const [signalFilter, setSignalFilter] = useState<SignalFilter>('all')
  const [incidentStatus, setIncidentStatus] = useState('open')
  const [secFilter, setSecFilter] = useState('')
  const [loading, setLoading] = useState(true)

  const [health, setHealth] = useState<HealthReport | null>(null)
  const [incidents, setIncidents] = useState<Incident[]>([])
  const [errors, setErrors] = useState<ErrorGroup[]>([])
  const [chErrors, setChErrors] = useState<{ namespace: string; reason: string; fingerprint: string; cnt: number | string }[]>([])
  const [anomalies, setAnomalies] = useState<Anomaly[]>([])
  const [secFindings, setSecFindings] = useState<SecurityFinding[]>([])
  const [secSummary, setSecSummary] = useState<SecuritySummary | null>(null)

  useEffect(() => {
    const t = searchParams.get('tab') as TabKey
    if (t && ['triage', 'incidents', 'errors', 'security'].includes(t)) {
      setActiveTab(t)
    }
  }, [searchParams])

  const selectTab = (tab: TabKey) => {
    setActiveTab(tab)
    router.replace(`/health?tab=${tab}`, { scroll: false })
  }

  const fetchAll = useCallback(async () => {
    setLoading(true)
    const [h, inc, err, anom, secF, secS, chErr] = await Promise.allSettled([
      apiFetch<HealthReport>('/api/v1/health'),
      apiFetch<{ incidents?: Incident[] | null }>(`/api/v1/incidents${incidentStatus ? `?status=${incidentStatus}` : ''}`),
      apiFetch<{ groups?: ErrorGroup[] | null }>('/api/v1/errors/groups?sort=rate5m&limit=100'),
      apiFetch<{ anomalies?: Anomaly[] | null }>('/api/v1/anomalies'),
      apiFetch<{ findings?: SecurityFinding[] | null }>('/api/v1/security/findings'),
      apiFetch<SecuritySummary>('/api/v1/security/summary'),
      apiFetch<{ rows?: { namespace: string; reason: string; fingerprint: string; cnt: number | string }[] | null }>('/api/v1/storage/errors'),
    ])
    if (h.status === 'fulfilled') setHealth(h.value)
    if (inc.status === 'fulfilled') setIncidents(inc.value?.incidents ?? [])
    if (err.status === 'fulfilled') setErrors(err.value?.groups ?? [])
    if (anom.status === 'fulfilled') setAnomalies(anom.value?.anomalies ?? [])
    if (secF.status === 'fulfilled') setSecFindings(secF.value?.findings ?? [])
    if (secS.status === 'fulfilled') setSecSummary(secS.value)
    if (chErr.status === 'fulfilled') setChErrors(chErr.value?.rows ?? [])
    else setChErrors([])
    setLoading(false)
  }, [incidentStatus])

  useEffect(() => { fetchAll() }, [fetchAll])

  const openIncidents = incidents.filter(i => i.status !== 'resolved').length
  const totalIssues = (health?.topIssues ?? []).length + anomalies.length
  const rateSpikes = errors.filter(e => (e.rate?.count5m ?? 0) > 0).length
  const critSec = secSummary?.bySeverity?.critical ?? 0
  const highSec = secSummary?.bySeverity?.high ?? 0
  const score = health?.scores?.overall ?? null

  const unifiedSignals = useMemo(() => {
    const items: {
      id: string
      kind: 'pods' | 'anomalies' | 'events'
      severity: string
      title: string
      meta: string
      href: string
    }[] = []

    for (const issue of health?.topIssues ?? []) {
      const cat = (issue.category || '').toLowerCase()
      const kind: 'pods' | 'events' = cat.includes('pod') || cat.includes('reliability') ? 'pods' : 'events'
      items.push({
        id: `issue-${issue.id}`,
        kind,
        severity: issue.severity || 'medium',
        title: issue.title,
        meta: `${issue.category} · ${(issue.affectedResources ?? []).slice(0, 2).join(', ') || 'cluster-wide'}`,
        href: '/issues',
      })
    }
    for (const a of anomalies) {
      items.push({
        id: `anom-${a.id}`,
        kind: 'anomalies',
        severity: a.severity || 'medium',
        title: `Anomaly: ${a.metric} (${a.namespace}/${a.service})`,
        meta: `z-score ${a.score.toFixed(2)} · observed ${a.observed.toFixed(1)} vs expected ${a.expected.toFixed(1)}`,
        href: '/anomalies',
      })
    }
    return signalFilter === 'all' ? items : items.filter(i => i.kind === signalFilter)
  }, [health, anomalies, signalFilter])

  const filteredSec = useMemo(() => {
    if (!secFilter) return secFindings
    return secFindings.filter(f => (f.severity || '').toLowerCase() === secFilter)
  }, [secFindings, secFilter])

  const tabs: { key: TabKey; label: string; count: number; icon: React.ReactNode }[] = [
    { key: 'triage', label: 'Triage & Issues', count: totalIssues, icon: <AlertTriangle className="w-4 h-4" /> },
    { key: 'incidents', label: 'Incidents & RCA', count: incidents.length, icon: <Zap className="w-4 h-4" /> },
    { key: 'errors', label: 'Error Groups', count: errors.length, icon: <Bug className="w-4 h-4" /> },
    { key: 'security', label: 'Security', count: secSummary?.totalFindings ?? secFindings.length, icon: <Shield className="w-4 h-4" /> },
  ]

  return (
    <div className="max-w-[1600px] mx-auto px-4 sm:px-6 py-6">
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-4 mb-5">
        <div>
          <h1 className="text-2xl font-semibold text-cluster-text">Health &amp; Issues</h1>
          <p className="text-sm text-cluster-muted mt-1">
            Unified triage signals, anomalies, correlated incidents with RCA, error fingerprints, and CIS security posture.
          </p>
        </div>
        <button
          onClick={fetchAll}
          className="inline-flex items-center gap-2 px-3 py-1.5 text-sm glass-panel border border-cluster-border hover:bg-cluster-border/40 rounded-lg text-cluster-text transition-colors"
        >
          <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          Refresh
        </button>
      </div>

      {/* KPI Strip */}
      <div className="grid grid-cols-2 lg:grid-cols-5 gap-3 mb-5">
        <KpiCard
          label="Health Score"
          value={score !== null ? String(Math.round(score)) : '—'}
          sub={health?.clusterId ? `Cluster · ${health.clusterId}` : 'Live cluster'}
          tone={score === null ? 'text-cluster-muted' : score >= 80 ? 'text-sev-ok' : score >= 60 ? 'text-sev-warn' : 'text-sev-crit'}
        />
        <KpiCard
          label="Open Incidents"
          value={String(openIncidents)}
          sub={`${incidents.filter(i => i.rcaReport).length} with RCA`}
          tone={openIncidents > 0 ? 'text-sev-crit' : 'text-sev-ok'}
        />
        <KpiCard
          label="Error Groups"
          value={String(errors.length)}
          sub={`${rateSpikes} active (5m)`}
          tone="text-cluster-text"
        />
        <KpiCard
          label="Anomalies"
          value={String(anomalies.length)}
          sub="z-score detector"
          tone={anomalies.length > 0 ? 'text-sev-high' : 'text-cluster-muted'}
        />
        <KpiCard
          label="CIS Security"
          value={String(secSummary?.totalFindings ?? secFindings.length)}
          sub={`${critSec} critical · ${highSec} high`}
          tone={critSec > 0 ? 'text-sev-crit' : 'text-cluster-text'}
        />
      </div>

      {/* Tab Bar */}
      <div className="flex items-center gap-1 border-b border-cluster-border mb-5 overflow-x-auto" role="tablist">
        {tabs.map(tab => {
          const active = activeTab === tab.key
          return (
            <button
              key={tab.key}
              role="tab"
              aria-selected={active}
              onClick={() => selectTab(tab.key)}
              className={`inline-flex items-center gap-2 px-4 py-2.5 text-sm font-medium border-b-2 transition-colors whitespace-nowrap ${
                active
                  ? 'border-accent text-accent font-semibold'
                  : 'border-transparent text-cluster-muted hover:text-cluster-text'
              }`}
            >
              {tab.icon}
              {tab.label}
              <span className={`font-mono text-xs px-1.5 py-0.5 rounded-full tabular-nums ${
                active ? 'bg-accent/15 text-accent' : 'bg-cluster-border/60 text-cluster-muted'
              }`}>
                {tab.count}
              </span>
            </button>
          )
        })}
      </div>

      {loading && (
        <div className="flex justify-center py-12">
          <Loader2 className="w-6 h-6 animate-spin text-accent" />
        </div>
      )}

      {/* Tab 1: Triage & Issues (merges Issues + Triage + Anomalies) */}
      {!loading && activeTab === 'triage' && (
        <div className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap gap-2">
              {([
                ['all', `All Signals (${(health?.topIssues ?? []).length + anomalies.length})`],
                ['pods', 'Pod & Reliability'],
                ['anomalies', `Anomalies (${anomalies.length})`],
                ['events', 'Events & Config'],
              ] as [SignalFilter, string][]).map(([key, label]) => (
                <button
                  key={key}
                  onClick={() => setSignalFilter(key)}
                  className={`px-3 py-1.5 rounded-full text-xs font-medium border transition-colors ${
                    signalFilter === key
                      ? 'bg-accent border-accent text-white'
                      : 'glass-panel border-cluster-border text-cluster-muted hover:text-cluster-text'
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
          </div>

          {unifiedSignals.length === 0 ? (
            <div className="glass-panel border border-cluster-border rounded-xl p-10 text-center text-sm text-cluster-muted">
              No active signals matching this filter.
            </div>
          ) : (
            <div className="glass-panel border border-cluster-border rounded-xl divide-y divide-cluster-border/60">
              {unifiedSignals.map(sig => (
                <Link
                  key={sig.id}
                  href={sig.href}
                  className="flex items-center justify-between gap-4 px-4 py-3.5 hover:bg-cluster-border/25 transition-colors"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 mb-1">
                      <span className={`px-2 py-0.5 text-[11px] font-semibold uppercase rounded-full ${sevChipClass(sig.severity)}`}>
                        {sig.severity}
                      </span>
                      <span className="text-sm font-medium text-cluster-text truncate">{sig.title}</span>
                    </div>
                    <p className="text-xs text-cluster-muted truncate">{sig.meta}</p>
                  </div>
                  <ChevronRight className="w-4 h-4 text-cluster-muted shrink-0" />
                </Link>
              ))}
            </div>
          )}
        </div>
      )}

      {/* Tab 2: Incidents & RCA */}
      {!loading && activeTab === 'incidents' && (
        <div className="space-y-4">
          <div className="flex items-center justify-between gap-3">
            <select
              value={incidentStatus}
              onChange={e => setIncidentStatus(e.target.value)}
              className="bg-cluster-card border border-cluster-border rounded-lg px-3 py-1.5 text-sm text-cluster-text"
            >
              <option value="">All statuses</option>
              <option value="open">Open</option>
              <option value="investigating">Investigating</option>
              <option value="resolved">Resolved</option>
            </select>
          </div>
          {incidents.length === 0 ? (
            <div className="glass-panel border border-cluster-border rounded-xl p-10 text-center text-sm text-cluster-muted">
              No incidents for the selected status.
            </div>
          ) : (
            <div className="glass-panel border border-cluster-border rounded-xl divide-y divide-cluster-border/60">
              {incidents.map(inc => (
                <Link
                  key={inc.id}
                  href={`/incidents/${inc.id}`}
                  className="flex items-start justify-between gap-4 px-4 py-3.5 hover:bg-cluster-border/25 transition-colors"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 mb-1">
                      <span className="font-mono text-xs font-semibold text-cluster-text">INC-{inc.id}</span>
                      <span className={`px-2 py-0.5 text-[11px] font-semibold uppercase rounded-full ${sevChipClass(inc.severity)}`}>
                        {inc.severity}
                      </span>
                      <span className="px-2 py-0.5 text-[11px] rounded-full bg-cluster-border/60 text-cluster-muted">
                        {inc.status}
                      </span>
                      {inc.rcaReport && (
                        <span className="inline-flex items-center gap-1 text-[11px] font-medium text-accent">
                          <Zap className="w-3 h-3" /> RCA Ready
                        </span>
                      )}
                    </div>
                    <p className="text-sm text-cluster-text truncate">{inc.summary || 'Correlated incident'}</p>
                    <p className="text-xs text-cluster-muted mt-0.5 flex items-center gap-2">
                      <Clock className="w-3 h-3" /> {timeAgo(inc.detectedAt)}
                      <span>·</span>
                      {(inc.signals ?? []).length} signals
                      {(inc.affected ?? []).length > 0 && (
                        <>
                          <span>·</span>
                          <span className="font-mono truncate">{(inc.affected ?? []).join(', ')}</span>
                        </>
                      )}
                    </p>
                  </div>
                  <ChevronRight className="w-4 h-4 text-cluster-muted shrink-0 mt-1" />
                </Link>
              ))}
            </div>
          )}
        </div>
      )}

      {/* Tab 3: Error Groups */}
      {!loading && activeTab === 'errors' && (
        <div className="space-y-4">
          {errors.length === 0 ? (
            <div className="glass-panel border border-cluster-border rounded-xl p-10 text-center text-sm text-cluster-muted">
              No error groups recorded.
            </div>
          ) : (
            <div className="glass-panel border border-cluster-border rounded-xl divide-y divide-cluster-border/60">
              {errors.map(g => (
                <Link
                  key={g.id}
                  href={`/errors/${g.id}`}
                  className="flex items-center justify-between gap-4 px-4 py-3.5 hover:bg-cluster-border/25 transition-colors"
                >
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 mb-1">
                      <span className={`px-2 py-0.5 text-[11px] font-semibold uppercase rounded-full ${sevChipClass(g.level)}`}>
                        {g.level || g.reason}
                      </span>
                      <span className="text-sm font-medium text-cluster-text truncate">{g.title}</span>
                    </div>
                    <p className="text-xs text-cluster-muted font-mono truncate">
                      {g.namespace}/{g.service} · {g.reason} · last {timeAgo(g.lastSeen)}
                    </p>
                  </div>
                  <div className="text-right shrink-0">
                    <div className="font-mono text-sm font-semibold text-cluster-text tabular-nums">{g.count}</div>
                    <div className="text-[11px] text-cluster-muted font-mono tabular-nums">
                      {g.rate?.count5m ?? 0}/5m
                    </div>
                  </div>
                </Link>
              ))}
            </div>
          )}

          {chErrors.length > 0 && (
            <div className="glass-panel border border-cluster-border rounded-xl overflow-hidden">
              <div className="px-4 py-2.5 border-b border-cluster-border/60 flex items-center justify-between">
                <h3 className="text-xs font-semibold uppercase tracking-wide text-cluster-muted">
                  ClickHouse Historical Error Counts
                </h3>
                <span className="text-[11px] font-mono text-cluster-muted tabular-nums">
                  {chErrors.length} groups
                </span>
              </div>
              <div className="divide-y divide-cluster-border/60">
                {chErrors.slice(0, 20).map(row => (
                  <div
                    key={`${row.namespace}-${row.reason}-${row.fingerprint}`}
                    className="flex items-center justify-between gap-4 px-4 py-2.5 text-xs"
                  >
                    <div className="min-w-0 font-mono text-cluster-muted truncate">
                      <span className="text-cluster-text">{row.namespace}</span> · {row.reason} · {row.fingerprint}
                    </div>
                    <span className="font-mono font-semibold text-cluster-text tabular-nums shrink-0">
                      {row.cnt}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          )}
        </div>
      )}

      {/* Tab 4: Security */}
      {!loading && activeTab === 'security' && (
        <div className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap gap-2">
              {['', 'critical', 'high', 'medium', 'low'].map(sev => (
                <button
                  key={sev || 'all'}
                  onClick={() => setSecFilter(sev)}
                  className={`px-3 py-1.5 rounded-full text-xs font-medium border capitalize transition-colors ${
                    secFilter === sev
                      ? 'bg-accent border-accent text-white'
                      : 'glass-panel border-cluster-border text-cluster-muted hover:text-cluster-text'
                  }`}
                >
                  {sev || 'All severities'}
                </button>
              ))}
            </div>
          </div>
          {filteredSec.length === 0 ? (
            <div className="glass-panel border border-cluster-border rounded-xl p-10 text-center text-sm text-cluster-muted">
              No security findings matching this filter.
            </div>
          ) : (
            <div className="glass-panel border border-cluster-border rounded-xl divide-y divide-cluster-border/60">
              {filteredSec.map(f => (
                <div key={f.id} className="flex items-start justify-between gap-4 px-4 py-3.5">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 mb-1">
                      <span className={`px-2 py-0.5 text-[11px] font-semibold uppercase rounded-full ${sevChipClass(f.severity)}`}>
                        {f.severity}
                      </span>
                      {f.cisControl && (
                        <span className="font-mono text-[11px] px-1.5 py-0.5 rounded bg-cluster-border/60 text-cluster-muted">
                          CIS {f.cisControl}
                        </span>
                      )}
                      <span className="text-sm font-medium text-cluster-text truncate">{f.title}</span>
                    </div>
                    <p className="text-xs text-cluster-muted truncate">
                      {f.category} · {(f.affectedResources ?? []).length} affected resource(s)
                    </p>
                  </div>
                  <AlertCircle className="w-4 h-4 text-cluster-muted shrink-0 mt-1" />
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  )
}

function KpiCard({ label, value, sub, tone }: { label: string; value: string; sub: string; tone: string }) {
  return (
    <div className="glass-panel border border-cluster-border rounded-xl p-4">
      <div className="text-[11px] font-semibold uppercase tracking-wide text-cluster-muted">{label}</div>
      <div className={`font-mono text-2xl font-semibold tabular-nums mt-1 ${tone}`}>{value}</div>
      <div className="text-xs text-cluster-muted mt-0.5 truncate">{sub}</div>
    </div>
  )
}
