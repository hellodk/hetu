'use client'

import { useEffect, useState, useCallback } from 'react'
import Link from 'next/link'
import { apiFetch } from '@/lib/api'
import { RefreshCw, Loader2, AlertCircle, AlertTriangle, Clock, CheckCircle, Zap } from 'lucide-react'

interface Incident {
  id: number
  severity: string
  status: string
  detectedAt: string
  resolvedAt?: string
  affected: string[]
  summary: string
  signals: { kind: string }[]
  rcaReport?: { summary: string }
}

export default function IncidentsPage() {
  const [incidents, setIncidents] = useState<Incident[]>([])
  const [loading, setLoading] = useState(true)
  const [statusFilter, setStatusFilter] = useState('open')

  const fetch_ = useCallback(async () => {
    setLoading(true)
    try {
      const params = statusFilter ? `?status=${statusFilter}` : ''
      const data = await apiFetch<{ incidents: Incident[] }>(`/api/v1/incidents${params}`)
      setIncidents(data.incidents || [])
    } catch { setIncidents([]) }
    finally { setLoading(false) }
  }, [statusFilter])

  useEffect(() => { fetch_() }, [fetch_])

  const sevIcon = (sev: string) => {
    if (sev === 'critical') return <AlertCircle className="w-4 h-4 text-sev-crit" />
    if (sev === 'high') return <AlertTriangle className="w-4 h-4 text-sev-high" />
    return <AlertTriangle className="w-4 h-4 text-sev-warn" />
  }

  const statusBadge = (s: string) => {
    const styles: Record<string, string> = {
      open:          'bg-sev-crit/15 text-sev-crit border border-sev-crit/30',
      investigating: 'bg-sev-info/15 text-sev-info border border-sev-info/30',
      resolved:      'bg-sev-ok/15 text-sev-ok border border-sev-ok/30',
      dismissed:     'bg-cluster-border/50 text-cluster-muted border border-cluster-border',
    }
    return <span className={`px-1.5 py-0.5 text-xs rounded ${styles[s] ?? styles.open}`}>{s}</span>
  }

  const timeSince = (iso: string) => {
    const ms = Date.now() - new Date(iso).getTime()
    if (ms < 60000) return `${Math.floor(ms / 1000)}s`
    if (ms < 3600000) return `${Math.floor(ms / 60000)}m`
    if (ms < 86400000) return `${Math.floor(ms / 3600000)}h`
    return `${Math.floor(ms / 86400000)}d`
  }

  return (
    <div className="max-w-[1600px] mx-auto px-4 sm:px-6 py-6">
      <div className="flex items-center justify-between mb-6">
        <h1 className="text-2xl font-semibold text-cluster-text">Incidents &amp; RCA</h1>
        <div className="flex items-center gap-3">
          <select value={statusFilter} onChange={e => setStatusFilter(e.target.value)}
            className="bg-cluster-card border border-cluster-border rounded-lg px-3 py-1.5 text-sm text-cluster-text">
            <option value="">All</option>
            <option value="open">Open</option>
            <option value="investigating">Investigating</option>
            <option value="resolved">Resolved</option>
          </select>
          <button onClick={fetch_} className="flex items-center gap-2 px-3 py-1.5 text-sm glass-panel border border-cluster-border hover:bg-cluster-border/40 rounded-lg text-cluster-text">
            <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} /> Refresh
          </button>
        </div>
      </div>

      {loading && <div className="flex justify-center py-12"><Loader2 className="w-6 h-6 animate-spin text-accent" /></div>}

      {!loading && incidents.length === 0 && (
        <div className="glass-panel border border-cluster-border rounded-xl text-center py-12 text-cluster-muted">
          No incidents detected. Incidents are created automatically when the correlator clusters related error signals.
        </div>
      )}

      {!loading && incidents.length > 0 && (
        <div className="space-y-2">
          {incidents.map(inc => (
            <Link key={inc.id} href={`/incidents/${inc.id}`}
              className="block p-4 glass-panel border border-cluster-border rounded-xl card-hover transition-colors">
              <div className="flex items-start gap-3">
                {sevIcon(inc.severity)}
                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2 mb-1">
                    <span className="text-sm font-medium text-cluster-text num">INC-{inc.id}</span>
                    {statusBadge(inc.status)}
                    {inc.rcaReport && <Zap className="w-3.5 h-3.5 text-accent" />}
                  </div>
                  <p className="text-sm text-cluster-muted truncate">{inc.summary || 'No summary'}</p>
                  <div className="flex items-center gap-2 mt-1 text-xs text-cluster-muted">
                    <Clock className="w-3 h-3" />
                    {timeSince(inc.detectedAt)} ago
                    <span className="text-cluster-border">|</span>
                    {inc.signals?.length || 0} signals
                    <span className="text-cluster-border">|</span>
                    {inc.affected?.join(', ')}
                  </div>
                </div>
                <div className="text-xs text-cluster-muted shrink-0">
                  {new Date(inc.detectedAt).toLocaleString()}
                </div>
              </div>
            </Link>
          ))}
        </div>
      )}
    </div>
  )
}
