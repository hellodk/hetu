'use client'

import { useState } from 'react'
import Link from 'next/link'
import { ChevronDown, ChevronUp, ArrowRight, Activity, AlertTriangle, CheckCircle2, Lightbulb, ShieldCheck } from 'lucide-react'

export interface TimelineIssue {
  id: string
  severity: 'critical' | 'high' | 'medium' | 'low'
  category: string
  title: string
  description: string
  affectedResources?: string[]
  rootCause?: string
}

export interface TimelineRecommendation {
  id: string
  category: string
  title: string
  description: string
  severity: 'critical' | 'high' | 'medium' | 'low'
  aiReasoning?: string
}

export interface TimelineIncident {
  id: number
  severity: string
  status: string
  detectedAt: string
  summary: string
  affected?: string[]
  rcaReport?: { summary?: string; rootCause?: { primary?: string } }
}

export interface TimelineStatus {
  clusterId?: string
  overallScore: number | null
  healthyPods?: number
  totalPods?: number
  collectorReachable?: boolean
  llmReachable?: boolean
  llmEndpoint?: string
  lastAnalysisAt?: string
  state?: string
}

interface SignalTimelineProps {
  status: TimelineStatus
  issues: TimelineIssue[]
  incidents: TimelineIncident[]
  recommendations: TimelineRecommendation[]
  errorCount?: number
}

interface StepItem {
  id: string
  stage: string
  title: string
  badge: string
  tone: 'err' | 'warn' | 'ok' | 'info'
  summary: string
  details: React.ReactNode
  href?: string
  hrefLabel?: string
}

function toneClasses(tone: StepItem['tone']) {
  switch (tone) {
    case 'err':
      return {
        node: 'bg-red-600 ring-red-200 dark:ring-red-900',
        pill: 'severity-critical',
        icon: <AlertTriangle className="w-4 h-4 shrink-0" />,
      }
    case 'warn':
      return {
        node: 'bg-amber-500 ring-amber-200 dark:ring-amber-900',
        pill: 'severity-high',
        icon: <Activity className="w-4 h-4 shrink-0" />,
      }
    case 'ok':
      return {
        node: 'bg-emerald-600 ring-emerald-200 dark:ring-emerald-900',
        pill: 'severity-low',
        icon: <CheckCircle2 className="w-4 h-4 shrink-0" />,
      }
    default:
      return {
        node: 'bg-blue-600 ring-blue-200 dark:ring-blue-900',
        pill: 'severity-info',
        icon: <Lightbulb className="w-4 h-4 shrink-0" />,
      }
  }
}

