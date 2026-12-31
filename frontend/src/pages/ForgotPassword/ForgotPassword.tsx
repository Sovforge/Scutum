import { useMemo, useState, type FormEvent } from 'react'
import { Link } from 'react-router-dom'
import AuthShell from '../AuthShell/AuthShell'
import Button from '../../components/ui/Button/Button'
import TextField from '../../components/ui/TextField/TextField'
import PasswordField from '../../components/ui/PasswordField/PasswordField'
import Callout from '../../components/ui/Callout/Callout'
import { ApiError, forgotPassword } from '../../lib/api'
import styles from './ForgotPassword.module.css'

function passwordStrength(pw: string) {
  let score = 0
  if (pw.length >= 12) score++
  if (/[A-Z]/.test(pw)) score++
  if (/[0-9]/.test(pw)) score++
  if (/[^A-Za-z0-9]/.test(pw)) score++
  const colors = ['#ef4444', '#f97316', '#eab308', '#22c55e']
  return { pct: (score / 4) * 100, color: colors[score - 1] ?? 'var(--ink-line-strong)' }
}

function ForgotPassword() {
  const [step, setStep] = useState<1 | 2>(1)
  const [username, setUsername] = useState('')
  const [recoveryCode, setRecoveryCode] = useState('')
  const [newPassword, setNewPassword] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState('')
  const [success, setSuccess] = useState(false)
  const [loading, setLoading] = useState(false)

  const strength = useMemo(() => passwordStrength(newPassword), [newPassword])
  const canSubmit =
    newPassword.length >= 12 &&
    newPassword === confirm &&
    recoveryCode.trim().length > 0

  function nextStep(e: FormEvent) {
    e.preventDefault()
    if (!username.trim()) {
      setError('Username is required.')
      return
    }
    setError('')
    setStep(2)
  }

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (newPassword !== confirm) {
      setError('Passwords do not match.')
      return
    }
    if (!canSubmit) return
    setError('')
    setLoading(true)
    try {
      await forgotPassword({
        username,
        new_password: newPassword,
        recovery_code: recoveryCode.trim(),
      })
      setSuccess(true)
    } catch (e) {
      setError(e instanceof ApiError ? e.message : 'Reset failed. Check your code and try again.')
    } finally {
      setLoading(false)
    }
  }

  if (success) {
    return (
      <AuthShell eyebrow="Access Control" title="Reset password.">
        <Callout variant="success">
          Password updated.{' '}
          <Link to="/login" className={styles.link}>
            Sign in
          </Link>
        </Callout>
      </AuthShell>
    )
  }

  return (
    <AuthShell
      eyebrow="Access Control"
      title="Reset password."
      subtitle="Use one of your recovery codes to set a new password. No codes? Ask an administrator to reset it."
    >
      {error && <Callout variant="danger">{error}</Callout>}

      {step === 1 ? (
        <form onSubmit={nextStep}>
          <TextField
            label="Username"
            id="username"
            value={username}
            onChange={(e) => setUsername(e.target.value)}
            placeholder="admin"
            autoComplete="username"
          />

          <Button type="submit" block>
            Continue
          </Button>
          <Link to="/login" className={styles.backLink}>
            Back to sign in
          </Link>
        </form>
      ) : (
        <form onSubmit={submit}>
          <TextField
            label="Recovery code"
            id="recoveryCode"
            value={recoveryCode}
            onChange={(e) => setRecoveryCode(e.target.value)}
            placeholder="xxxx-xxxx-xxxx-xxxx"
            autoComplete="off"
            spellCheck={false}
            hint="One of the recovery codes you saved. Each code works once."
            disabled={loading}
          />

          <PasswordField
            label="New password"
            id="newPassword"
            value={newPassword}
            onChange={(e) => setNewPassword(e.target.value)}
            autoComplete="new-password"
            disabled={loading}
            hint={
              <div className={styles.strengthTrack}>
                <div className={styles.strengthBar} style={{ width: `${strength.pct}%`, background: strength.color }} />
              </div>
            }
          />

          <TextField
            label="Confirm new password"
            id="confirm"
            type="password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
            autoComplete="new-password"
            disabled={loading}
          />

          <Button type="submit" block disabled={!canSubmit || loading}>
            {loading ? 'Resetting…' : 'Reset password'}
          </Button>
          <Button type="button" variant="ghost" block className={styles.backBtn} disabled={loading} onClick={() => setStep(1)}>
            Back
          </Button>
        </form>
      )}
    </AuthShell>
  )
}

export default ForgotPassword
