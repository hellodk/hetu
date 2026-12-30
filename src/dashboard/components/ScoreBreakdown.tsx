'use client'

import { useState, useEffect, useCallback } from 'react'
import Link from 'next/link'
import { apiFetch } from '@/lib/api'
import {
  ChevronDown, ChevronUp, Activity, Shield, DollarSign, Boxes,
  AlertTriangle, CheckCircle, TrendingDown, Loader2, ExternalLink
} from 'lucide-react'
import clsx from 'clsx'

interface Factor {
  name: string
  impact: number
  resources?: string[]
  severity?: string
}

interface Dimension {
  score: number
  factors: Factor[]
}

interface Breakdown {
  reliability: Dimension
  security: Dimension
  cost: Dimension
  architecture: Dimension
}

interface BreakdownResource {
  kind: string
  namespace: string
  name: string
  status?: string
  impact: number
  detail?: string
}

interface RuleBreakdownResponse {
  rule: string
  dimension: string
  totalImpact: number
  resources: BreakdownResource[]
}

const dimensionConfig = {
  reliability: { label: 'Reliability', icon: Activity, color: 'blue' },
  security: { label: 'Security', icon: Shield, color: 'purple' },
  cost: { label: 'Cost Efficiency', icon: DollarSign, color: 'emerald' },
  architecture: { label: 'Architecture', icon: Boxes, color: 'amber' },
} as const

const severityColors: Record<string, string> = {
  critical: 'text-sev-crit bg-red-500/10 border-red-500/20',
  high: 'text-sev-high bg-orange-500/10 border-orange-500/20',
  medium: 'text-sev-warn bg-yellow-500/10 border-yellow-500/20',
  low: 'text-slate-400 bg-slate-500/10 border-slate-500/20',
}

// Kind → (plural URL segment, apiGroup, apiVersion). The /workloads/ route
// expects the plural resource (e.g. "pods"), not the K8s Kind ("Pod"), and
// non-core kinds live in different API groups. Hardcoding group=core was
// wrong for Deployment, StatefulSet, Ingress, HPA, etc.
const workloadRoute: Record<string, { resource: string; group: string; version: string }> = {
  Pod:                     { resource: 'pods',                     group: 'core', version: 'v1' },
  Service:                 { resource: 'services',                 group: 'core', version: 'v1' },
  ConfigMap:               { resource: 'configmaps',               group: 'core', version: 'v1' },
  Secret:                  { resource: 'secrets',                  group: 'core', version: 'v1' },
  PersistentVolumeClaim:   { resource: 'persistentvolumeclaims',   group: 'core', version: 'v1' },
  PersistentVolume:        { resource: 'persistentvolumes',        group: 'core', version: 'v1' },
  ServiceAccount:          { resource: 'serviceaccounts',          group: 'core', version: 'v1' },
  Node:                    { resource: 'nodes',                    group: 'core', version: 'v1' },
  Deployment:              { resource: 'deployments',              group: 'apps', version: 'v1' },
  StatefulSet:             { resource: 'statefulsets',             group: 'apps', version: 'v1' },
  DaemonSet:               { resource: 'daemonsets',               group: 'apps', version: 'v1' },
  ReplicaSet:              { resource: 'replicasets',              group: 'apps', version: 'v1' },
  Job:                     { resource: 'jobs',                     group: 'batch', version: 'v1' },
  CronJob:                 { resource: 'cronjobs',                 group: 'batch', version: 'v1' },
  Ingress:                 { resource: 'ingresses',                group: 'networking.k8s.io', version: 'v1' },
  NetworkPolicy:           { resource: 'networkpolicies',          group: 'networking.k8s.io', version: 'v1' },
  HorizontalPodAutoscaler: { resource: 'horizontalpodautoscalers', group: 'autoscaling', version: 'v2' },
  Role:                    { resource: 'roles',                    group: 'rbac.authorization.k8s.io', version: 'v1' },
  RoleBinding:             { resource: 'rolebindings',             group: 'rbac.authorization.k8s.io', version: 'v1' },
  ClusterRole:             { resource: 'clusterroles',             group: 'rbac.authorization.k8s.io', version: 'v1' },
}

// Build a link to the correct page for a given kind of resource. Workload
// kinds route to the workload detail page; incidents/anomalies/error groups
// route to their dedicated pages.
function linkForResource(r: BreakdownResource): string | null {
  switch (r.kind) {
    case 'Incident':
      return `/incidents/${r.name}`
    case 'Anomaly':
      return `/anomalies`
    case 'ErrorGroup':
      return `/errors`
    case 'Namespace':
    case 'ClusterRoleBinding':
    case 'Resource':
      return null
    default:
      if (!r.name) return null
      const route = workloadRoute[r.kind]
      if (!route) return null
      const ns = r.namespace || '_cluster'
      return `/workloads/${route.resource}/${ns}/${r.name}?group=${route.group}&version=${route.version}`
  }
}

