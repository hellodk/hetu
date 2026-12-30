'use client'

import { useEffect, useState, useCallback } from 'react'
import { apiFetch } from '@/lib/api'
import { RefreshCw, Loader2, Activity, AlertCircle, AlertTriangle } from 'lucide-react'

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
  status: string
}

export default function AnomaliesPage() {
  const [anomalies, setAnomalies] = useState<Anomaly[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const fetchData = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      const data = await apiFetch<{ totalCount: number; anomalies: Anomaly[] }>(
        '/api/v1/anomalies'
      )
      const sorted = (data.anomalies || []).sort(
        (a, b) => Math.abs(b.score) - Math.abs(a.score)
      )
      setAnomalies(sorted)
    } catch (e: any) {
      setError(e.message)
      setAnomalies([])
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => { fetchData() }, [fetchData])

  const severityBadge = (severity: string) => {
    const styles: Record<string, string> = {
      critical: 'bg-sev-crit/15 text-sev-crit border border-sev-crit/30',
      high: 'bg-sev-high/15 text-sev-high border border-sev-high/30',
      medium: 'bg-sev-warn/15 text-sev-warn border border-sev-warn/30',
      low: 'bg-cluster-border/50 text-cluster-muted border border-cluster-border',
    }
    return (
      <span className={`px-1.5 py-0.5 text-xs rounded ${styles[severity] || styles.low}`}>
        {severity}
      </span>
    )
  }

  const severityIcon = (severity: string) => {
    if (severity === 'critical') return <AlertCircle className="w-4 h-4 text-sev-crit" />
    if (severity === 'high') return <AlertTriangle className="w-4 h-4 text-sev-high" />
    return <AlertTriangle className="w-4 h-4 text-sev-warn" />
  }

  const timeSince = (iso: string) => {
    const ms = Date.now() - new Date(iso).getTime()
    if (ms < 60000) return `${Math.floor(ms / 1000)}s ago`
    if (ms < 3600000) return `${Math.floor(ms / 60000)}m ago`
    if (ms < 86400000) return `${Math.floor(ms / 3600000)}h ago`
    return `${Math.floor(ms / 86400000)}d ago`
  }

  return (
    <div className="max-w-[1600px] mx-auto px-4 sm:px-6 py-6">
      <div className="flex items-center justify-between mb-6">
        <div className="flex items-center gap-2">
          <Activity className="w-6 h-6 text-accent" />
          <h1 className="text-2xl font-semibold text-cluster-text">Anomaly Detection</h1>
        </div>
        <button
          onClick={fetchData}
          className="flex items-center gap-2 px-3 py-1.5 text-sm glass-panel border border-cluster-border hover:bg-cluster-border/40 rounded-lg text-cluster-text transition-colors"
        >
          <RefreshCw className={`w-4 h-4 ${loading ? 'animate-spin' : ''}`} /> Refresh
        </button>
      </div>

      {error && (
        <div className="mb-4 p-3 bg-sev-crit/10 border border-sev-crit/30 rounded-lg text-sm text-sev-crit">
          {error}
        </div>
      )}

      {loading && (
        <div className="flex justify-center py-12">
          <Loader2 className="w-6 h-6 animate-spin text-accent" />
        </div>
      )}

      {!loading && anomalies.length === 0 && !error && (
        <div className="glass-panel border border-cluster-border rounded-xl text-center py-12 text-cluster-muted">
          No anomalies detected
        </div>
      )}

      {!loading && anomalies.length > 0 && (
        <div className="space-y-2">
          {anomalies.map(a => (
            <div
              key={a.id}
              className="p-4 glass-panel border border-cluster-border rounded-xl card-hover"
            >
              <div className="flex items-start gap-3">
                <div className="mt-0.5">{severityIcon(a.severity)}</div>
                <div className="flex-1 min-w-0">
                  <div className="flex items-center gap-2 mb-1">
                    <span className="text-sm font-medium text-cluster-text">{a.metric}</span>
                    {severityBadge(a.severity)}
                    <span className={`px-1.5 py-0.5 text-xs rounded font-mono ${
                      Math.abs(a.score) >= 3 ? 'bg-sev-crit/15 text-sev-crit' :
                      Math.abs(a.score) >= 2 ? 'bg-sev-high/15 text-sev-high' :
                      'bg-cluster-border/60 text-cluster-muted'
                    }`}>
                      z={a.score.toFixed(2)}
                    </span>
                  </div>
                  <div className="flex items-center gap-3 text-xs text-cluster-muted">
                    <span className="px-1.5 py-0.5 bg-cluster-border/60 rounded">{a.service}</span>
                    <span>{a.namespace}</span>
                  </div>
                  <div className="flex items-center gap-4 mt-2 text-xs">
                    <span className="text-cluster-muted">
                      Expected: <span className="text-cluster-text font-mono">{a.expected.toFixed(2)}</span>
                    </span>
                    <span className="text-cluster-muted">
                      Observed: <span className={`font-mono ${
                        a.observed > a.expected ? 'text-sev-crit' : 'text-sev-ok'
                      }`}>{a.observed.toFixed(2)}</span>
                    </span>
                  </div>
                </div>
                <div className="text-right shrink-0">
                  <div className="text-xs text-cluster-muted">{timeSince(a.detectedAt)}</div>
                  <div className="text-xs text-cluster-muted mt-1">
                    {new Date(a.detectedAt).toLocaleString()}
                  </div>
                </div>
              </div>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
