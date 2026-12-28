import { useState } from 'react'
import { FlaskConical, Upload } from 'lucide-react'
import Badge from '../../components/ui/Badge/Badge'
import Button from '../../components/ui/Button/Button'
import Callout from '../../components/ui/Callout/Callout'
import TextField from '../../components/ui/TextField/TextField'
import Table from '../../components/ui/Table/Table'
import {
  ApiError,
  deployPlaced,
  dryRunPlacement,
  type PlacedDeployResponse,
  type PlacementCandidate,
  type PlacementSpec,
} from '../../lib/api'
import styles from './Containers.module.css'

// Placement-based Compose deployment: the hub picks the nodes from a spec
// instead of the operator choosing one. Real endpoints:
// POST /docker/placement/dry-run and POST /docker/deploy-compose (JSON).

// "region=eu, gpu=true" → { region: "eu", gpu: "true" }
function parseLabels(text: string): Record<string, string> | undefined {
  const out: Record<string, string> = {}
  for (const part of text.split(',')) {
    const [k, ...rest] = part.split('=')
    const key = k.trim()
    if (key) out[key] = rest.join('=').trim()
  }
  return Object.keys(out).length ? out : undefined
}

function parseList(text: string): string[] | undefined {
  const items = text.split(',').map((s) => s.trim()).filter(Boolean)
  return items.length ? items : undefined
}

function parseNumber(text: string): number | undefined {
  const n = Number(text)
  return text.trim() !== '' && Number.isFinite(n) && n > 0 ? n : undefined
}

const STATUS_VARIANT = { selected: 'success', eligible: 'neutral', skipped: 'warning' } as const

function percent(v?: number) {
  return v === undefined ? '—' : `${Math.round(v)}%`
}

