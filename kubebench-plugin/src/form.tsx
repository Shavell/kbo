/**
 * Small form controls in KubeBench's look: they use the app's CSS classes
 * (kb-field, kb-input, kb-select, kb-checkbox), which external plugins
 * share with the built-in views.
 */
import { type ReactNode, useId } from 'react'

/** A labelled control with an optional help text and error. */
export function Field({
  label,
  help,
  error,
  children,
  id,
}: {
  label: string
  help?: ReactNode
  error?: string
  children: (props: { id: string; 'aria-describedby'?: string; 'aria-invalid'?: true }) => ReactNode
  id?: string
}) {
  const base = useId()
  const controlId = id ?? `${base}control`
  const helpId = help ? `${base}help` : undefined
  const errorId = error ? `${base}error` : undefined
  const describedBy = [errorId, helpId].filter(Boolean).join(' ') || undefined
  return (
    <div className={`kb-field kb-field--stacked${error ? ' kb-field--invalid' : ''}`}>
      <label htmlFor={controlId} className="kb-field__label">
        {label}
      </label>
      {help && (
        <div id={helpId} className="kb-field__help">
          {help}
        </div>
      )}
      {children({ id: controlId, 'aria-describedby': describedBy, ...(error ? { 'aria-invalid': true as const } : {}) })}
      {error && (
        <div id={errorId} className="kb-field__error" role="alert">
          <span className="codicon codicon-error" aria-hidden="true" />
          <span>{error}</span>
        </div>
      )}
    </div>
  )
}

/** A checkbox with a label and an optional description. */
export function Checkbox({
  label,
  description,
  checked,
  onChange,
  disabled,
}: {
  label: string
  description?: string
  checked: boolean
  onChange: (checked: boolean) => void
  disabled?: boolean
}) {
  const id = useId()
  return (
    <div className={`kb-checkbox${disabled ? ' kb-checkbox--disabled' : ''}`}>
      <input
        id={id}
        type="checkbox"
        className="kb-checkbox__box"
        checked={checked}
        disabled={disabled}
        aria-describedby={description ? `${id}description` : undefined}
        onChange={(event) => onChange(event.target.checked)}
      />
      <div className="kb-checkbox__text">
        <label htmlFor={id} className="kb-checkbox__label">
          {label}
        </label>
        {description && (
          <div id={`${id}description`} className="kb-checkbox__description">
            {description}
          </div>
        )}
      </div>
    </div>
  )
}

/**
 * The bandwidth field of the forms that create a Backup or a Restore: a
 * quantity of bytes per second, empty for no limit.
 */
export function BandwidthField({
  value,
  error,
  busy,
  onChange,
  t,
}: {
  value: string
  error?: string
  busy: boolean
  onChange: (value: string) => void
  t: (key: string) => string
}) {
  return (
    <Field label={t('form.bandwidth')} help={t('form.bandwidthHelp')} error={error}>
      {(a11y) => (
        <input
          {...a11y}
          className="kb-input kb-input--mono"
          value={value}
          placeholder={t('form.bandwidthNone')}
          disabled={busy}
          onChange={(event) => onChange(event.target.value)}
        />
      )}
    </Field>
  )
}

/** The vertical stack of a form's fields. */
export function FormStack({ children }: { children: ReactNode }) {
  return <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>{children}</div>
}

/** A short text in the description colour. */
export function Muted({ children }: { children: ReactNode }) {
  return <span style={{ color: 'var(--vscode-descriptionForeground)' }}>{children}</span>
}
