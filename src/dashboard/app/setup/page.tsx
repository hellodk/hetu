'use client'

import { useEffect, useState } from 'react'
import { useRouter } from 'next/navigation'
import {
  ShieldCheck, Server, Activity, Brain, CheckCircle2,
  XCircle, Loader2, Eye, EyeOff, ArrowRight, ArrowLeft, Lock
} from 'lucide-react'
import { apiFetch, getApiUrl } from '@/lib/api'

interface SetupStatus {
  required: boolean
  completed: boolean
  tokenHintPath?: string
  storeLocation?: string
  defaults: Record<string, string>
}

interface ProbeResult {
  ok: boolean
  latencyMs: number
  message: string
}

const STEPS = [
  { id: 0, label: 'Unlock', icon: Lock },
  { id: 1, label: 'Cluster', icon: Server },
  { id: 2, label: 'Telemetry', icon: Activity },
  { id: 3, label: 'AI / LLM', icon: Brain },
  { id: 4, label: 'Review', icon: CheckCircle2 },
] as const

function FieldBadge({ required }: { required?: boolean }) {
  return required ? (
    <span className="ml-1 text-sev-crit font-bold" aria-label="required">*</span>
  ) : (
    <span className="ml-2 px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide rounded bg-cluster-border/60 text-cluster-muted border border-cluster-border">
      Optional · Configure later
    </span>
  )
}

function ProbeBadge({ result }: { result?: ProbeResult }) {
  if (!result) return null
  return result.ok ? (
    <span className="inline-flex items-center gap-1 text-xs text-sev-ok">
      <CheckCircle2 className="w-3.5 h-3.5" /> Connected ({result.latencyMs}ms)
    </span>
  ) : (
    <span className="inline-flex items-center gap-1 text-xs text-sev-crit">
      <XCircle className="w-3.5 h-3.5" /> {result.message}
    </span>
  )
}

