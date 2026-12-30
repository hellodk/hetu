'use client'

import { useState } from 'react'
import { Activity, Cloud, Copy, CheckCircle, Shield, Save, Loader2 } from 'lucide-react'
import { getApiUrl } from '@/lib/api'

const READ_ONLY_IAM_POLICY = {
  Version: '2012-10-17',
  Statement: [
    {
      Sid: 'HetuCloudTrailReadOnly',
      Effect: 'Allow',
      Action: [
        'cloudtrail:LookupEvents',
        'cloudtrail:DescribeTrails',
        'cloudtrail:GetTrailStatus',
      ],
      Resource: '*',
    },
    {
      Sid: 'HetuCloudWatchMonitoringReadOnly',
      Effect: 'Allow',
      Action: [
        'cloudwatch:GetMetricData',
        'cloudwatch:GetMetricStatistics',
        'cloudwatch:ListMetrics',
        'logs:FilterLogEvents',
        'logs:GetLogEvents',
        'logs:DescribeLogGroups',
        'logs:DescribeLogStreams',
      ],
      Resource: '*',
    },
    {
      Sid: 'HetuVPCFlowLogsReadOnly',
      Effect: 'Allow',
      Action: [
        'ec2:DescribeFlowLogs',
        's3:GetObject',
        's3:ListBucket',
      ],
      Resource: '*',
    },
    {
      Sid: 'HetuNetworkingCIDRAndEKSReadOnly',
      Effect: 'Allow',
      Action: [
        'eks:DescribeCluster',
        'eks:ListNodegroups',
        'eks:DescribeNodegroup',
        'ec2:DescribeVpcs',
        'ec2:DescribeSubnets',
        'ec2:DescribeSecurityGroups',
        'ec2:DescribeSecurityGroupRules',
        'ec2:DescribeNetworkAcls',
        'ec2:DescribeRouteTables',
        'ec2:DescribeNetworkInterfaces',
        'ec2:DescribeNatGateways',
        'ec2:DescribeInternetGateways',
        'ec2:DescribeVpcEndpoints',
        'ec2:DescribePrefixLists',
      ],
      Resource: '*',
    },
    {
      Sid: 'HetuIAMReadOnly',
      Effect: 'Allow',
      Action: [
        'iam:GetRole',
        'iam:ListRoles',
        'iam:ListAttachedRolePolicies',
        'iam:ListRolePolicies',
        'iam:GetRolePolicy',
        'iam:GetPolicy',
        'iam:GetPolicyVersion',
        'iam:ListInstanceProfiles',
      ],
      Resource: '*',
    },
    {
      Sid: 'HetuCostBudgetAndFinOpsReadOnly',
      Effect: 'Allow',
      Action: [
        'ce:GetCostAndUsage',
        'ce:GetCostForecast',
        'ce:GetDimensionValues',
        'ce:GetTags',
        'ce:GetCostCategories',
        'ce:GetAnomalies',
        'budgets:ViewBudget',
        'budgets:DescribeBudgets',
        'budgets:DescribeBudgetPerformanceHistory',
        'cur:DescribeReportDefinitions',
        'pricing:GetProducts',
      ],
      Resource: '*',
    },
  ],
}

