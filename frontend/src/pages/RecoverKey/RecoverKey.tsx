import { useCallback, useEffect, useState, type FormEvent } from 'react'
import { Link } from 'react-router-dom'
import AuthShell from '../AuthShell/AuthShell'
import Button from '../../components/ui/Button/Button'
import TextField from '../../components/ui/TextField/TextField'
import PasswordField from '../../components/ui/PasswordField/PasswordField'
import Callout from '../../components/ui/Callout/Callout'
import { ApiError, getKeyRecoveryStatus, submitKeyShare, type KeyRecoveryStatus } from '../../lib/api'

// Shown while the hub's KMS key is missing. Each key holder signs in and
// submits their own recovery share; once enough different holders have,
// the hub rebuilds the key, checks it against its data and restarts.
function RecoverKey() {
  const [status, setStatus] = useState<KeyRecoveryStatus | null>(null)
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [totpCode, setTotpCode] = useState('')
  const [totpRequired, setTotpRequired] = useState(false)
  const [share, setShare] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [restarting, setRestarting] = useState(false)

  const refresh = useCallback(() => {
    getKeyRecoveryStatus()
      .then(setStatus)
      .catch(() => setStatus(null))
  }, [])

  useEffect(() => {
    refresh()
    const id = window.setInterval(refresh, 5000)
    return () => window.clearInterval(id)
  }, [refresh])

  // After the key is restored the server restarts; wait for it to answer
  // normally again, then go to the login page.
  useEffect(() => {
    if (!restarting) return
    const id = window.setInterval(async () => {
      try {
        const res = await fetch('/api/setup/status')
        const body = await res.json()
        if (res.ok && !body.kms_recovery_required) window.location.assign('/login')
      } catch {
        // still restarting
      }
    }, 2000)
    return () => window.clearInterval(id)
  }, [restarting])

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    setError('')
    setNotice('')
    setBusy(true)
    try {
      const res = await submitKeyShare({
        username: username.trim(),
        password,
        share: share.trim(),
        totp_code: totpRequired ? totpCode : undefined,
      })
      setStatus(res)
      setPassword('')
      setShare('')
      setTotpCode('')
      setTotpRequired(false)
      if (res.restored) {
        setRestarting(true)
      } else {
        setUsername('')
        setNotice('Share accepted. The next key holder can sign in and submit theirs.')
      }
    } catch (err) {
      if (err instanceof ApiError && err.message === 'totp_required') {
        setTotpRequired(true)
        setError('Enter the code from your authenticator app as well.')
      } else {
        setError(err instanceof ApiError ? err.message : 'Submitting the share failed.')
        refresh()
      }
    } finally {
      setBusy(false)
    }
  }

  const threshold = status?.threshold ?? 0
  const submitted = status?.submitted ?? 0

  if (restarting) {
    return (
      <AuthShell eyebrow="Key recovery" title="Key restored." subtitle="Scutum is restarting with the recovered key.">
        <Callout variant="success">
          Restored by {status?.holders.join(', ')}. You'll be taken to the login page when it's back. Rotate the key
          afterwards (Settings → Recovery) so the shares used here are retired.
        </Callout>
      </AuthShell>
    )
  }

  return (
    <AuthShell
      eyebrow="Key recovery"
      title="Restore the encryption key."
      subtitle="This hub's KMS key is missing, so its data can't be decrypted. Key holders restore it together: each one signs in and submits their own recovery share."
    >
      <Callout variant="warning">
        {threshold > 0
          ? `${submitted} of ${threshold} key holders have submitted a share.`
          : `${submitted} key holder${submitted === 1 ? ' has' : 's have'} submitted a share. The key is rebuilt as soon as enough shares are in.`}
        {status && status.holders.length > 0 && ` Submitted by: ${status.holders.join(', ')}.`}
      </Callout>
      {status?.deferred_auth && (
        <Callout variant="info">
          This hub's database is encrypted too, so key holders are checked (password and key-holder permission) once
          the key has been rebuilt.
        </Callout>
      )}
      {notice && <Callout variant="success">{notice}</Callout>}
      {error && <Callout variant="danger">{error}</Callout>}

      <form onSubmit={handleSubmit}>
        <TextField
          label="Username"
          id="username"
          autoComplete="username"
          value={username}
          disabled={busy}
          onChange={(e) => setUsername(e.target.value)}
        />
        <PasswordField
          label="Password"
          id="password"
          autoComplete="current-password"
          value={password}
          disabled={busy}
          onChange={(e) => setPassword(e.target.value)}
        />
        {totpRequired && (
          <TextField
            label="Authenticator code"
            id="totp"
            inputMode="numeric"
            maxLength={6}
            value={totpCode}
            disabled={busy}
            onChange={(e) => setTotpCode(e.target.value.replace(/\D/g, ''))}
          />
        )}
        <TextField
          label="Your recovery share"
          id="share"
          autoComplete="off"
          placeholder="scutum-erk-v1-…"
          value={share}
          disabled={busy}
          onChange={(e) => setShare(e.target.value)}
        />
        <Button type="submit" block disabled={busy || !username || !password || !share}>
          {busy ? 'Checking…' : 'Submit share'}
        </Button>
      </form>
      <p>
        <Link to="/faq">What are recovery shares?</Link>
      </p>
    </AuthShell>
  )
}

export default RecoverKey