export default function PlacementDeploy({ file, onDeployed }: { file: File | null; onDeployed: () => void }) {
  const [name, setName] = useState('')
  const [replicas, setReplicas] = useState('1')
  const [requireLabels, setRequireLabels] = useState('')
  const [preferLabels, setPreferLabels] = useState('')
  const [nodeTypes, setNodeTypes] = useState('')
  const [groups, setGroups] = useState('')
  const [minCPU, setMinCPU] = useState('')
  const [minMem, setMinMem] = useState('')
  const [affinity, setAffinity] = useState('')
  const [antiAffinity, setAntiAffinity] = useState('')

  const [busy, setBusy] = useState<'' | 'dry' | 'deploy'>('')
  const [error, setError] = useState('')
  const [result, setResult] = useState<PlacedDeployResponse | null>(null)

  const nameValid = /^[a-z0-9][a-z0-9_-]{0,62}$/.test(name)

  function spec(): PlacementSpec {
    return {
      replicas: parseNumber(replicas),
      require_labels: parseLabels(requireLabels),
      prefer_labels: parseLabels(preferLabels),
      node_types: parseList(nodeTypes),
      groups: parseList(groups),
      min_free_cpu_percent: parseNumber(minCPU),
      min_free_memory_percent: parseNumber(minMem),
      affinity: parseList(affinity),
      anti_affinity: parseList(antiAffinity),
    }
  }

  async function run(kind: 'dry' | 'deploy') {
    setBusy(kind)
    setError('')
    try {
      if (kind === 'dry') {
        setResult((await dryRunPlacement({ name, placement: spec() })).body)
      } else {
        if (!file) return
        const { body } = await deployPlaced({ name, compose: await file.text(), placement: spec() })
        setResult(body)
        onDeployed()
      }
    } catch (e) {
      setResult(null)
      setError(e instanceof ApiError ? e.message : kind === 'dry' ? 'Dry run failed.' : 'Deploy failed.')
    } finally {
      setBusy('')
    }
  }

  const candidates: PlacementCandidate[] = result?.placement.candidates ?? []
  const failed = result?.deployments?.filter((d) => !d.ok) ?? []

  return (
    <>
      <div className={styles.deployFields}>
        <TextField
          label="Workload name"
          id="placementName"
          value={name}
          onChange={(e) => setName(e.target.value)}
          placeholder="web"
          hint="Compose project name: lowercase letters, digits, - and _"
        />
        <TextField label="Replicas (nodes)" id="placementReplicas" inputMode="numeric" value={replicas} onChange={(e) => setReplicas(e.target.value.replace(/\D/g, ''))} />
      </div>
      <div className={styles.deployFields}>
        <TextField label="Required labels" id="placementRequire" value={requireLabels} onChange={(e) => setRequireLabels(e.target.value)} placeholder="region=eu" />
        <TextField label="Preferred labels" id="placementPrefer" value={preferLabels} onChange={(e) => setPreferLabels(e.target.value)} placeholder="gpu=true" />
      </div>
      <div className={styles.deployFields}>
        <TextField label="Node types" id="placementTypes" value={nodeTypes} onChange={(e) => setNodeTypes(e.target.value)} placeholder="remote" hint="hub, remote — empty for any" />
        <TextField label="Node groups" id="placementGroups" value={groups} onChange={(e) => setGroups(e.target.value)} placeholder="edge" hint="Group names, comma-separated" />
      </div>
      <div className={styles.deployFields}>
        <TextField label="Min free CPU %" id="placementCPU" inputMode="numeric" value={minCPU} onChange={(e) => setMinCPU(e.target.value)} placeholder="20" />
        <TextField label="Min free memory %" id="placementMem" inputMode="numeric" value={minMem} onChange={(e) => setMinMem(e.target.value)} placeholder="20" />
      </div>
      <div className={styles.deployFields}>
        <TextField label="Affinity" id="placementAffinity" value={affinity} onChange={(e) => setAffinity(e.target.value)} placeholder="db" hint="Only nodes already running one of these workloads" />
        <TextField label="Anti-affinity" id="placementAnti" value={antiAffinity} onChange={(e) => setAntiAffinity(e.target.value)} placeholder="web" hint="Never on nodes running these workloads" />
      </div>

      {error && <Callout variant="danger">{error}</Callout>}
      {result && !result.placement.dry_run && result.placement.selected === 0 && (
        <Callout variant="warning">No node matches the placement, so nothing was deployed.</Callout>
      )}
      {result?.deployments && failed.length === 0 && result.deployments.length > 0 && (
        <Callout variant="success">
          Deployed {result.placement.workload} to {result.deployments.map((d) => d.node_name).join(', ')}.
        </Callout>
      )}
      {failed.map((d) => (
        <Callout key={d.node_id} variant="danger">
          {d.node_name}: {d.error}
        </Callout>
      ))}

      {result && (
        <Table>
          <thead>
            <tr>
              <th>Node</th>
              <th>Result</th>
              <th>Score</th>
              <th>Free CPU / mem</th>
              <th>Why</th>
            </tr>
          </thead>
          <tbody>
            {candidates.map((c) => (
              <tr key={c.node_id}>
                <td className="cell-name">{c.node_name}</td>
                <td>
                  <Badge variant={STATUS_VARIANT[c.status]}>{c.status}</Badge>
                </td>
                <td className="cell-muted">{c.status === 'skipped' ? '—' : c.score.toFixed(1)}</td>
                <td className="cell-muted">
                  {percent(c.free_cpu_percent)} / {percent(c.free_memory_percent)}
                </td>
                <td className="cell-muted">{(c.reasons ?? []).join('; ') || '—'}</td>
              </tr>
            ))}
          </tbody>
        </Table>
      )}

      <div className={styles.deployActions}>
        <Button type="button" variant="ghost" disabled={!nameValid || busy !== ''} onClick={() => run('dry')}>
          <FlaskConical size={14} />
          {busy === 'dry' ? 'Checking…' : 'Dry run'}
        </Button>
        <Button type="button" disabled={!nameValid || !file || busy !== ''} onClick={() => run('deploy')}>
          <Upload size={14} />
          {busy === 'deploy' ? 'Deploying…' : 'Deploy by placement'}
        </Button>
      </div>
    </>
  )
}
