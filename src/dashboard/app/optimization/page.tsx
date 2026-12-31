'use client'

import { useEffect, useState, useCallback } from 'react'
import Link from 'next/link'
import { apiFetch, getApiUrl } from '@/lib/api'
import {
  RefreshCw, Loader2, DollarSign, TrendingDown, Cpu,
  Gauge, Copy, Check, CheckCircle, XCircle, Play, AlertTriangle, Server, Activity, ArrowRight,
  ChevronDown, ChevronRight
} from 'lucide-react'
import { CostBreakdownPanel } from '@/components/CostBreakdownPanel'

interface Recommendation {
  id: number
  type: string
  severity: string
  confidence: number
  target: { kind: string; namespace: string; name: string; container?: string }
  currentState: Record<string, any>
  suggestedState: Record<string, any>
  rationale: string
  estimatedSavingsMonthly: number
  status: string
  yamlPatch: string
  createdAt: string
}

interface Summary {
  totalRecommendations: number
  openRecommendations: number
  totalSavingsMonthly: number
  byType: Record<string, number>
  availableOptimizers: string[]
}

const TYPE_LABELS: Record<string, { label: string; icon: React.ReactNode }> = {
  rightsizing: { label: 'Right-Sizing', icon: <Cpu className="w-4 h-4" /> },
  hpa: { label: 'HPA Tuning', icon: <Gauge className="w-4 h-4" /> },
  cluster: { label: 'Cluster Bin-Packing', icon: <Server className="w-4 h-4" /> },
  coredns: { label: 'CoreDNS Tuning', icon: <Activity className="w-4 h-4" /> },
  gc: { label: 'Runtime GC', icon: <TrendingDown className="w-4 h-4" /> },
}