export default function SetupPage() {
  const router = useRouter()
  const [step, setStep] = useState(0)
  const [status, setStatus] = useState<SetupStatus | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [submitting, setSubmitting] = useState(false)

  // Step 0: Jenkins-style one-time token
  const [token, setToken] = useState('')
  const [showToken, setShowToken] = useState(false)
  const [tokenVerified, setTokenVerified] = useState(false)
  const [verifying, setVerifying] = useState(false)

  // Mandatory fields
  const [clusterName, setClusterName] = useState('')
  const [environment, setEnvironment] = useState<'development' | 'staging' | 'production'>('production')
  const [collectorUrl, setCollectorUrl] = useState('http://collector:8080')

  // Optional fields (can all be left blank and configured later in /settings)
  const [prometheusUrl, setPrometheusUrl] = useState('')
  const [qdrantUrl, setQdrantUrl] = useState('')
  const [llmProvider, setLlmProvider] = useState('ollama')
  const [llmEndpoint, setLlmEndpoint] = useState('')
  const [llmModel, setLlmModel] = useState('')
  const [llmApiKey, setLlmApiKey] = useState('')
  const [showApiKey, setShowApiKey] = useState(false)

  const [probes, setProbes] = useState<Record<string, ProbeResult>>({})
  const [probing, setProbing] = useState<Record<string, boolean>>({})
  const [llmAuthRequired, setLlmAuthRequired] = useState(false)
  const [discoveredModels, setDiscoveredModels] = useState<string[]>([])

  useEffect(() => {
    apiFetch<SetupStatus>('/api/v1/setup/status')
      .then(data => {
        setStatus(data)
        if (data.completed) {
          router.replace('/')
          return
        }
        if (data.defaults?.clusterName) setClusterName(data.defaults.clusterName)
        if (data.defaults?.collectorUrl) setCollectorUrl(data.defaults.collectorUrl)
        if (data.defaults?.llmProvider) setLlmProvider(data.defaults.llmProvider)
        if (data.defaults?.llmEndpoint) setLlmEndpoint(data.defaults.llmEndpoint)
        if (data.defaults?.llmModel) setLlmModel(data.defaults.llmModel)
      })
      .catch(() => {
        setError('Unable to reach analyzer setup endpoint. Check that hetu-analyzer is running.')
      })
      .finally(() => setLoading(false))
  }, [router])

  const verifyToken = async () => {
    if (!token.trim()) {
      setError('Enter the one-time setup token from container logs or the initialAdminToken file.')
      return
    }
    setVerifying(true)
    setError(null)
    try {
      const res = await fetch(`${getApiUrl()}/api/v1/setup/verify`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token: token.trim() }),
      })
      const body = await res.json().catch(() => ({}))
      if (!res.ok) {
        setError(body?.error?.message || 'Invalid setup token')
        return
      }
      setTokenVerified(true)
      setStep(1)
    } catch {
      setError('Network error verifying setup token')
    } finally {
      setVerifying(false)
    }
  }

  const testEndpoint = async (target: string, endpoint: string) => {
    if (!endpoint.trim()) return
    setProbing(prev => ({ ...prev, [target]: true }))
    try {
      const res = await fetch(`${getApiUrl()}/api/v1/setup/test`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-Setup-Token': token.trim(),
        },
        body: JSON.stringify({ target, endpoint: endpoint.trim() }),
      })
      const data = await res.json().catch(() => ({}))
      setProbes(prev => ({
        ...prev,
        [target]: {
          ok: Boolean(data.ok),
          latencyMs: Number(data.latencyMs || 0),
          message: data.message || data?.error?.message || 'Connection failed',
        },
      }))
    } catch {
      setProbes(prev => ({
        ...prev,
        [target]: { ok: false, latencyMs: 0, message: 'Network error' },
      }))
    } finally {
      setProbing(prev => ({ ...prev, [target]: false }))
    }
  }

  const discoverLLM = async () => {
    if (!llmEndpoint.trim()) return
    setProbing(prev => ({ ...prev, llm: true }))
    setLlmAuthRequired(false)
    try {
      const res = await fetch(`${getApiUrl()}/api/v1/setup/llm/discover`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-Setup-Token': token.trim(),
        },
        body: JSON.stringify({
          endpoint: llmEndpoint.trim(),
          apiKey: llmApiKey.trim(),
        }),
      })
      const data = await res.json().catch(() => ({}))
      if (data.authRequired) {
        setLlmAuthRequired(true)
        setDiscoveredModels([])
      }
      if (data.ok) {
        const models: string[] = Array.isArray(data.models) ? data.models : []
        setDiscoveredModels(models)
        if (data.provider) setLlmProvider(String(data.provider))
        if (!llmModel) setLlmModel('auto')
      }
      setProbes(prev => ({
        ...prev,
        llm: {
          ok: Boolean(data.ok),
          latencyMs: Number(data.latencyMs || 0),
          message: data.message || data?.error?.message || 'Connection failed',
        },
      }))
    } catch {
      setProbes(prev => ({
        ...prev,
        llm: { ok: false, latencyMs: 0, message: 'Network error' },
      }))
    } finally {
      setProbing(prev => ({ ...prev, llm: false }))
    }
  }

  const canProceedFromCluster =
    clusterName.trim().length > 0 &&
    collectorUrl.trim().startsWith('http')

  const completeSetup = async () => {
    setSubmitting(true)
    setError(null)
    try {
      const res = await fetch(`${getApiUrl()}/api/v1/setup/complete`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'X-Setup-Token': token.trim(),
        },
        body: JSON.stringify({
          clusterName: clusterName.trim(),
          environment,
          collectorUrl: collectorUrl.trim(),
          prometheusUrl: prometheusUrl.trim(),
          qdrantUrl: qdrantUrl.trim(),
          llmProvider: llmProvider.trim(),
          llmEndpoint: llmEndpoint.trim(),
          llmModel: llmModel.trim(),
          llmApiKey: llmApiKey.trim(),
        }),
      })
      const body = await res.json().catch(() => ({}))
      if (!res.ok) {
        setError(body?.error?.message || 'Failed to complete setup')
        return
      }
      router.replace('/')
    } catch {
      setError('Network error saving setup configuration')
    } finally {
      setSubmitting(false)
    }
  }

  if (loading) {
    return (
      <div className="min-h-screen flex items-center justify-center p-6">
        <Loader2 className="w-6 h-6 animate-spin text-accent" />
      </div>
    )
  }

  return (
    <div className="min-h-screen lg:-ml-56 flex items-center justify-center p-6">
      <div className="w-full max-w-2xl">
        {/* Header */}
        <div className="flex items-center gap-3 mb-6">
          <div className="w-10 h-10 rounded-xl glass-panel border border-cluster-border flex items-center justify-center">
            <ShieldCheck className="w-5 h-5 text-accent" />
          </div>
          <div>
            <h1 className="text-2xl font-bold text-cluster-text">Hetu Initial Setup</h1>
            <p className="text-sm text-cluster-muted">
              Complete mandatory settings now. Optional integrations can be configured anytime in Settings.
            </p>
          </div>
        </div>

        {/* Stepper */}
        <div className="glass-panel border border-cluster-border rounded-2xl p-4 mb-5">
          <div className="flex items-center justify-between gap-2">
            {STEPS.map((s, idx) => {
              const Icon = s.icon
              const active = step === s.id
              const done = step > s.id || (s.id === 0 && tokenVerified)
              return (
                <div key={s.id} className="flex items-center flex-1 last:flex-none">
                  <div className={`flex items-center gap-2 ${active ? 'text-accent' : done ? 'text-sev-ok' : 'text-cluster-muted'}`}>
                    <span className={`w-7 h-7 rounded-full border flex items-center justify-center text-xs font-semibold ${
                      active ? 'bg-accent/15 border-accent text-accent' :
                      done ? 'bg-sev-ok/15 border-sev-ok text-sev-ok' :
                      'border-cluster-border bg-cluster-card'
                    }`}>
                      {done && !active ? <CheckCircle2 className="w-4 h-4" /> : <Icon className="w-3.5 h-3.5" />}
                    </span>
                    <span className="text-xs font-medium hidden sm:inline">{s.label}</span>
                  </div>
                  {idx < STEPS.length - 1 && (
                    <div className={`flex-1 h-px mx-2 ${done ? 'bg-sev-ok/50' : 'bg-cluster-border'}`} />
                  )}
                </div>
              )
            })}
          </div>
        </div>

        {/* Card */}
        <div className="glass-panel border border-cluster-border rounded-2xl p-6 space-y-5">
          {error && (
            <div className="p-3 rounded-lg bg-sev-crit/10 border border-sev-crit/30 text-sm text-sev-crit">
              {error}
            </div>
          )}

          {/* Step 0: Unlock */}
          {step === 0 && (
            <div className="space-y-4">
              <div>
                <h2 className="text-lg font-semibold text-cluster-text mb-1">Unlock Setup</h2>
                <p className="text-sm text-cluster-muted">
                  To protect this instance before first configuration, enter the one-time setup token printed to the
                  <code className="mx-1 px-1.5 py-0.5 rounded bg-cluster-border/50 text-xs font-mono text-cluster-text">hetu-analyzer</code>
                  startup logs
                  {status?.tokenHintPath && (
                    <>
                      {' '}or saved at{' '}
                      <code className="px-1.5 py-0.5 rounded bg-cluster-border/50 text-xs font-mono text-cluster-text">
                        {status.tokenHintPath}
                      </code>
                    </>
                  )}.
                </p>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  One-time Setup Token
                  <FieldBadge required />
                </label>
                <div className="relative">
                  <input
                    type={showToken ? 'text' : 'password'}
                    value={token}
                    onChange={e => setToken(e.target.value)}
                    onKeyDown={e => { if (e.key === 'Enter') verifyToken() }}
                    placeholder="Paste 32-character bootstrap token"
                    className="w-full pr-10 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={() => setShowToken(v => !v)}
                    aria-label={showToken ? 'Hide token' : 'Show token'}
                    className="absolute right-2.5 top-1/2 -translate-y-1/2 text-cluster-muted hover:text-cluster-text"
                  >
                    {showToken ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
                  </button>
                </div>
              </div>
              <div className="flex justify-end pt-2">
                <button
                  onClick={verifyToken}
                  disabled={verifying || !token.trim()}
                  className="btn-primary inline-flex items-center gap-1.5 text-sm"
                >
                  {verifying ? <Loader2 className="w-4 h-4 animate-spin" /> : <ArrowRight className="w-4 h-4" />}
                  Verify &amp; Continue
                </button>
              </div>
            </div>
          )}

          {/* Step 1: Mandatory Cluster & Collector */}
          {step === 1 && (
            <div className="space-y-4">
              <div>
                <h2 className="text-lg font-semibold text-cluster-text mb-1">Cluster &amp; Collector</h2>
                <p className="text-sm text-cluster-muted">These mandatory settings identify your cluster and connect Hetu to the collector.</p>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Cluster Name
                  <FieldBadge required />
                </label>
                <input
                  type="text"
                  value={clusterName}
                  onChange={e => setClusterName(e.target.value)}
                  placeholder="e.g. prod-us-east-1"
                  className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm text-cluster-text placeholder:text-cluster-muted"
                />
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Environment
                  <FieldBadge required />
                </label>
                <select
                  value={environment}
                  onChange={e => setEnvironment(e.target.value as 'development' | 'staging' | 'production')}
                  className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm text-cluster-text"
                >
                  <option value="production">Production</option>
                  <option value="staging">Staging</option>
                  <option value="development">Development</option>
                </select>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Collector URL
                  <FieldBadge required />
                </label>
                <div className="flex gap-2">
                  <input
                    type="url"
                    value={collectorUrl}
                    onChange={e => setCollectorUrl(e.target.value)}
                    placeholder="http://collector:8080"
                    className="flex-1 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={() => testEndpoint('collector', collectorUrl)}
                    disabled={probing.collector || !collectorUrl.trim()}
                    className="btn-secondary text-sm px-3"
                  >
                    {probing.collector ? <Loader2 className="w-4 h-4 animate-spin" /> : 'Test'}
                  </button>
                </div>
                <div className="mt-1.5"><ProbeBadge result={probes.collector} /></div>
              </div>
            </div>
          )}

          {/* Step 2: Optional Telemetry & Vector */}
          {step === 2 && (
            <div className="space-y-4">
              <div>
                <h2 className="text-lg font-semibold text-cluster-text mb-1">Telemetry &amp; Vector Store</h2>
                <p className="text-sm text-cluster-muted">
                  All fields on this step are optional — leave blank to skip and configure later in Settings.
                </p>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Prometheus URL
                  <FieldBadge />
                </label>
                <div className="flex gap-2">
                  <input
                    type="url"
                    value={prometheusUrl}
                    onChange={e => setPrometheusUrl(e.target.value)}
                    placeholder="http://prometheus:9090"
                    className="flex-1 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={() => testEndpoint('prometheus', prometheusUrl)}
                    disabled={probing.prometheus || !prometheusUrl.trim()}
                    className="btn-secondary text-sm px-3"
                  >
                    {probing.prometheus ? <Loader2 className="w-4 h-4 animate-spin" /> : 'Test'}
                  </button>
                </div>
                <div className="mt-1.5"><ProbeBadge result={probes.prometheus} /></div>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Qdrant Vector Store URL
                  <FieldBadge />
                </label>
                <div className="flex gap-2">
                  <input
                    type="url"
                    value={qdrantUrl}
                    onChange={e => setQdrantUrl(e.target.value)}
                    placeholder="http://qdrant:6333"
                    className="flex-1 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={() => testEndpoint('qdrant', qdrantUrl)}
                    disabled={probing.qdrant || !qdrantUrl.trim()}
                    className="btn-secondary text-sm px-3"
                  >
                    {probing.qdrant ? <Loader2 className="w-4 h-4 animate-spin" /> : 'Test'}
                  </button>
                </div>
                <div className="mt-1.5"><ProbeBadge result={probes.qdrant} /></div>
              </div>
            </div>
          )}

          {/* Step 3: Optional AI / LLM */}
          {step === 3 && (
            <div className="space-y-4">
              <div>
                <h2 className="text-lg font-semibold text-cluster-text mb-1">AI &amp; LLM Provider</h2>
                <p className="text-sm text-cluster-muted">
                  Optional — enter your LLM endpoint to check authentication and discover served models. Choose a specific model or leave on <strong className="text-cluster-text">auto</strong> (Smart Routing).
                </p>
              </div>
              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  Endpoint URL
                  <FieldBadge />
                </label>
                <div className="flex gap-2">
                  <input
                    type="url"
                    value={llmEndpoint}
                    onChange={e => {
                      setLlmEndpoint(e.target.value)
                      setLlmAuthRequired(false)
                      setDiscoveredModels([])
                    }}
                    onKeyDown={e => { if (e.key === 'Enter') discoverLLM() }}
                    placeholder="http://192.168.1.10:11434"
                    className="flex-1 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={discoverLLM}
                    disabled={probing.llm || !llmEndpoint.trim()}
                    className="btn-secondary text-sm px-3 whitespace-nowrap"
                  >
                    {probing.llm ? <Loader2 className="w-4 h-4 animate-spin" /> : 'Connect & Discover'}
                  </button>
                </div>
                <div className="mt-1.5"><ProbeBadge result={probes.llm} /></div>
              </div>

              {llmAuthRequired && (
                <div className="p-3 rounded-lg bg-sev-warn/10 border border-sev-warn/30 text-xs text-sev-warn">
                  This endpoint requires authentication/authorization. Enter your API key below and click <strong>Connect &amp; Discover</strong> again.
                </div>
              )}

              <div>
                <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                  API Key
                  {llmAuthRequired ? (
                    <span className="ml-1 text-sev-crit font-bold" aria-label="required">*</span>
                  ) : (
                    <FieldBadge />
                  )}
                </label>
                <div className="relative">
                  <input
                    type={showApiKey ? 'text' : 'password'}
                    value={llmApiKey}
                    onChange={e => setLlmApiKey(e.target.value)}
                    onKeyDown={e => { if (e.key === 'Enter' && llmEndpoint.trim()) discoverLLM() }}
                    placeholder={llmAuthRequired ? 'Enter API key / Bearer token' : 'Not required if endpoint is open'}
                    className="w-full pr-10 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
                  />
                  <button
                    type="button"
                    onClick={() => setShowApiKey(v => !v)}
                    aria-label={showApiKey ? 'Hide API key' : 'Show API key'}
                    className="absolute right-2.5 top-1/2 -translate-y-1/2 text-cluster-muted hover:text-cluster-text"
                  >
                    {showApiKey ? <EyeOff className="w-4 h-4" /> : <Eye className="w-4 h-4" />}
                  </button>
                </div>
              </div>

              <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                <div>
                  <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                    Provider
                    <FieldBadge />
                  </label>
                  <select
                    value={llmProvider}
                    onChange={e => setLlmProvider(e.target.value)}
                    className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm text-cluster-text"
                  >
                    <option value="ollama">Ollama (Local)</option>
                    <option value="openai">OpenAI / Compatible</option>
                    <option value="anthropic">Anthropic</option>
                    <option value="azure">Azure OpenAI</option>
                  </select>
                </div>
                <div>
                  <label className="flex items-center text-sm font-medium text-cluster-text mb-1.5">
                    Model
                    <FieldBadge />
                  </label>
                  <select
                    value={llmModel || 'auto'}
                    onChange={e => setLlmModel(e.target.value)}
                    className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text"
                  >
                    <option value="auto">auto (Smart Routing)</option>
                    {discoveredModels.map(m => (
                      <option key={m} value={m}>{m}</option>
                    ))}
                    {llmModel && llmModel !== 'auto' && !discoveredModels.includes(llmModel) && (
                      <option value={llmModel}>{llmModel}</option>
                    )}
                  </select>
                </div>
              </div>
            </div>
          )}

          {/* Step 4: Review */}
          {step === 4 && (
            <div className="space-y-4">
              <div>
                <h2 className="text-lg font-semibold text-cluster-text mb-1">Review &amp; Finish</h2>
                <p className="text-sm text-cluster-muted">
                  Completing setup persists your configuration
                  {status?.storeLocation ? ` to ${status.storeLocation}` : ''} and permanently invalidates the one-time setup token.
                </p>
              </div>
              <div className="space-y-2 text-sm">
                <SummaryRow label="Cluster Name" value={clusterName} required />
                <SummaryRow label="Environment" value={environment} required />
                <SummaryRow label="Collector URL" value={collectorUrl} required />
                <SummaryRow label="Prometheus URL" value={prometheusUrl} />
                <SummaryRow label="Qdrant URL" value={qdrantUrl} />
                <SummaryRow label="LLM Provider / Model" value={llmEndpoint || llmModel ? `${llmProvider} / ${llmModel || 'default'}` : ''} />
              </div>
            </div>
          )}

          {/* Footer controls (steps 1..4) */}
          {step > 0 && (
            <div className="flex items-center justify-between pt-4 border-t border-cluster-border">
              <button
                type="button"
                onClick={() => { setError(null); setStep(s => Math.max(1, s - 1)) }}
                className="btn-secondary inline-flex items-center gap-1.5 text-sm"
              >
                <ArrowLeft className="w-4 h-4" /> Back
              </button>
              {step < 4 ? (
                <button
                  type="button"
                  onClick={() => { setError(null); setStep(s => s + 1) }}
                  disabled={step === 1 && !canProceedFromCluster}
                  className="btn-primary inline-flex items-center gap-1.5 text-sm"
                >
                  {step >= 2 ? 'Next / Skip' : 'Next'} <ArrowRight className="w-4 h-4" />
                </button>
              ) : (
                <button
                  type="button"
                  onClick={completeSetup}
                  disabled={submitting || !canProceedFromCluster}
                  className="btn-primary inline-flex items-center gap-1.5 text-sm"
                >
                  {submitting ? <Loader2 className="w-4 h-4 animate-spin" /> : <CheckCircle2 className="w-4 h-4" />}
                  Complete Setup
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  )
}

function SummaryRow({ label, value, required }: { label: string; value: string; required?: boolean }) {
  return (
    <div className="flex items-center justify-between px-3 py-2 rounded-lg bg-cluster-bg/60 border border-cluster-border/60">
      <div className="flex items-center">
        <span className="text-cluster-muted">{label}</span>
        {required ? (
          <span className="ml-1 text-sev-crit font-bold" aria-label="required">*</span>
        ) : (
          <span className="ml-2 text-[10px] uppercase text-cluster-muted">Optional</span>
        )}
      </div>
      <span className={`font-mono text-xs ${value ? 'text-cluster-text' : 'text-cluster-muted italic'}`}>
        {value || 'Skipped (configure later)'}
      </span>
    </div>
  )
}
