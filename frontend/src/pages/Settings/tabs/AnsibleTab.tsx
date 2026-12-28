import { useEffect, useState } from 'react'
import { Copy, Download, KeyRound } from 'lucide-react'
import Button from '../../../components/ui/Button/Button'
import Callout from '../../../components/ui/Callout/Callout'
import Section from '../../../components/ui/Section/Section'
import Table from '../../../components/ui/Table/Table'
import { useToast } from '../../../components/ui/Toast/ToastProvider'
import {
  ApiError,
  createToken,
  downloadAnsibleInventoryScript,
  getAnsibleInventory,
  listTokens,
  type AnsibleInventory,
  type APIKeyRecord,
} from '../../../lib/api'
import styles from '../Settings.module.css'

// Real endpoints: GET /ansible/inventory (dynamic-inventory JSON) and
// GET /ansible/inventory.py (the wrapper script), both nodes:read and
// accepting an API key in X-API-Key. Scutum only serves the inventory; the
// operator runs Ansible on their own control node.

const KEY_NAME = 'ansible-inventory'

function CopyButton({ text, label }: { text: string; label: string }) {
  const toast = useToast()
  return (
    <button
      type="button"
      className={styles.copyBtn}
      aria-label={label}
      onClick={async () => {
        try {
          await navigator.clipboard.writeText(text)
          toast('Copied to clipboard')
        } catch {
          /* clipboard permission denied */
        }
      }}
    >
      <Copy size={14} />
    </button>
  )
}

function AnsibleTab() {
  const toast = useToast()
  const [inventory, setInventory] = useState<AnsibleInventory | null>(null)
  const [keys, setKeys] = useState<APIKeyRecord[]>([])
  const [apiError, setApiError] = useState('')
  const [creatingKey, setCreatingKey] = useState(false)
  const [revealedKey, setRevealedKey] = useState<string | null>(null)

  const endpoint = `${window.location.origin}/api/ansible/inventory`

  useEffect(() => {
    getAnsibleInventory()
      .then(setInventory)
      .catch((e) => setApiError(e instanceof ApiError ? e.message : 'Failed to load the inventory'))
    listTokens()
      .then(setKeys)
      .catch(() => setKeys([]))
  }, [])

  async function createKey() {
    setCreatingKey(true)
    try {
      const res = await createToken(KEY_NAME)
      setRevealedKey(res.key)
      setKeys(await listTokens().catch(() => keys))
    } catch (e) {
      toast(e instanceof ApiError ? e.message : 'Failed to create an API key', 'danger')
    } finally {
      setCreatingKey(false)
    }
  }

  async function download() {
    try {
      await downloadAnsibleInventoryScript()
    } catch (e) {
      toast(e instanceof ApiError ? e.message : 'Download failed', 'danger')
    }
  }

  const ansibleKey = keys.find((k) => k.name === KEY_NAME)
  const usage = `export SCUTUM_API_KEY=<your API key>
export SCUTUM_INSECURE=1   # only if the hub uses a self-signed certificate
ansible-inventory -i scutum_inventory.py --graph
ansible-playbook -i scutum_inventory.py site.yml`
  const ansibleCfg = `[defaults]
inventory = ./scutum_inventory.py`
  const curl = `curl -H "X-API-Key: $SCUTUM_API_KEY" ${endpoint}`

  const hostvars = inventory?._meta?.hostvars ?? {}
  const hosts = Object.keys(hostvars).sort()
  const groupsOf = (host: string) =>
    Object.entries(inventory ?? {})
      .filter(([name, g]) => name !== '_meta' && name !== 'all' && (g as { hosts?: string[] }).hosts?.includes(host))
      .map(([name]) => name)
      .sort()

  return (
    <>
      <Section title="Ansible inventory">
        <p className={styles.sectionText}>
          Use Scutum as the inventory for your own Ansible playbooks. Hosts are reached by their mesh (WireGuard) IP, so the
          machine running Ansible must be on the mesh. Scutum only provides the inventory; it never runs playbooks.
        </p>
        <div className={styles.endpointRow}>
          <span className={styles.mono}>{endpoint}</span>
        </div>
      </Section>

      <Section
        title="1. API key"
        action={
          <Button variant="ghost" onClick={createKey} disabled={creatingKey}>
            <KeyRound size={14} />
            {creatingKey ? 'Creating…' : ansibleKey ? 'Create another key' : 'Create API key'}
          </Button>
        }
      >
        <p className={styles.sectionText}>
          {ansibleKey
            ? `You already have an API key named "${KEY_NAME}". Its value is only shown when it is created.`
            : 'Ansible authenticates with an API key. It acts with your permissions, so you need nodes:read.'}
        </p>
        {revealedKey && (
          <div className={styles.calloutWrap}>
            <Callout variant="danger">Copy this key now — it won't be shown again.</Callout>
            <div className={styles.tokenReveal}>
              <span className={styles.mono}>{revealedKey}</span>
              <CopyButton text={revealedKey} label="Copy API key" />
              <Button variant="ghost" onClick={() => setRevealedKey(null)}>
                Done
              </Button>
            </div>
          </div>
        )}
      </Section>

      <Section
        title="2. Inventory script"
        action={
          <Button variant="ghost" onClick={download}>
            <Download size={14} />
            Download scutum_inventory.py
          </Button>
        }
      >
        <p className={styles.sectionText}>Put the script next to your playbooks, make it executable, and point Ansible at it:</p>
        <div className={styles.snippet}>
          {usage}
          <CopyButton text={usage} label="Copy usage" />
        </div>
        <p className={styles.sectionText}>Or set it as the default inventory in ansible.cfg:</p>
        <div className={styles.snippet}>
          {ansibleCfg}
          <CopyButton text={ansibleCfg} label="Copy ansible.cfg" />
        </div>
        <p className={styles.sectionText}>The raw inventory JSON:</p>
        <div className={styles.snippet}>
          {curl}
          <CopyButton text={curl} label="Copy curl command" />
        </div>
      </Section>

      <Section title="Current inventory">
        {apiError ? (
          <Callout variant="danger">{apiError}</Callout>
        ) : !inventory ? (
          <div className={styles.loadingRow}>Loading…</div>
        ) : hosts.length === 0 ? (
          <p className={styles.sectionText}>No approved nodes with a mesh address yet.</p>
        ) : (
          <Table>
            <thead>
              <tr>
                <th>Host</th>
                <th>ansible_host</th>
                <th>Groups</th>
              </tr>
            </thead>
            <tbody>
              {hosts.map((h) => (
                <tr key={h}>
                  <td className="cell-name">{h}</td>
                  <td className="cell-muted">{String(hostvars[h].ansible_host ?? '')}</td>
                  <td className="cell-muted">{groupsOf(h).join(', ')}</td>
                </tr>
              ))}
            </tbody>
          </Table>
        )}
        <p className={styles.sectionText}>
          Groups come from node types, node groups and labels (<code>key_value</code>). Labels also become host vars; set
          labels such as <code>ansible_user</code> or <code>ansible_port</code> on a node to control how Ansible connects.
        </p>
      </Section>
    </>
  )
}

export default AnsibleTab