export default function OptimizationPage() {
  const [recs, setRecs] = useState<Recommendation[]>([])
  const [summary, setSummary] = useState<Summary | null>(null)
  const [loading, setLoading] = useState(true)
  const [typeFilter, setTypeFilter] = useState('')
  const [copiedId, setCopiedId] = useState<number | null>(null)
  const [expandedGroup, setExpandedGroup] = useState<string | null>(null)
  const [expandedRecId, setExpandedRecId] = useState<number | null>(null)
  const [fetchError, setFetchError] = useState<string | null>(null)

  const fetchData = useCallback(async () => {
    setLoading(true)
    setFetchError(null)
    try {
      const params = typeFilter ? `?type=${typeFilter}&status=open` : '?status=open'
      const [r, s] = await Promise.all([
        apiFetch<{ recommendations: Recommendation[] }>(`/api/v1/recommendations${params}`),
        apiFetch<Summary>('/api/v1/recommendations/summary'),
      ])
      setRecs(r.recommendations || [])
      setSummary(s)
    } catch (e: unknown) {
      setFetchError(e instanceof Error ? e.message : 'Failed to load optimization recommendations')
    }
    finally { setLoading(false) }
  }, [typeFilter])

  useEffect(() => { fetchData() }, [fetchData])

  const runOptimizer = async (type?: string) => {
    const params = type ? `?type=${type}` : ''
    await fetch(`${getApiUrl()}/api/v1/recommendations/run${params}`, { method: 'POST' })
    fetchData()
  }

  const updateStatus = async (id: number, status: string) => {
    await fetch(`${getApiUrl()}/api/v1/recommendations/${id}/status`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ status }),
    })
    setRecs(prev => prev.filter(r => r.id !== id))
  }

  const copyYaml = (id: number, yaml: string) => {
    navigator.clipboard.writeText(yaml)
    setCopiedId(id)
    setTimeout(() => setCopiedId(null), 2000)
  }

  const groupedRecs = recs.reduce<Record<string, Recommendation[]>>((acc, rec) => {
    const key = rec.type || 'other'
    if (!acc[key]) acc[key] = []
    acc[key].push(rec)
    return acc
  }, {})

  const orderedGroups = Object.entries(groupedRecs).sort((a, b) => {
    const savA = a[1].reduce((s, r) => s + (r.estimatedSavingsMonthly || 0), 0)
    const savB = b[1].reduce((s, r) => s + (r.estimatedSavingsMonthly || 0), 0)
    if (savB !== savA) return savB - savA
    return b[1].length - a[1].length
  })

  return (
    <div className="max-w-[1600px] mx-auto px-4 sm:px-6 py-6">
      <div className="flex items-center justify-between mb-6">
        <h1 className="text-2xl font-semibold text-cluster-text">Optimization</h1>
        <div className="flex items-center gap-3">
          <select value={typeFilter} onChange={e => setTypeFilter(e.target.value)}
            className="bg-cluster-card border border-cluster-border rounded-lg px-3 py-1.5 text-sm text-cluster-text">
            <option value="">All types</option>
            {Object.entries(TYPE_LABELS).map(([k, v]) => <option key={k} value={k}>{v.label}</option>)}
          </select>
          <button onClick={() => runOptimizer(typeFilter || undefined)}
            className="btn-primary flex items-center gap-1.5 px-3 py-1.5 text-sm">
            <Play className="w-3.5 h-3.5" /> Run Analysis
          </button>
          <button onClick={fetchData}
            className="flex items-center gap-2 px-3 py-1.5 text-sm glass-panel border border-cluster-border hover:bg-cluster-border/40 rounded-lg text-cluster-text">
            <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} />
          </button>
        </div>
      </div>

      {fetchError && (
        <div className="mb-6 glass-panel border border-sev-crit/30 bg-sev-crit/10 rounded-xl p-4 text-sm text-sev-crit">
          {fetchError}
        </div>
      )}

      {/* Prometheus required banner */}
      {!loading && summary && summary.totalRecommendations === 0 && (
        <div className="mb-6 glass-panel border border-sev-warn/30 bg-sev-warn/10 rounded-xl p-4 flex flex-wrap items-center justify-between gap-4">
          <div className="flex items-start gap-3">
            <AlertTriangle className="w-5 h-5 text-sev-warn shrink-0 mt-0.5" />
            <div>
              <p className="text-sm font-medium text-cluster-text">
                Prometheus / VictoriaMetrics is required for optimizers to run
              </p>
              <p className="text-xs text-cluster-muted mt-0.5">
                All 5 optimizers (rightsizing, HPA, cluster bin-packing, CoreDNS, and GC) read cluster metrics from Prometheus. Configure your endpoint in Settings to generate recommendations.
              </p>
            </div>
          </div>
          <Link
            href="/settings#telemetry"
            className="btn-primary inline-flex items-center gap-1.5 text-sm whitespace-nowrap"
          >
            Configure Prometheus <ArrowRight className="w-4 h-4" />
          </Link>
        </div>
      )}

      {/* Summary cards */}
      {summary && (
        <div className="grid grid-cols-1 md:grid-cols-3 gap-4 mb-6">
          <div className="p-4 glass-panel border border-cluster-border rounded-xl">
            <div className="flex items-center gap-1.5 text-xs text-cluster-muted mb-1">
              <TrendingDown className="w-4 h-4 text-sev-ok" /> Open Recommendations
            </div>
            <div className="text-2xl font-bold text-cluster-text num">{summary.openRecommendations}</div>
          </div>
          <div className="p-4 glass-panel bg-sev-ok/10 border border-sev-ok/30 rounded-xl">
            <div className="flex items-center gap-1.5 text-xs text-cluster-muted mb-1">
              <DollarSign className="w-4 h-4 text-sev-ok" />
              {summary.totalSavingsMonthly > 0 ? 'Est. Cloud-Eq. Savings' : 'Billing Mode'}
            </div>
            <div className="text-2xl font-bold text-sev-ok num">
              {summary.totalSavingsMonthly > 0 ? `$${summary.totalSavingsMonthly.toFixed(0)}/mo` : 'Resource-Only'}
            </div>
            {summary.totalSavingsMonthly === 0 && (
              <div className="text-[11px] text-cluster-muted mt-0.5">No cloud billing connected (local/on-prem)</div>
            )}
          </div>
          <div className="p-4 glass-panel border border-cluster-border rounded-xl">
            <div className="flex items-center gap-1.5 text-xs text-cluster-muted mb-1">
              By Type
            </div>
            <div className="flex flex-wrap gap-3 text-sm">
              {Object.entries(summary.byType || {}).map(([k, v]) => (
                <span key={k} className="text-cluster-muted">{TYPE_LABELS[k]?.label || k}: <span className="font-medium text-cluster-text num">{v}</span></span>
              ))}
            </div>
          </div>
        </div>
      )}

      {loading && <div className="flex justify-center py-12"><Loader2 className="w-6 h-6 animate-spin text-accent" /></div>}

      {!loading && recs.length === 0 && (
        <div className="glass-panel border border-cluster-border rounded-xl text-center py-12 text-cluster-muted">
          No open recommendations. Click &quot;Run Analysis&quot; to scan for optimization opportunities.
        </div>
      )}

      {!loading && recs.length > 0 && (
        <div className="space-y-4">
          {orderedGroups.map(([groupType, items]) => {
            const isOpen = expandedGroup === groupType || typeFilter !== ''
            const totalGroupSavings = items.reduce((s, r) => s + (r.estimatedSavingsMonthly || 0), 0)
            const highCount = items.filter(r => r.severity === 'high').length
            const medCount = items.filter(r => r.severity === 'medium').length
            const lowCount = items.length - highCount - medCount
            const meta = TYPE_LABELS[groupType] || { label: groupType, icon: <Cpu className="w-4 h-4" /> }

            return (
              <div key={groupType} className="glass-panel border border-cluster-border rounded-xl overflow-hidden">
                <button
                  type="button"
                  onClick={() => setExpandedGroup(isOpen && typeFilter === '' ? null : groupType)}
                  className="w-full px-5 py-4 flex flex-wrap items-center justify-between gap-4 hover:bg-cluster-border/20 transition-colors text-left"
                >
                  <div className="flex items-center gap-3">
                    {isOpen ? <ChevronDown className="w-4 h-4 text-cluster-muted" /> : <ChevronRight className="w-4 h-4 text-cluster-muted" />}
                    <span className="p-2 rounded-lg bg-accent/10 text-accent border border-accent/20">{meta.icon}</span>
                    <div>
                      <div className="text-base font-semibold text-cluster-text">{meta.label}</div>
                      <div className="text-xs text-cluster-muted">
                        <span className="num font-medium text-cluster-text">{items.length}</span> {items.length === 1 ? 'recommendation' : 'recommendations'}
                        {highCount > 0 && <span className="ml-2 text-sev-high num">{highCount} high</span>}
                        {medCount > 0 && <span className="ml-2 text-sev-warn num">{medCount} medium</span>}
                        {lowCount > 0 && <span className="ml-2 text-cluster-muted num">{lowCount} low</span>}
                      </div>
                    </div>
                  </div>
                  <div className="flex items-center gap-3">
                    {totalGroupSavings > 0 && (
                      <span className="px-2.5 py-1 rounded-lg bg-sev-ok/10 border border-sev-ok/30 text-sm font-medium text-sev-ok num">
                        -${totalGroupSavings.toFixed(0)}/mo
                      </span>
                    )}
                    <span className="text-xs text-cluster-muted">{isOpen ? 'Hide items' : 'View items'}</span>
                  </div>
                </button>

                {isOpen && (
                  <div className="border-t border-cluster-border overflow-x-auto">
                    <table className="w-full text-sm">
                      <thead className="bg-cluster-bg/60 border-b border-cluster-border text-xs text-cluster-muted">
                        <tr>
                          <th className="text-left px-4 py-2.5 font-medium">Target</th>
                          <th className="text-left px-4 py-2.5 font-medium">Severity</th>
                          <th className="text-left px-4 py-2.5 font-medium">Confidence</th>
                          <th className="text-right px-4 py-2.5 font-medium">Savings</th>
                          <th className="text-left px-4 py-2.5 font-medium">Summary</th>
                          <th className="text-right px-4 py-2.5 font-medium">Actions</th>
                        </tr>
                      </thead>
                      <tbody className="divide-y divide-cluster-border/60">
                        {items.map(rec => {
                          const detailOpen = expandedRecId === rec.id
                          return (
                            <>
                              <tr key={rec.id} className="hover:bg-cluster-border/15 transition-colors">
                                <td className="px-4 py-3 font-mono text-xs text-cluster-text whitespace-nowrap">
                                  <button
                                    type="button"
                                    onClick={() => setExpandedRecId(detailOpen ? null : rec.id)}
                                    className="flex items-center gap-1.5 hover:text-accent text-left"
                                  >
                                    {detailOpen ? <ChevronDown className="w-3.5 h-3.5 shrink-0" /> : <ChevronRight className="w-3.5 h-3.5 shrink-0" />}
                                    <span>{rec.target.namespace}/{rec.target.name}{rec.target.container ? ` (${rec.target.container})` : ''}</span>
                                  </button>
                                </td>
                                <td className="px-4 py-3">
                                  <span className={`px-1.5 py-0.5 text-xs rounded border ${
                                    rec.severity === 'high' ? 'bg-sev-high/15 text-sev-high border-sev-high/30' :
                                    rec.severity === 'medium' ? 'bg-sev-warn/15 text-sev-warn border-sev-warn/30' :
                                    'bg-cluster-border/50 text-cluster-muted border-cluster-border'
                                  }`}>{rec.severity}</span>
                                </td>
                                <td className="px-4 py-3 text-xs text-cluster-muted num">
                                  {Number.isFinite(rec.confidence) ? `${(rec.confidence * 100).toFixed(0)}%` : '—'}
                                </td>
                                <td className="px-4 py-3 text-right text-xs font-medium text-sev-ok num whitespace-nowrap">
                                  {rec.estimatedSavingsMonthly > 0 ? `-$${rec.estimatedSavingsMonthly.toFixed(0)}/mo` : '—'}
                                </td>
                                <td className="px-4 py-3 text-xs text-cluster-text/90 max-w-md truncate">
                                  {rec.rationale}
                                </td>
                                <td className="px-4 py-3 text-right whitespace-nowrap">
                                  <div className="inline-flex items-center gap-1">
                                    <button onClick={() => updateStatus(rec.id, 'accepted')}
                                      className="p-1.5 text-sev-ok hover:bg-sev-ok/15 rounded-lg transition-colors" aria-label="Accept">
                                      <CheckCircle className="w-4 h-4" />
                                    </button>
                                    <button onClick={() => updateStatus(rec.id, 'dismissed')}
                                      className="p-1.5 text-cluster-muted hover:bg-cluster-border/50 rounded-lg transition-colors" aria-label="Dismiss">
                                      <XCircle className="w-4 h-4" />
                                    </button>
                                  </div>
                                </td>
                              </tr>
                              {detailOpen && (
                                <tr key={`${rec.id}-detail`} className="bg-cluster-bg/40">
                                  <td colSpan={6} className="px-5 py-4 space-y-3">
                                    <p className="text-sm text-cluster-text/90">{rec.rationale}</p>
                                    <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                                      <div className="p-3 bg-cluster-bg/60 border border-cluster-border/60 rounded-lg">
                                        <div className="text-xs text-cluster-muted font-medium mb-1">Current</div>
                                        {Object.entries(rec.currentState || {}).map(([k, v]) => (
                                          <div key={k} className="text-xs"><span className="text-cluster-muted">{k}: </span><span className="text-cluster-text font-mono">{String(v)}</span></div>
                                        ))}
                                      </div>
                                      <div className="p-3 bg-sev-ok/10 border border-sev-ok/25 rounded-lg">
                                        <div className="text-xs text-sev-ok font-medium mb-1">Suggested</div>
                                        {Object.entries(rec.suggestedState || {}).map(([k, v]) => (
                                          <div key={k} className="text-xs"><span className="text-cluster-muted">{k}: </span><span className="text-sev-ok font-mono font-medium">{String(v)}</span></div>
                                        ))}
                                      </div>
                                    </div>
                                    {rec.yamlPatch && (
                                      <div className="relative">
                                        <button onClick={() => copyYaml(rec.id, rec.yamlPatch)}
                                          className="absolute top-2 right-2 flex items-center gap-1 px-2 py-0.5 text-xs bg-cluster-border/70 hover:bg-cluster-border rounded text-cluster-text z-10">
                                          {copiedId === rec.id ? <Check className="w-3 h-3 text-sev-ok" /> : <Copy className="w-3 h-3" />}
                                          {copiedId === rec.id ? 'Copied' : 'Copy'}
                                        </button>
                                        <pre className="text-xs font-mono text-cluster-text bg-cluster-bg/70 border border-cluster-border rounded-lg p-3 overflow-auto max-h-40">
                                          {rec.yamlPatch}
                                        </pre>
                                      </div>
                                    )}
                                  </td>
                                </tr>
                              )}
                            </>
                          )
                        })}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}

      <CostBreakdownPanel />
    </div>
  )
}