export function SignalTimeline({
  status,
  issues,
  incidents,
  recommendations,
  errorCount = 0,
}: SignalTimelineProps) {
  const openIncidents = incidents.filter(i => i.status !== 'resolved')
  const critIssues = issues.filter(i => i.severity === 'critical' || i.severity === 'high')
  const topIssue = critIssues[0] ?? issues[0]
  const topIncident = openIncidents[0] ?? incidents[0]
  const topRec = recommendations[0]

  const allHealthy = openIncidents.length === 0 && critIssues.length === 0

  const steps: StepItem[] = [
    {
      id: 'detection',
      stage: '1. Detection',
      title: topIssue
        ? topIssue.title
        : errorCount > 0
          ? `${errorCount} active error group${errorCount === 1 ? '' : 's'} detected`
          : 'No critical signals detected',
      badge: topIssue
        ? topIssue.severity.toUpperCase()
        : errorCount > 0
          ? 'ACTIVE'
          : 'CLEAR',
      tone: topIssue?.severity === 'critical'
        ? 'err'
        : topIssue?.severity === 'high' || errorCount > 0
          ? 'warn'
          : 'ok',
      summary: topIssue
        ? topIssue.description
        : 'Event, metric, and pod-log streams show no critical anomalies right now.',
      details: (
        <div className="space-y-2">
          {issues.length === 0 ? (
            <p className="text-sm text-cluster-muted">No open issues returned in the latest analysis cycle.</p>
          ) : (
            <ul className="space-y-2">
              {issues.slice(0, 4).map(issue => (
                <li key={issue.id} className="rounded-lg border border-cluster-border bg-cluster-bg/60 p-3">
                  <div className="flex items-center justify-between gap-2 mb-1">
                    <span className="font-medium text-sm text-cluster-text">{issue.title}</span>
                    <span className={`px-2 py-0.5 text-[11px] font-semibold uppercase rounded-full ${
                      issue.severity === 'critical' ? 'severity-critical'
                        : issue.severity === 'high' ? 'severity-high'
                          : 'severity-medium'
                    }`}>
                      {issue.severity}
                    </span>
                  </div>
                  {issue.rootCause && (
                    <p className="text-xs text-cluster-muted">Root cause: {issue.rootCause}</p>
                  )}
                  {issue.affectedResources && issue.affectedResources.length > 0 && (
                    <p className="text-xs font-mono text-cluster-muted mt-1 truncate">
                      Affected: {issue.affectedResources.slice(0, 3).join(', ')}
                    </p>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
      ),
      href: '/health?tab=triage',
      hrefLabel: 'Open Triage Queue',
    },
    {
      id: 'correlation',
      stage: '2. Correlation & RCA',
      title: topIncident
        ? `INC-${topIncident.id} · ${topIncident.summary}`
        : 'No correlated incidents open',
      badge: openIncidents.length > 0
        ? `${openIncidents.length} OPEN`
        : 'QUIET',
      tone: openIncidents.some(i => i.severity === 'critical')
        ? 'err'
        : openIncidents.length > 0
          ? 'warn'
          : 'ok',
      summary: topIncident?.rcaReport?.rootCause?.primary
        || topIncident?.rcaReport?.summary
        || (openIncidents.length > 0
          ? 'Incident correlated from cluster signals; open detail to inspect evidence and RCA.'
          : 'Signals are currently below incident correlation thresholds.'),
      details: (
        <div className="space-y-2">
          {openIncidents.length === 0 ? (
            <p className="text-sm text-cluster-muted">All correlated incidents are resolved.</p>
          ) : (
            openIncidents.slice(0, 4).map(inc => (
              <Link
                key={inc.id}
                href={`/incidents/${inc.id}`}
                className="block rounded-lg border border-cluster-border bg-cluster-bg/60 p-3 hover:border-[rgb(var(--accent))] transition-colors"
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="font-mono text-xs font-semibold text-cluster-text">INC-{inc.id}</span>
                  <span className="text-xs text-cluster-muted">{inc.severity.toUpperCase()}</span>
                </div>
                <p className="text-sm text-cluster-text mt-1">{inc.summary}</p>
                {inc.affected && inc.affected.length > 0 && (
                  <p className="text-xs font-mono text-cluster-muted mt-1 truncate">
                    Affected: {inc.affected.join(', ')}
                  </p>
                )}
              </Link>
            ))
          )}
        </div>
      ),
      href: topIncident ? `/incidents/${topIncident.id}` : '/health?tab=incidents',
      hrefLabel: topIncident ? `Investigate INC-${topIncident.id}` : 'View Incidents',
    },
    {
      id: 'health',
      stage: '3. Cluster & Telemetry Trust',
      title: status.overallScore !== null
        ? `Health Score ${status.overallScore}/100`
        : 'Awaiting scored telemetry',
      badge: allHealthy ? 'HEALTHY' : status.state?.toUpperCase() || 'ACTIVE',
      tone: status.collectorReachable === false ? 'err'
        : (status.overallScore !== null && status.overallScore < 70) ? 'warn'
          : 'ok',
      summary: `${status.healthyPods ?? 0}/${status.totalPods ?? 0} pods observed healthy · Collector ${status.collectorReachable ? 'OK' : 'Offline'} · LLM ${status.llmReachable ? 'Reachable' : 'Offline'}`,
      details: (
        <div className="grid grid-cols-1 sm:grid-cols-3 gap-3 text-xs">
          <div className="rounded-lg border border-cluster-border bg-cluster-bg/60 p-3">
            <div className="text-cluster-muted uppercase font-semibold mb-1">Collector</div>
            <div className="text-cluster-text font-medium flex items-center gap-1.5">
              <ShieldCheck className="w-3.5 h-3.5" />
              {status.collectorReachable ? 'Connected' : 'Unreachable'}
            </div>
          </div>
          <div className="rounded-lg border border-cluster-border bg-cluster-bg/60 p-3">
            <div className="text-cluster-muted uppercase font-semibold mb-1">LLM Engine</div>
            <div className="text-cluster-text font-medium truncate">
              {status.llmReachable ? 'Reachable' : 'Offline'}
              {status.llmEndpoint ? ` · ${status.llmEndpoint}` : ''}
            </div>
          </div>
          <div className="rounded-lg border border-cluster-border bg-cluster-bg/60 p-3">
            <div className="text-cluster-muted uppercase font-semibold mb-1">Last Analysis</div>
            <div className="font-mono text-cluster-text">
              {status.lastAnalysisAt
                ? new Date(status.lastAnalysisAt).toLocaleTimeString()
                : 'Pending'}
            </div>
          </div>
        </div>
      ),
      href: '/settings',
      hrefLabel: 'Check Integrations',
    },
    {
      id: 'action',
      stage: '4. Next Recommended Action',
      title: topRec ? topRec.title : 'Review optimization & capacity signals',
      badge: topRec ? `${topRec.severity.toUpperCase()}` : 'OPEN',
      tone: 'info',
      summary: topRec
        ? topRec.description
        : 'Inspect rightsizing, HPA bounds, and workload security posture for proactive hardening.',
      details: (
        <div className="space-y-2">
          {recommendations.length === 0 ? (
            <p className="text-sm text-cluster-muted">No pending recommendations generated yet.</p>
          ) : (
            recommendations.slice(0, 3).map(rec => (
              <div key={rec.id} className="rounded-lg border border-cluster-border bg-cluster-bg/60 p-3">
                <div className="font-medium text-sm text-cluster-text">{rec.title}</div>
                <p className="text-xs text-cluster-muted mt-1">{rec.aiReasoning || rec.description}</p>
              </div>
            ))
          )}
        </div>
      ),
      href: '/optimization',
      hrefLabel: 'Open Optimization',
    },
  ]

  const [expanded, setExpanded] = useState<Record<string, boolean>>({
    detection: true,
    correlation: openIncidents.length > 0,
  })

  const toggle = (id: string) => {
    setExpanded(prev => ({ ...prev, [id]: !prev[id] }))
  }

  return (
    <section aria-label="Signal-to-Action Timeline" className="max-w-3xl mx-auto py-4 px-2 sm:px-0">
      <div className="flex flex-wrap items-end justify-between gap-3 mb-7">
        <div>
          <h2 className="text-2xl font-bold text-cluster-text tracking-tight">
            {status.clusterId ? `${status.clusterId} — Reliability Story` : 'Reliability Story'}
          </h2>
          <p className="text-sm text-cluster-muted mt-1">
            Click any step to expand evidence. Ordered from detection to next action.
          </p>
        </div>
        <span className={`px-3 py-1 rounded-full text-xs font-semibold ${allHealthy ? 'severity-low' : 'severity-high'}`}>
          {allHealthy ? 'System Healthy Now' : `${openIncidents.length} Open Incident${openIncidents.length === 1 ? '' : 's'}`}
        </span>
      </div>

      <div>
        {steps.map((step, idx) => {
          const isOpen = !!expanded[step.id]
          const isLast = idx === steps.length - 1
          const tc = toneClasses(step.tone)
          return (
            <div
              key={step.id}
              className={`relative pl-9 pb-6 ${isLast ? '' : 'border-l-2 border-cluster-border'}`}
            >
              <span
                aria-hidden="true"
                className={`absolute -left-[9px] top-4 w-4 h-4 rounded-full border-2 border-cluster-card ring-2 ${tc.node}`}
              />
              <div className="glass-panel border border-cluster-border rounded-xl overflow-hidden transition-colors">
                <button
                  type="button"
                  onClick={() => toggle(step.id)}
                  aria-expanded={isOpen}
                  className="w-full text-left px-5 py-4 hover:bg-cluster-border/15 transition-colors"
                >
                  <div className="flex items-center justify-between gap-3">
                    <div className="flex items-center gap-2 min-w-0">
                      <span className="text-xs font-semibold uppercase tracking-wider text-cluster-muted">
                        {step.stage}
                      </span>
                    </div>
                    <div className="flex items-center gap-2 shrink-0">
                      <span className={`px-2 py-0.5 text-[11px] font-semibold rounded-full ${tc.pill}`}>
                        {step.badge}
                      </span>
                      {isOpen
                        ? <ChevronUp className="w-4 h-4 text-cluster-muted" />
                        : <ChevronDown className="w-4 h-4 text-cluster-muted" />}
                    </div>
                  </div>
                  <div className="mt-1.5 text-base font-semibold text-cluster-text leading-snug">
                    {step.title}
                  </div>
                  <p className="mt-1 text-sm text-cluster-muted">
                    {step.summary}
                  </p>
                </button>

                {isOpen && (
                  <div className="px-5 pb-4 pt-3 border-t border-cluster-border/60 space-y-3">
                    {step.details}
                    {step.href && (
                      <div className="pt-1">
                        <Link
                          href={step.href}
                          className="inline-flex items-center gap-1.5 text-sm font-semibold text-[rgb(var(--accent))] hover:underline"
                        >
                          {step.hrefLabel || 'Open details'}
                          <ArrowRight className="w-3.5 h-3.5" />
                        </Link>
                      </div>
                    )}
                  </div>
                )}
              </div>
            </div>
          )
        })}
      </div>
    </section>
  )
}