export function TelemetryAndAWSSettings() {
  const [prometheusUrl, setPrometheusUrl] = useState('')
  const [promSaving, setPromSaving] = useState(false)
  const [promSaved, setPromSaved] = useState(false)
  const [promError, setPromError] = useState<string | null>(null)

  const [awsEnabled, setAwsEnabled] = useState(false)
  const [awsRegion, setAwsRegion] = useState('us-east-1')
  const [iamRoleArn, setIamRoleArn] = useState('')
  const [cloudTrailEnabled, setCloudTrailEnabled] = useState(true)
  const [cloudTrailSource, setCloudTrailSource] = useState('')
  const [cloudWatchEnabled, setCloudWatchEnabled] = useState(true)
  const [cloudWatchLogGroup, setCloudWatchLogGroup] = useState('')
  const [vpcFlowEnabled, setVpcFlowEnabled] = useState(true)
  const [vpcFlowSource, setVpcFlowSource] = useState('')
  const [policyCopied, setPolicyCopied] = useState(false)
  const [awsSaved, setAwsSaved] = useState(false)

  const saveTelemetry = async () => {
    setPromSaving(true)
    setPromError(null)
    setPromSaved(false)
    try {
      const yaml = `telemetry:\n  prometheusUrl: "${prometheusUrl.trim()}"\n`
      const res = await fetch(`${getApiUrl()}/api/v1/config`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ overrideYaml: yaml }),
      })
      if (!res.ok) {
        const text = await res.text()
        throw new Error(text || `HTTP ${res.status}`)
      }
      setPromSaved(true)
      setTimeout(() => setPromSaved(false), 3000)
    } catch (e: unknown) {
      setPromError(e instanceof Error ? e.message : 'Failed to save telemetry config')
    } finally {
      setPromSaving(false)
    }
  }

  const copyIAMPolicy = () => {
    navigator.clipboard.writeText(JSON.stringify(READ_ONLY_IAM_POLICY, null, 2))
    setPolicyCopied(true)
    setTimeout(() => setPolicyCopied(false), 2000)
  }

  const saveAwsCorrelation = () => {
    setAwsSaved(true)
    setTimeout(() => setAwsSaved(false), 2500)
  }

  return (
    <>
      {/* Telemetry (Prometheus / VictoriaMetrics) */}
      <div id="telemetry" className="glass-panel border border-cluster-border rounded-xl p-6 mb-6 scroll-mt-6">
        <h2 className="text-lg font-semibold text-cluster-text flex items-center gap-2 mb-1">
          <Activity className="w-5 h-5 text-accent" />
          Telemetry (Prometheus / VictoriaMetrics)
        </h2>
        <p className="text-sm text-cluster-muted mb-4">
          Powers all 5 optimizers (rightsizing, HPA, cluster bin-packing, CoreDNS, GC), anomaly detection, and RCA metric enrichment.
        </p>
        <div className="flex flex-col sm:flex-row gap-3">
          <input
            type="url"
            value={prometheusUrl}
            onChange={e => setPrometheusUrl(e.target.value)}
            placeholder="http://prometheus:9090 or http://victoriametrics:8428"
            className="flex-1 px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
          />
          <button
            onClick={saveTelemetry}
            disabled={promSaving || !prometheusUrl.trim()}
            className="btn-primary inline-flex items-center justify-center gap-1.5 text-sm whitespace-nowrap"
          >
            {promSaving ? <Loader2 className="w-4 h-4 animate-spin" /> : promSaved ? <CheckCircle className="w-4 h-4" /> : <Save className="w-4 h-4" />}
            {promSaved ? 'Saved' : 'Save Telemetry'}
          </button>
        </div>
        {promError && <p className="mt-2 text-xs text-sev-crit">{promError}</p>}
        <p className="mt-3 text-xs text-cluster-muted">
          To activate live scraping immediately in Compose/Helm, also set{' '}
          <code className="bg-cluster-border/50 px-1.5 py-0.5 rounded font-mono">PROMETHEUS_URL</code>{' '}
          on <code className="bg-cluster-border/50 px-1.5 py-0.5 rounded font-mono">hetu-analyzer</code> and restart.
        </p>
      </div>

      {/* AWS Event Correlation (Read-Only) */}
      <div id="aws-correlation" className="glass-panel border border-cluster-border rounded-xl p-6 mb-6 scroll-mt-6">
        <div className="flex items-start justify-between gap-4 mb-4">
          <div>
            <h2 className="text-lg font-semibold text-cluster-text flex items-center gap-2">
              <Cloud className="w-5 h-5 text-accent" />
              AWS Event Correlation (Read-Only)
            </h2>
            <p className="text-sm text-cluster-muted mt-1">
              Correlate Kubernetes incidents with AWS CloudTrail audit events, CloudWatch metrics/logs, and VPC Flow Logs using a least-privilege read-only IAM role.
            </p>
          </div>
          <label className="inline-flex items-center gap-2 text-sm text-cluster-text shrink-0 cursor-pointer">
            <input
              type="checkbox"
              checked={awsEnabled}
              onChange={e => setAwsEnabled(e.target.checked)}
              className="rounded border-cluster-border"
            />
            Enable
          </label>
        </div>

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4 mb-4">
          <div>
            <label className="block text-xs font-medium text-cluster-muted mb-1">AWS Region</label>
            <input
              type="text"
              value={awsRegion}
              onChange={e => setAwsRegion(e.target.value)}
              placeholder="us-east-1"
              className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text"
            />
          </div>
          <div>
            <label className="block text-xs font-medium text-cluster-muted mb-1">Read-Only IAM Role ARN (Optional — IRSA / AssumeRole)</label>
            <input
              type="text"
              value={iamRoleArn}
              onChange={e => setIamRoleArn(e.target.value)}
              placeholder="arn:aws:iam::123456789012:role/hetu-readonly-correlation"
              className="w-full px-3 py-2 bg-cluster-card border border-cluster-border rounded-lg text-sm font-mono text-cluster-text placeholder:text-cluster-muted"
            />
          </div>
        </div>

        {/* Sources */}
        <div className="grid grid-cols-1 md:grid-cols-3 gap-3 mb-5">
          <div className="p-3.5 bg-cluster-bg/60 border border-cluster-border rounded-xl space-y-2">
            <label className="flex items-center gap-2 text-sm font-medium text-cluster-text cursor-pointer">
              <input type="checkbox" checked={cloudTrailEnabled} onChange={e => setCloudTrailEnabled(e.target.checked)} />
              AWS CloudTrail
            </label>
            <input
              type="text"
              value={cloudTrailSource}
              onChange={e => setCloudTrailSource(e.target.value)}
              placeholder="Trail name or S3 bucket"
              className="w-full px-2.5 py-1.5 bg-cluster-card border border-cluster-border rounded-lg text-xs font-mono text-cluster-text placeholder:text-cluster-muted"
            />
          </div>

          <div className="p-3.5 bg-cluster-bg/60 border border-cluster-border rounded-xl space-y-2">
            <label className="flex items-center gap-2 text-sm font-medium text-cluster-text cursor-pointer">
              <input type="checkbox" checked={cloudWatchEnabled} onChange={e => setCloudWatchEnabled(e.target.checked)} />
              CloudWatch Monitoring
            </label>
            <input
              type="text"
              value={cloudWatchLogGroup}
              onChange={e => setCloudWatchLogGroup(e.target.value)}
              placeholder="/aws/eks/cluster-name"
              className="w-full px-2.5 py-1.5 bg-cluster-card border border-cluster-border rounded-lg text-xs font-mono text-cluster-text placeholder:text-cluster-muted"
            />
          </div>

          <div className="p-3.5 bg-cluster-bg/60 border border-cluster-border rounded-xl space-y-2">
            <label className="flex items-center gap-2 text-sm font-medium text-cluster-text cursor-pointer">
              <input type="checkbox" checked={vpcFlowEnabled} onChange={e => setVpcFlowEnabled(e.target.checked)} />
              VPC Flow Logs
            </label>
            <input
              type="text"
              value={vpcFlowSource}
              onChange={e => setVpcFlowSource(e.target.value)}
              placeholder="Log group or S3 bucket"
              className="w-full px-2.5 py-1.5 bg-cluster-card border border-cluster-border rounded-lg text-xs font-mono text-cluster-text placeholder:text-cluster-muted"
            />
          </div>
        </div>

        {/* Required IAM permissions documentation */}
        <div className="p-4 bg-cluster-bg/60 border border-cluster-border rounded-xl">
          <div className="flex flex-wrap items-center justify-between gap-2 mb-3">
            <div className="flex items-center gap-2 text-sm font-semibold text-cluster-text">
              <Shield className="w-4 h-4 text-sev-ok" />
              Required Read-Only IAM Permissions
            </div>
            <button
              onClick={copyIAMPolicy}
              className="btn-secondary inline-flex items-center gap-1.5 text-xs px-2.5 py-1"
            >
              {policyCopied ? <CheckCircle className="w-3.5 h-3.5 text-sev-ok" /> : <Copy className="w-3.5 h-3.5" />}
              {policyCopied ? 'Copied IAM JSON' : 'Copy IAM Policy JSON'}
            </button>
          </div>
          <ul className="space-y-1.5 text-xs text-cluster-muted mb-3">
            <li>
              <strong className="text-cluster-text">CloudTrail:</strong>{' '}
              <code className="font-mono">cloudtrail:LookupEvents</code>,{' '}
              <code className="font-mono">cloudtrail:DescribeTrails</code>,{' '}
              <code className="font-mono">cloudtrail:GetTrailStatus</code>
            </li>
            <li>
              <strong className="text-cluster-text">CloudWatch Monitoring &amp; Logs:</strong>{' '}
              <code className="font-mono">cloudwatch:GetMetricData</code>,{' '}
              <code className="font-mono">cloudwatch:GetMetricStatistics</code>,{' '}
              <code className="font-mono">cloudwatch:ListMetrics</code>,{' '}
              <code className="font-mono">logs:FilterLogEvents</code>,{' '}
              <code className="font-mono">logs:GetLogEvents</code>,{' '}
              <code className="font-mono">logs:DescribeLogGroups</code>,{' '}
              <code className="font-mono">logs:DescribeLogStreams</code>
            </li>
            <li>
              <strong className="text-cluster-text">VPC Flow Logs:</strong>{' '}
              <code className="font-mono">ec2:DescribeFlowLogs</code>,{' '}
              <code className="font-mono">s3:GetObject</code>,{' '}
              <code className="font-mono">s3:ListBucket</code>{' '}
              <span className="italic">(restrict S3 Resource ARN to your flow-log/trail bucket in production)</span>
            </li>
            <li>
              <strong className="text-cluster-text">Networking, CIDRs, Security Groups &amp; EKS:</strong>{' '}
              <code className="font-mono">eks:DescribeCluster</code>,{' '}
              <code className="font-mono">eks:ListNodegroups</code>,{' '}
              <code className="font-mono">eks:DescribeNodegroup</code>,{' '}
              <code className="font-mono">ec2:DescribeVpcs</code>,{' '}
              <code className="font-mono">ec2:DescribeSubnets</code>,{' '}
              <code className="font-mono">ec2:DescribeSecurityGroups</code>,{' '}
              <code className="font-mono">ec2:DescribeSecurityGroupRules</code>,{' '}
              <code className="font-mono">ec2:DescribeNetworkAcls</code>,{' '}
              <code className="font-mono">ec2:DescribeRouteTables</code>,{' '}
              <code className="font-mono">ec2:DescribeNetworkInterfaces</code>,{' '}
              <code className="font-mono">ec2:DescribeNatGateways</code>,{' '}
              <code className="font-mono">ec2:DescribeInternetGateways</code>,{' '}
              <code className="font-mono">ec2:DescribeVpcEndpoints</code>,{' '}
              <code className="font-mono">ec2:DescribePrefixLists</code>
            </li>
            <li>
              <strong className="text-cluster-text">IAM Roles &amp; Policies (read-only):</strong>{' '}
              <code className="font-mono">iam:GetRole</code>,{' '}
              <code className="font-mono">iam:ListRoles</code>,{' '}
              <code className="font-mono">iam:ListAttachedRolePolicies</code>,{' '}
              <code className="font-mono">iam:ListRolePolicies</code>,{' '}
              <code className="font-mono">iam:GetRolePolicy</code>,{' '}
              <code className="font-mono">iam:GetPolicy</code>,{' '}
              <code className="font-mono">iam:GetPolicyVersion</code>,{' '}
              <code className="font-mono">iam:ListInstanceProfiles</code>
            </li>
            <li>
              <strong className="text-cluster-text">Cost, Daily Budget Trends &amp; Top Spends (FinOps, read-only):</strong>{' '}
              <code className="font-mono">ce:GetCostAndUsage</code>,{' '}
              <code className="font-mono">ce:GetCostForecast</code>,{' '}
              <code className="font-mono">ce:GetDimensionValues</code>,{' '}
              <code className="font-mono">ce:GetTags</code>,{' '}
              <code className="font-mono">ce:GetCostCategories</code>,{' '}
              <code className="font-mono">ce:GetAnomalies</code>,{' '}
              <code className="font-mono">budgets:ViewBudget</code>,{' '}
              <code className="font-mono">budgets:DescribeBudgets</code>,{' '}
              <code className="font-mono">budgets:DescribeBudgetPerformanceHistory</code>,{' '}
              <code className="font-mono">cur:DescribeReportDefinitions</code>,{' '}
              <code className="font-mono">pricing:GetProducts</code>{' '}
              <span className="italic">(note: per-service/namespace CPU &amp; memory consumption comes from Prometheus/VictoriaMetrics — no extra AWS permission needed)</span>
            </li>
            <li>
              <strong className="text-cluster-text">AssumeRole / IRSA (optional):</strong>{' '}
              grant <code className="font-mono">sts:AssumeRole</code> on the read-only role ARN above — no write or delete permissions are required.
            </li>
          </ul>
          <pre className="text-[11px] font-mono text-cluster-text bg-cluster-card border border-cluster-border rounded-lg p-3 overflow-x-auto max-h-48">
            {JSON.stringify(READ_ONLY_IAM_POLICY, null, 2)}
          </pre>
        </div>

        <div className="mt-4 flex items-center gap-3">
          <button onClick={saveAwsCorrelation} className="btn-primary inline-flex items-center gap-1.5 text-sm">
            {awsSaved ? <CheckCircle className="w-4 h-4" /> : <Save className="w-4 h-4" />}
            {awsSaved ? 'Draft Saved' : 'Save AWS Correlation Config'}
          </button>
          <span className="text-xs text-cluster-muted">
            Provisioned as read-only config schema — connect IAM Role / IRSA in Helm values or env vars to activate live AWS polling.
          </span>
        </div>
      </div>
    </>
  )
}
