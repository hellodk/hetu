'use client'

import { useEffect, useState } from 'react'
import Link from 'next/link'
import { DollarSign, TrendingUp, Layers, ArrowRight, Cloud, Loader2 } from 'lucide-react'
import { apiFetch } from '@/lib/api'

interface NamespaceCost {
  namespace: string
  cpuCores: number
  memoryGiB: number
  monthlyUsd: number
  sharePercent: number
  source: string
}

interface DailyCostPoint {
  date: string
  dailyUsd: number
  cpuCores: number
  memoryGiB: number
}

interface CostBreakdownResponse {
  prometheusConfigured: boolean
  awsBillingConnected: boolean
  currency: string
  estimationModel: string
  totalMonthlyUsd: number
  totalDailyUsd: number
  topNamespaces: NamespaceCost[]
  dailyTrend: DailyCostPoint[]
  note?: string
}

export function CostBreakdownPanel() {
  const [data, setData] = useState<CostBreakdownResponse | null>(null)
  const [loading, setLoading] = useState(true)

  useEffect(() => {
    apiFetch<CostBreakdownResponse>('/api/v1/cost/breakdown')
      .then(res => setData(res))
      .catch(() => setData(null))
      .finally(() => setLoading(false))
  }, [])

  if (loading) {
    return (
      <div className="glass-panel border border-cluster-border rounded-xl p-6 mt-6 flex items-center justify-center gap-2 text-sm text-cluster-muted">
        <Loader2 className="w-4 h-4 animate-spin text-accent" /> Loading live spend &amp; consumption…
      </div>
    )
  }

  if (!data) return null

  const maxDaily = Math.max(...(data.dailyTrend || []).map(p => p.dailyUsd), 0.01)

  return (
    <div className="mt-8 space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold text-cluster-text flex items-center gap-2">
            <DollarSign className="w-5 h-5 text-accent" />
            Daily Spend Trend &amp; Top Consumers
          </h2>
          <p className="text-xs text-cluster-muted mt-0.5">{data.estimationModel}</p>
        </div>
        {!data.awsBillingConnected && (
          <Link
            href="/settings#aws-correlation"
            className="btn-secondary inline-flex items-center gap-1.5 text-xs px-3 py-1.5"
          >
            <Cloud className="w-3.5 h-3.5 text-accent" />
            Connect AWS Cost Explorer IAM Role
            <ArrowRight className="w-3.5 h-3.5" />
          </Link>
        )}
      </div>

      {data.note && (
        <div className="glass-panel border border-sev-warn/30 bg-sev-warn/10 rounded-xl px-4 py-3 text-xs text-cluster-text">
          {data.note}
        </div>
      )}

      {/* Totals */}
      <div className="grid grid-cols-1 sm:grid-cols-3 gap-4">
        <div className="glass-panel border border-cluster-border rounded-xl p-4">
          <div className="text-xs text-cluster-muted mb-1">Estimated Daily Run-Rate</div>
          <div className="text-2xl font-bold text-cluster-text num">
            ${data.totalDailyUsd.toFixed(2)}<span className="text-xs font-normal text-cluster-muted">/day</span>
          </div>
        </div>
        <div className="glass-panel border border-cluster-border rounded-xl p-4">
          <div className="text-xs text-cluster-muted mb-1">Estimated Monthly Spend</div>
          <div className="text-2xl font-bold text-cluster-text num">
            ${data.totalMonthlyUsd.toFixed(2)}<span className="text-xs font-normal text-cluster-muted">/mo</span>
          </div>
        </div>
        <div className="glass-panel border border-cluster-border rounded-xl p-4">
          <div className="text-xs text-cluster-muted mb-1">Billing Source</div>
          <div className="text-sm font-medium text-cluster-text flex items-center gap-2 mt-1">
            <span className={`inline-block w-2 h-2 rounded-full ${data.prometheusConfigured ? 'bg-sev-ok' : 'bg-sev-warn'}`} />
            {data.awsBillingConnected ? 'AWS Cost Explorer + Metrics' : data.prometheusConfigured ? 'Live VictoriaMetrics / Prometheus' : 'Not Configured'}
          </div>
        </div>
      </div>

      {/* Daily Trend Bars */}
      {data.dailyTrend.length > 0 && (
        <div className="glass-panel border border-cluster-border rounded-xl p-5">
          <div className="flex items-center gap-2 text-sm font-semibold text-cluster-text mb-4">
            <TrendingUp className="w-4 h-4 text-accent" />
            7-Day Daily Consumption Trend
          </div>
          <div className="grid grid-cols-7 gap-3 items-end h-36">
            {data.dailyTrend.map(pt => {
              const pct = Math.max(8, Math.round((pt.dailyUsd / maxDaily) * 100))
              return (
                <div key={pt.date} className="flex flex-col items-center justify-end h-full gap-1.5">
                  <span className="text-[11px] font-mono text-cluster-muted num">${pt.dailyUsd.toFixed(1)}</span>
                  <div
                    className="w-full max-w-[44px] rounded-t-md bg-accent/80 hover:bg-accent transition-colors"
                    style={{ height: `${pct}%` }}
                    title={`${pt.date}: $${pt.dailyUsd.toFixed(2)}/day (${pt.cpuCores.toFixed(2)} cores, ${pt.memoryGiB.toFixed(1)} GiB)`}
                  />
                  <span className="text-[11px] text-cluster-muted font-mono">{pt.date.slice(5)}</span>
                </div>
              )
            })}
          </div>
        </div>
      )}

      {/* Top Spends Table */}
      {data.topNamespaces.length > 0 && (
        <div className="glass-panel border border-cluster-border rounded-xl overflow-hidden">
          <div className="px-5 py-3.5 border-b border-cluster-border flex items-center gap-2 text-sm font-semibold text-cluster-text">
            <Layers className="w-4 h-4 text-accent" />
            Top Spends by Namespace (Who Is Consuming What)
          </div>
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead className="bg-cluster-bg/60 border-b border-cluster-border text-xs text-cluster-muted">
                <tr>
                  <th className="text-left px-4 py-2.5 font-medium">Namespace</th>
                  <th className="text-right px-4 py-2.5 font-medium">CPU (cores)</th>
                  <th className="text-right px-4 py-2.5 font-medium">Memory (GiB)</th>
                  <th className="text-right px-4 py-2.5 font-medium">Est. Monthly</th>
                  <th className="text-right px-4 py-2.5 font-medium">Share</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-cluster-border/60">
                {data.topNamespaces.map(ns => (
                  <tr key={ns.namespace} className="hover:bg-cluster-border/15 transition-colors">
                    <td className="px-4 py-2.5 font-mono text-xs text-cluster-text">{ns.namespace}</td>
                    <td className="px-4 py-2.5 text-right font-mono text-xs text-cluster-text num">{ns.cpuCores.toFixed(3)}</td>
                    <td className="px-4 py-2.5 text-right font-mono text-xs text-cluster-text num">{ns.memoryGiB.toFixed(2)}</td>
                    <td className="px-4 py-2.5 text-right font-mono text-xs font-medium text-cluster-text num">${ns.monthlyUsd.toFixed(2)}</td>
                    <td className="px-4 py-2.5 text-right font-mono text-xs text-cluster-muted num">
                      <div className="inline-flex items-center gap-2 justify-end">
                        <div className="w-16 h-1.5 bg-cluster-border/60 rounded-full overflow-hidden">
                          <div className="h-full bg-accent rounded-full" style={{ width: `${Math.min(100, ns.sharePercent)}%` }} />
                        </div>
                        <span className="w-10 text-right">{ns.sharePercent.toFixed(1)}%</span>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}
    </div>
  )
}