function FactorRow({
  factor,
  dimensionKey,
  ruleIndex,
}: {
  factor: Factor
  dimensionKey: string
  ruleIndex: number
}) {
  const [expanded, setExpanded] = useState(false)
  const [drilldown, setDrilldown] = useState<RuleBreakdownResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [nsFilter, setNsFilter] = useState<string>('')
  const [warmingUp, setWarmingUp] = useState(false)
  // Only negative deductions have per-resource drill-down data. Positive
  // bonuses (e.g. cost efficiency ratios) render as info-only rows.
  const canDrill = factor.impact < 0
  const sevClass = severityColors[factor.severity || 'medium'] || severityColors.medium

  const toggle = useCallback(async () => {
    if (!canDrill) return
    if (expanded) {
      setExpanded(false)
      return
    }
    setExpanded(true)
    if (drilldown) return
    setLoading(true)
    setWarmingUp(false)
    try {
      const resp = await apiFetch<RuleBreakdownResponse>(
        `/api/v1/health/breakdown/${dimensionKey}/${ruleIndex}`
      )
      setDrilldown(resp)
    } catch (e) {
      // apiFetch throws an Error whose message contains the status code.
      // A 503 means the analyzer hasn't completed its first analysis yet.
      if (e instanceof Error && e.message.includes('503')) {
        setWarmingUp(true)
      }
      setDrilldown(null)
    } finally {
      setLoading(false)
    }
  }, [canDrill, expanded, drilldown, dimensionKey, ruleIndex])

  const resources = drilldown?.resources || []
  const namespaces = Array.from(new Set(resources.map(r => r.namespace).filter(Boolean))).sort()
  const filtered = nsFilter ? resources.filter(r => r.namespace === nsFilter) : resources

  return (
    <div className="border border-cluster-border rounded-lg overflow-hidden">
      <button
        onClick={toggle}
        className={clsx(
          'w-full flex items-center gap-3 px-3 py-2 text-left text-sm',
          canDrill && 'hover:bg-white/5 cursor-pointer',
          !canDrill && 'cursor-default'
        )}
      >
        <TrendingDown className="w-4 h-4 text-sev-crit flex-shrink-0" aria-hidden="true" />
        <span className="flex-1 text-slate-200 truncate">{factor.name}</span>
        <span className={clsx('text-xs font-medium px-2 py-0.5 rounded-full border', sevClass)}>
          {factor.impact > 0 ? '+' : ''}{factor.impact}
        </span>
        {canDrill && (
          expanded
            ? <ChevronUp className="w-4 h-4 text-slate-500 flex-shrink-0" />
            : <ChevronDown className="w-4 h-4 text-slate-500 flex-shrink-0" />
        )}
      </button>
      {expanded && canDrill && (
        <div className="px-3 pb-2 pt-1 border-t border-cluster-border bg-black/20 space-y-2">
          {loading && (
            <div className="flex items-center gap-2 text-xs text-slate-400">
              <Loader2 className="w-3 h-3 animate-spin" />
              Loading affected resources…
            </div>
          )}
          {!loading && warmingUp && (
            <div className="text-xs text-sev-warn">
              Analyzer is completing its first analysis cycle — try again in a moment.
            </div>
          )}
          {!loading && !warmingUp && resources.length === 0 && (
            <div className="text-xs text-slate-500">
              No per-resource detail available for this rule.
            </div>
          )}
          {!loading && resources.length > 0 && (
            <>
              <div className="flex items-center justify-between gap-2">
                <span className="text-[11px] text-slate-500">
                  {filtered.length} of {resources.length} resources
                </span>
                {namespaces.length > 1 && (
                  <select
                    value={nsFilter}
                    onChange={e => setNsFilter(e.target.value)}
                    className="text-xs bg-cluster-card border border-cluster-border rounded px-1.5 py-0.5 text-slate-300"
                    aria-label="Filter by namespace"
                  >
                    <option value="">All namespaces</option>
                    {namespaces.map(ns => (
                      <option key={ns} value={ns}>{ns}</option>
                    ))}
                  </select>
                )}
              </div>
              <div className="flex flex-col gap-1 max-h-80 overflow-auto">
                {filtered.map((r, i) => {
                  const link = linkForResource(r)
                  const label = r.namespace ? `${r.namespace}/${r.name}` : r.name
                  const content = (
                    <div className="flex items-center gap-2 text-xs">
                      <span className="inline-block px-1.5 py-0.5 rounded bg-cluster-border/50 text-slate-400 uppercase text-[10px] tracking-wide">
                        {r.kind}
                      </span>
                      <span className="font-mono text-slate-200 truncate">{label}</span>
                      {r.status && (
                        <span className="text-slate-500 text-[11px]">{r.status}</span>
                      )}
                      {r.detail && (
                        <span className="text-slate-500 text-[11px] truncate">· {r.detail}</span>
                      )}
                      <span className="ml-auto text-sev-crit font-medium flex-shrink-0">{r.impact}</span>
                      {link && <ExternalLink className="w-3 h-3 text-sev-info flex-shrink-0" />}
                    </div>
                  )
                  return link ? (
                    <Link
                      key={i}
                      href={link}
                      className="px-2 py-1 rounded hover:bg-blue-500/10 border border-transparent hover:border-blue-500/30 transition-colors"
                    >
                      {content}
                    </Link>
                  ) : (
                    <div key={i} className="px-2 py-1">
                      {content}
                    </div>
                  )
                })}
              </div>
            </>
          )}
        </div>
      )}
    </div>
  )
}

