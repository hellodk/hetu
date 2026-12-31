'use client'

import { useState } from 'react'
import { getApiUrl } from '@/lib/api'
import { Scale, RefreshCw, Trash2, AlertTriangle } from 'lucide-react'
import { Modal } from '@/components/Modal'

interface Props {
  kind: string
  group: string
  version: string
  namespace: string
  name: string
  currentReplicas?: number
  onAction?: () => void
}

export function WorkloadActions({ kind, group, version, namespace, name, currentReplicas, onAction }: Props) {
  const [modal, setModal] = useState<'scale' | 'restart' | 'delete' | null>(null)
  const [replicas, setReplicas] = useState(currentReplicas ?? 1)
  const [confirmName, setConfirmName] = useState('')
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const canScale = ['deployments', 'statefulsets', 'replicasets'].includes(kind)
  const canRestart = ['deployments'].includes(kind)

  const doAction = async (action: string, body: any) => {
    setLoading(true)
    setError(null)
    try {
      const res = await fetch(`${getApiUrl()}/api/v1/k8s/actions/${action}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ kind, group, version, namespace, name, ...body }),
      })
      if (!res.ok) {
        const text = await res.text()
        throw new Error(text)
      }
      setModal(null)
      onAction?.()
    } catch (e: any) {
      setError(e.message)
    } finally {
      setLoading(false)
    }
  }

  return (
    <>
      <div className="flex items-center gap-2">
        {canScale && (
          <button
            onClick={() => setModal('scale')}
            className="flex items-center gap-1.5 px-3 py-1.5 text-sm bg-cluster-border/50 hover:bg-cluster-border/80 text-cluster-text border border-cluster-border rounded-lg transition-colors"
          >
            <Scale className="w-3.5 h-3.5" /> Scale
          </button>
        )}
        {canRestart && (
          <button
            onClick={() => setModal('restart')}
            className="flex items-center gap-1.5 px-3 py-1.5 text-sm bg-cluster-border/50 hover:bg-cluster-border/80 text-cluster-text border border-cluster-border rounded-lg transition-colors"
          >
            <RefreshCw className="w-3.5 h-3.5" /> Restart
          </button>
        )}
        <button
          onClick={() => setModal('delete')}
          className="flex items-center gap-1.5 px-3 py-1.5 text-sm bg-sev-crit/15 hover:bg-sev-crit/25 text-sev-crit border border-sev-crit/30 rounded-lg transition-colors"
        >
          <Trash2 className="w-3.5 h-3.5" /> Delete
        </button>
      </div>

      {/* Scale modal */}
      {modal === 'scale' && (
        <Modal isOpen onClose={() => setModal(null)} title={`Scale ${kind}`} size="sm">
          <div className="space-y-4">
            <div>
              <label className="block text-sm text-cluster-muted mb-1">Replicas</label>
              <input
                type="number"
                min={0}
                max={100}
                value={replicas}
                onChange={e => setReplicas(parseInt(e.target.value) || 0)}
                className="w-full bg-cluster-card border border-cluster-border rounded-lg px-3 py-2 text-cluster-text"
              />
            </div>
            {error && <div className="text-sm text-sev-crit">{error}</div>}
            <div className="flex justify-end gap-2">
              <button onClick={() => setModal(null)} className="px-3 py-1.5 text-sm text-cluster-muted hover:text-cluster-text">Cancel</button>
              <button
                onClick={() => doAction('scale', { replicas })}
                disabled={loading}
                className="btn-primary text-sm px-4 py-1.5"
              >
                {loading ? 'Scaling...' : `Scale to ${replicas}`}
              </button>
            </div>
          </div>
        </Modal>
      )}

      {/* Restart modal */}
      {modal === 'restart' && (
        <Modal isOpen onClose={() => setModal(null)} title={`Restart ${kind}`} size="sm">
          <div className="space-y-4">
            <p className="text-sm text-cluster-muted">
              This will perform a rolling restart of <span className="text-cluster-text font-medium">{name}</span> by
              updating the pod template annotation. All pods will be recreated.
            </p>
            {error && <div className="text-sm text-sev-crit">{error}</div>}
            <div className="flex justify-end gap-2">
              <button onClick={() => setModal(null)} className="px-3 py-1.5 text-sm text-cluster-muted hover:text-cluster-text">Cancel</button>
              <button
                onClick={() => doAction('restart', {})}
                disabled={loading}
                className="px-4 py-1.5 text-sm bg-sev-warn hover:opacity-90 text-white rounded-lg disabled:opacity-50"
              >
                {loading ? 'Restarting...' : 'Restart'}
              </button>
            </div>
          </div>
        </Modal>
      )}

      {/* Delete modal */}
      {modal === 'delete' && (
        <Modal isOpen onClose={() => setModal(null)} title="Delete Resource" size="sm">
          <div className="space-y-4">
            <div className="flex items-start gap-3 p-3 bg-sev-crit/10 border border-sev-crit/30 rounded-lg">
              <AlertTriangle className="w-5 h-5 text-sev-crit shrink-0 mt-0.5" />
              <p className="text-sm text-sev-crit">
                This will permanently delete <span className="font-medium text-cluster-text">{namespace}/{name}</span>.
                This action cannot be undone.
              </p>
            </div>
            <div>
              <label className="block text-sm text-cluster-muted mb-1">
                Type <span className="font-mono text-cluster-text">{name}</span> to confirm
              </label>
              <input
                type="text"
                value={confirmName}
                onChange={e => setConfirmName(e.target.value)}
                placeholder={name}
                className="w-full bg-cluster-card border border-cluster-border rounded-lg px-3 py-2 text-cluster-text"
              />
            </div>
            {error && <div className="text-sm text-sev-crit">{error}</div>}
            <div className="flex justify-end gap-2">
              <button onClick={() => setModal(null)} className="px-3 py-1.5 text-sm text-cluster-muted hover:text-cluster-text">Cancel</button>
              <button
                onClick={() => doAction('delete', {})}
                disabled={loading || confirmName !== name}
                className="px-4 py-1.5 text-sm bg-sev-crit hover:opacity-90 text-white rounded-lg disabled:opacity-50"
              >
                {loading ? 'Deleting...' : 'Delete'}
              </button>
            </div>
          </div>
        </Modal>
      )}
    </>
  )
}
