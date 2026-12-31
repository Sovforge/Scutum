import { useEffect, useState, type FormEvent } from 'react'
import { Link, useNavigate } from 'react-router-dom'
import { ShieldCheck } from 'lucide-react'
import AuthShell from '../AuthShell/AuthShell'
import Button from '../../components/ui/Button/Button'
import TextField from '../../components/ui/TextField/TextField'
import PasswordField from '../../components/ui/PasswordField/PasswordField'
import Checkbox from '../../components/ui/Checkbox/Checkbox'
import Callout from '../../components/ui/Callout/Callout'
import { ApiError, getSSOProviders, login, setToken, ssoTotp, type SSOProvider } from '../../lib/api'
import styles from './Login.module.css'

// Reason codes the SSO callback sends back as #sso-error=<code>.
const SSO_ERRORS: Record<string, string> = {
  access_denied: 'Sign-in was cancelled at the identity provider.',
  invalid_state: 'The sign-in link expired or was opened in a different browser. Please try again.',
  provider_unavailable: 'The identity provider could not be reached. Please try again later.',
  provider_error: 'The identity provider refused the sign-in.',
  exchange_failed: 'The identity provider did not accept the sign-in. Please try again.',
  userinfo_failed: 'Could not read your profile from the identity provider.',
  account_failed: 'Signed in, but your Scutum account could not be set up. Contact an administrator.',
  account_locked: 'This account is locked after repeated failed logins. An administrator has to unlock it.',
  account_disabled: 'This account is disabled. Contact an administrator.',
  token_failed: 'Signed in, but no session could be issued. Please try again.',
}

function Login() {
  const navigate = useNavigate()
  const [identity, setIdentity] = useState('')
  const [password, setPassword] = useState('')
  const [remember, setRemember] = useState(false)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const [ssoProviders, setSsoProviders] = useState<SSOProvider[]>([])

  const [totpRequired, setTotpRequired] = useState(false)
  const [totpCode, setTotpCode] = useState('')
  // Pending session from an SSO login that still needs the TOTP code.
  const [ssoPending, setSsoPending] = useState('')

  useEffect(() => {
    const hash = window.location.hash
    if (hash.startsWith('#sso-token=')) {
      const params = new URLSearchParams(hash.slice(1))
      history.replaceState(null, '', window.location.pathname + window.location.search)
      setToken(params.get('sso-token') ?? '')
      // The cluster requires MFA and this account has none yet: the session
      // can only set it up.
      if (params.get('mfa-setup') === '1') {
        navigate('/account', { replace: true, state: { forceMfaSetup: true } })
      } else {
        navigate('/dashboard', { replace: true })
      }
      return
    }
    // SSO succeeded, but the account has TOTP enabled: ask for a code.
    if (hash.startsWith('#sso-totp=')) {
      setSsoPending(hash.slice('#sso-totp='.length))
      history.replaceState(null, '', window.location.pathname + window.location.search)
      setTotpRequired(true)
    }
    if (hash.startsWith('#sso-error=')) {
      const code = decodeURIComponent(hash.slice('#sso-error='.length))
      history.replaceState(null, '', window.location.pathname + window.location.search)
      setError(SSO_ERRORS[code] ?? 'Single sign-on failed. Please try again.')
    }
    getSSOProviders()
      .then(setSsoProviders)
      .catch(() => setSsoProviders([]))
  }, [navigate])

  async function handleSubmit(e: FormEvent) {
    e.preventDefault()
    if (!identity || !password) {
      setError('Both fields are required.')
      return
    }
    setError('')
    setLoading(true)
    try {
      const res = await login(identity, password)
      if (res.totp_required) {
        setTotpRequired(true)
        return
      }
      setToken(res.token!)
      if (res.mfa_setup_required) {
        navigate('/account', { state: { forceMfaSetup: true } })
      } else {
        navigate('/dashboard')
      }
    } catch (e) {
      // The API answers 401 totp_required when the password is right and
      // an authenticator code is needed.
      if (e instanceof ApiError && e.code === 'totp_required') {
        setTotpRequired(true)
        return
      }
      setError(e instanceof ApiError ? e.message : 'Invalid credentials.')
    } finally {
      setLoading(false)
    }
  }

  async function handleTotpSubmit(e: FormEvent) {
    e.preventDefault()
    if (totpCode.length !== 6) return
    setError('')
    setLoading(true)
    try {
      const res = ssoPending ? await ssoTotp(ssoPending, totpCode) : await login(identity, password, totpCode)
      setToken(res.token!)
      navigate('/dashboard')
    } catch (e) {
      setError(e instanceof ApiError ? e.message : 'Invalid code.')
      setTotpCode('')
    } finally {
      setLoading(false)
    }
  }

  return (
    <AuthShell
      eyebrow="Access Control"
      title="Log in."
      subtitle="Authenticate against your own instance — nothing about this request leaves your mesh."
    >
      {error && <Callout variant="danger">{error}</Callout>}

      {!totpRequired ? (
        <form onSubmit={handleSubmit}>
          <TextField
            label="Email or username"
            id="identity"
            autoComplete="username"
            placeholder="admin@scutum.local"
            value={identity}
            disabled={loading}
            onChange={(e) => setIdentity(e.target.value)}
          />
          <PasswordField
            label={
              <span className={styles.passwordLabel}>
                Password
                <Link to="/forgot" className={styles.forgotLink}>
                  Forgot?
                </Link>
              </span>
            }
            id="password"
            autoComplete="current-password"
            value={password}
            disabled={loading}
            onChange={(e) => setPassword(e.target.value)}
          />

          <Checkbox checked={remember} onChange={(e) => setRemember(e.target.checked)}>
            Remember this device for 30 days
          </Checkbox>

          <Button type="submit" block disabled={loading}>
            {loading ? 'Signing in…' : 'Sign In'}
          </Button>
        </form>
      ) : (
        <form onSubmit={handleTotpSubmit}>
          <div className={styles.mfaCard}>
            <div className={styles.mfaIcon}>
              <ShieldCheck size={20} />
            </div>
            <p className={styles.mfaLabel}>Enter the 6-digit code from your authenticator app</p>
            <input
              className={styles.mfaInput}
              inputMode="numeric"
              maxLength={6}
              placeholder="000000"
              autoFocus
              disabled={loading}
              value={totpCode}
              onChange={(e) => setTotpCode(e.target.value.replace(/\D/g, ''))}
            />
          </div>
          <Button type="submit" block disabled={loading || totpCode.length !== 6}>
            {loading ? 'Verifying…' : 'Verify'}
          </Button>
          <Button
            type="button"
            variant="ghost"
            block
            className={styles.backBtn}
            disabled={loading}
            onClick={() => {
              setTotpRequired(false)
              setTotpCode('')
              setSsoPending('')
            }}
          >
            Back
          </Button>
        </form>
      )}

      {!totpRequired && ssoProviders.length > 0 && (
        <>
          <div className={styles.ssoDivider}>
            <span />
            <span>or continue with</span>
            <span />
          </div>
          <div className={styles.ssoButtons}>
            {ssoProviders.map((p) => (
              <a key={p.id} className={styles.ssoBtn} href={`/api/auth/sso/${p.id}`}>
                {p.name}
              </a>
            ))}
          </div>
        </>
      )}
    </AuthShell>
  )
}

export default Login