function DimensionCard({ name, dim }: { name: keyof typeof dimensionConfig; dim: Dimension }) {
  const cfg = dimensionConfig[name]
  const Icon = cfg.icon
  const totalImpact = dim.factors.reduce((sum, f) => sum + f.impact, 0)

  return (
    <div className="bg-cluster-card rounded-xl border border-cluster-border p-4">
      <div className="flex items-center gap-2 mb-3">
        <Icon className={clsx('w-5 h-5', `text-${cfg.color}-400`)} aria-hidden="true" />
        <h3 className="font-semibold text-slate-200">{cfg.label}</h3>
        {dim.score > 0 && (
          <span className="ml-auto text-lg font-bold text-slate-100">{dim.score}</span>
        )}
      </div>
      {dim.factors.length === 0 ? (
        <div className="flex items-center gap-2 text-sm text-emerald-400 py-2">
          <CheckCircle className="w-4 h-4" />
          <span>No issues detected</span>
        </div>
      ) : (
        <>
          <div className="space-y-1.5 mb-2">
            {dim.factors.map((f, i) => (
              <FactorRow key={i} factor={f} dimensionKey={name} ruleIndex={i} />
            ))}
          </div>
          <div className="text-xs text-slate-500 pt-2 border-t border-cluster-border">
            Total impact: <span className="text-sev-crit font-medium">{totalImpact}</span>
            {' '} across {dim.factors.reduce((s, f) => s + (f.resources?.length || 0), 0)} resources (preview)
          </div>
        </>
      )}
    </div>
  )
}

interface ScoreBreakdownProps {
  expanded: boolean
  onToggle: () => void
  focusDimension?: string | null
}

export function ScoreBreakdown({ expanded, onToggle, focusDimension }: ScoreBreakdownProps) {
  const [data, setData] = useState<Breakdown | null>(null)
  const [loading, setLoading] = useState(false)

  const fetchBreakdown = useCallback(async () => {
    setLoading(true)
    try {
      const bd = await apiFetch<Breakdown>('/api/v1/health/breakdown')
      setData(bd)
    } catch {
      setData(null)
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    if (expanded && !data) {
      fetchBreakdown()
    }
  }, [expanded, data, fetchBreakdown])

  useEffect(() => {
    if (!expanded) return
    const id = setInterval(fetchBreakdown, 60000)
    return () => clearInterval(id)
  }, [expanded, fetchBreakdown])

  return (
    <div className="mb-6">
      <button
        onClick={onToggle}
        className="flex items-center gap-2 text-sm text-cluster-muted hover:text-cluster-text transition-colors mb-3"
      >
        {loading ? (
          <Loader2 className="w-4 h-4 animate-spin" />
        ) : expanded ? (
          <ChevronUp className="w-4 h-4" />
        ) : (
          <ChevronDown className="w-4 h-4" />
        )}
        <AlertTriangle className="w-4 h-4" aria-hidden="true" />
        <span>{expanded ? 'Hide' : 'Show'} score breakdown</span>
        <span className="text-xs text-slate-500">— click a score card or here to drill down</span>
      </button>

      {expanded && data && (
        <div className="grid grid-cols-1 md:grid-cols-2 gap-4 animate-in fade-in duration-300">
          {(['reliability', 'security', 'cost', 'architecture'] as const).map(dim => (
            <div
              key={dim}
              id={`breakdown-${dim}`}
              className={clsx(
                'transition-all duration-500',
                focusDimension === dim && 'ring-2 ring-blue-500/50 rounded-xl'
              )}
            >
              <DimensionCard name={dim} dim={data[dim]} />
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
