/**
 * The "New backup" and "New restore" forms. Both create the object through
 * KubeBench's apply route, so the user's role decides and the audit log
 * records it; a restore asks for confirmation before it starts.
 */
import { useState } from 'react'
import { Checkbox, Field, FormStack } from './form'
import {
  APPLICATION_KINDS,
  type ApplicationKind,
  backupFromForm,
  datastoreByDefault,
  generatedName,
  invalidNamespaces,
  mappingProblems,
  type NamespacePair,
  parseApplication,
  parseBandwidth,
  restoreFromForm,
  splitNamespaces,
  ttlHours,
  validName,
} from './forms'
import { applyObject, type KboObject, listObjects, openBackup, openList, PLUGIN_ID, topic } from './kbo'
import { newestFirst, restorable, storageBlock } from './status'

/** The bandwidth field of both forms: a quantity of bytes per second, empty for no limit. */
function BandwidthField({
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

function FooterButtons({ busy, cancel, submit, onCancel }: { busy: boolean; cancel: string; submit: string; onCancel: () => void }) {
  return (
    <>
      <button type="button" className="kb-button kb-button--secondary" onClick={onCancel} disabled={busy}>
        {cancel}
      </button>
      <button type="submit" className="kb-button" disabled={busy}>
        {submit}
      </button>
    </>
  )
}

/** Why a storage cannot receive a backup now, or undefined when it can. */
function storageBlocked(s: KboObject, t: (key: string) => string): string | undefined {
  const block = storageBlock(s)
  if (block === 'readOnly') return t('backupForm.storageReadOnly')
  if (block === 'notReady') return t('backupForm.storageNotReady')
  return undefined
}

/** The "New backup" form. `storage` preselects a storage. */
export function NewBackupDialog({ storage, onClose }: { storage?: string; onClose: () => void }) {
  const { data, i18n, ui } = window.KubeBench
  const t = i18n.useTranslation(PLUGIN_ID)
  const storages = data.usePluginQuery(() => listObjects('BackupStorage'), [], { topics: [topic('BackupStorage')] })

  const [name, setName] = useState('')
  const [chosen, setChosen] = useState(storage ?? '')
  const [namespacesText, setNamespacesText] = useState('')
  const [appKind, setAppKind] = useState<ApplicationKind | ''>('')
  const [appText, setAppText] = useState('')
  const [datastore, setDatastore] = useState<boolean | null>(null)
  const [manifests, setManifests] = useState(true)
  const [volumes, setVolumes] = useState(true)
  const [ttl, setTtl] = useState('')
  const [ttlUnit, setTtlUnit] = useState<'h' | 'd'>('d')
  const [bandwidthText, setBandwidthText] = useState('')
  const [busy, setBusy] = useState(false)
  const [submitted, setSubmitted] = useState(false)

  const items = storages.data?.items ?? []
  const usable = items.filter((s) => !storageBlocked(s, t))
  const selected = chosen || (usable.length === 1 ? usable[0].metadata.name : '')
  const namespaces = splitNamespaces(namespacesText)
  const application = appKind ? parseApplication(appKind, appText) : undefined
  const withDatastore = datastore ?? datastoreByDefault(namespaces, Boolean(appKind))
  const hours = ttlHours(ttl, ttlUnit)
  const bandwidth = parseBandwidth(bandwidthText)
  const generated = generatedName(selected || 'backup')

  const errors = {
    name: name && !validName(name) ? t('form.nameInvalid') : undefined,
    storage: !selected ? t('backupForm.storageRequired') : undefined,
    namespaces: invalidNamespaces(namespaces, true).length
      ? t('form.namespacesInvalid', { names: invalidNamespaces(namespaces, true).join(', ') })
      : undefined,
    application: appKind && !application ? t('backupForm.applicationInvalid') : undefined,
    parts: !withDatastore && !manifests && !volumes ? t('backupForm.noParts') : undefined,
    ttl: hours === undefined ? t('backupForm.ttlInvalid') : undefined,
    bandwidth: bandwidth === undefined ? t('form.bandwidthInvalid') : undefined,
  }
  const valid = !Object.values(errors).some(Boolean)
  const shown = (error?: string) => (submitted ? error : undefined)

  const submit = async () => {
    setSubmitted(true)
    if (!valid || busy) return
    const objectName = name || generated
    setBusy(true)
    try {
      await applyObject(
        backupFromForm({
          name: objectName,
          storage: selected,
          namespaces,
          datastore: withDatastore,
          manifests,
          volumes,
          ttlHours: hours ?? 0,
          application,
          bandwidth,
        }),
      )
    } catch (error) {
      ui.notify.error(error)
      setBusy(false)
      return
    }
    ui.notify.success(t('backupForm.created', { name: objectName }), {
      action: { label: t('form.open'), run: () => openBackup(objectName) },
    })
    onClose()
  }

  return (
    <ui.Dialog
      open
      size="medium"
      icon="archive"
      title={t('backupForm.title')}
      description={t('backupForm.description')}
      busy={busy}
      onClose={onClose}
      onSubmit={() => void submit()}
      footer={<FooterButtons busy={busy} cancel={t('form.cancel')} submit={t('backupForm.submit')} onCancel={onClose} />}
    >
      <FormStack>
        <Field label={t('backupForm.storage')} error={shown(errors.storage) ?? (storages.error ?? undefined)}>
          {(a11y) => (
            <select
              {...a11y}
              className="kb-select"
              value={selected}
              disabled={busy || !storages.data}
              onChange={(event) => setChosen(event.target.value)}
            >
              <option value="" disabled>
                {storages.data ? (usable.length ? t('form.choose') : t('backupForm.storageNone')) : t('list.loading')}
              </option>
              {items.map((s) => {
                const blocked = storageBlocked(s, t)
                const notes = [s.status?.target, s.status?.encrypted ? t('encrypted') : undefined, blocked].filter(Boolean)
                return (
                  <option key={s.metadata.name} value={s.metadata.name} disabled={Boolean(blocked)}>
                    {s.metadata.name}
                    {notes.length ? ` (${notes.join(', ')})` : ''}
                  </option>
                )
              })}
            </select>
          )}
        </Field>
        <Field label={t('form.namespaces')} help={t('backupForm.namespacesHelp')} error={shown(errors.namespaces)}>
          {(a11y) => (
            <input
              {...a11y}
              className="kb-input kb-input--mono"
              value={namespacesText}
              placeholder={t('form.namespacesPlaceholder')}
              disabled={busy}
              onChange={(event) => setNamespacesText(event.target.value)}
            />
          )}
        </Field>
        <Field label={t('backupForm.application')} help={t('backupForm.applicationHelp')} error={shown(errors.application)}>
          {(a11y) => (
            <div className="kb-input-group">
              <select
                className="kb-select"
                aria-label={t('backupForm.applicationKind')}
                value={appKind}
                disabled={busy}
                onChange={(event) => setAppKind(event.target.value as ApplicationKind | '')}
              >
                <option value="">{t('backupForm.applicationNone')}</option>
                {APPLICATION_KINDS.map((kind) => (
                  <option key={kind} value={kind}>
                    {kind === 'HelmRelease' ? t('backupForm.helmRelease') : kind}
                  </option>
                ))}
              </select>
              <input
                {...a11y}
                className="kb-input kb-input--mono"
                value={appText}
                placeholder={t('backupForm.applicationPlaceholder')}
                disabled={busy || !appKind}
                onChange={(event) => setAppText(event.target.value)}
              />
            </div>
          )}
        </Field>
        <div role="group" aria-label={t('backupForm.parts')} style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          <span className="kb-field__label">{t('backupForm.parts')}</span>
          <Checkbox
            label={t('backupForm.datastore')}
            description={t('backupForm.datastoreHelp')}
            checked={withDatastore}
            disabled={busy}
            onChange={setDatastore}
          />
          <Checkbox
            label={t('backupForm.manifests')}
            description={t('backupForm.manifestsHelp')}
            checked={manifests}
            disabled={busy}
            onChange={setManifests}
          />
          <Checkbox
            label={t('backupForm.volumes')}
            description={t('backupForm.volumesHelp')}
            checked={volumes}
            disabled={busy}
            onChange={setVolumes}
          />
          {shown(errors.parts) && (
            <div className="kb-field__error" role="alert">
              <span className="codicon codicon-error" aria-hidden="true" />
              <span>{errors.parts}</span>
            </div>
          )}
        </div>
        <Field label={t('backupForm.ttl')} help={t('backupForm.ttlHelp')} error={shown(errors.ttl)}>
          {(a11y) => (
            <div className="kb-input-group">
              <input
                {...a11y}
                className="kb-input"
                type="number"
                min={0}
                step={1}
                value={ttl}
                placeholder={t('backupForm.ttlNone')}
                disabled={busy}
                onChange={(event) => setTtl(event.target.value)}
              />
              <select
                className="kb-select"
                style={{ width: 'auto' }}
                aria-label={t('backupForm.ttlUnit')}
                value={ttlUnit}
                disabled={busy}
                onChange={(event) => setTtlUnit(event.target.value as 'h' | 'd')}
              >
                <option value="d">{t('backupForm.days')}</option>
                <option value="h">{t('backupForm.hours')}</option>
              </select>
            </div>
          )}
        </Field>
        <BandwidthField value={bandwidthText} error={shown(errors.bandwidth)} busy={busy} onChange={setBandwidthText} t={t} />
        <Field label={t('form.name')} help={t('form.nameHelp')} error={shown(errors.name)}>
          {(a11y) => (
            <input
              {...a11y}
              className="kb-input kb-input--mono"
              value={name}
              placeholder={generated}
              disabled={busy}
              onChange={(event) => setName(event.target.value.trim())}
            />
          )}
        </Field>
      </FormStack>
    </ui.Dialog>
  )
}

/** The "New restore" form. `backup` preselects a backup. */
export function NewRestoreDialog({ backup, onClose }: { backup?: string; onClose: () => void }) {
  const { data, i18n, ui } = window.KubeBench
  const t = i18n.useTranslation(PLUGIN_ID)
  const backups = data.usePluginQuery(() => listObjects('Backup'), [], { topics: [topic('Backup')] })

  const [name, setName] = useState('')
  const [chosen, setChosen] = useState(backup ?? '')
  const [namespacesText, setNamespacesText] = useState('')
  const [mapping, setMapping] = useState<NamespacePair[]>([])
  const [policy, setPolicy] = useState<'Skip' | 'Update'>('Skip')
  const [volumes, setVolumes] = useState(true)
  const [bandwidthText, setBandwidthText] = useState('')
  const [busy, setBusy] = useState(false)
  const [submitted, setSubmitted] = useState(false)
  const [confirming, setConfirming] = useState(false)

  const items = newestFirst((backups.data?.items ?? []).filter((b) => restorable(b.status?.phase)))
  const namespaces = splitNamespaces(namespacesText)
  const bandwidth = parseBandwidth(bandwidthText)
  const generated = generatedName(chosen || 'restore')

  const mappingErrors = mappingProblems(mapping).map((problem, index) =>
    problem === 'invalid'
      ? t('restoreForm.mappingInvalid')
      : problem === 'duplicate'
        ? t('restoreForm.mappingDuplicate', { namespace: mapping[index].from })
        : undefined,
  )
  const errors = {
    name: name && !validName(name) ? t('form.nameInvalid') : undefined,
    backup: !chosen ? t('restoreForm.backupRequired') : undefined,
    namespaces: invalidNamespaces(namespaces, true).length
      ? t('form.namespacesInvalid', { names: invalidNamespaces(namespaces, true).join(', ') })
      : undefined,
    mapping: mappingErrors.some(Boolean) ? 'mapping' : undefined,
    bandwidth: bandwidth === undefined ? t('form.bandwidthInvalid') : undefined,
  }
  const valid = !Object.values(errors).some(Boolean)
  const shown = (error?: string) => (submitted ? error : undefined)
  const update = (index: number, change: Partial<NamespacePair>) =>
    setMapping((rows) => rows.map((row, i) => (i === index ? { ...row, ...change } : row)))

  const start = async () => {
    const objectName = name || generated
    try {
      await applyObject(
        restoreFromForm({ name: objectName, backup: chosen, namespaces, mapping, existingResourcePolicy: policy, volumes, bandwidth }),
      )
    } catch (error) {
      ui.notify.error(error)
      throw error
    }
    ui.notify.success(t('restoreForm.created', { name: objectName }), {
      action: { label: t('form.open'), run: () => openList('Restore') },
    })
    onClose()
  }

  const summary = [
    t('restoreForm.confirmMessage', {
      backup: chosen,
      namespaces: namespaces.length ? namespaces.join(', ') : t('restoreForm.allNamespaces'),
    }),
    mapping.filter((m) => m.from && m.to).length
      ? t('restoreForm.confirmMapping', {
          mapping: mapping
            .filter((m) => m.from && m.to)
            .map((m) => `${m.from} → ${m.to}`)
            .join(', '),
        })
      : '',
    policy === 'Update' ? t('restoreForm.confirmUpdate') : t('restoreForm.confirmSkip'),
    volumes ? t('restoreForm.confirmVolumes') : t('restoreForm.confirmNoVolumes'),
  ]
    .filter(Boolean)
    .join(' ')

  return (
    <>
      <ui.Dialog
        open={!confirming}
        size="medium"
        icon="history"
        title={t('restoreForm.title')}
        description={t('restoreForm.description')}
        busy={busy}
        onClose={onClose}
        onSubmit={() => {
          setSubmitted(true)
          if (valid) setConfirming(true)
        }}
        footer={<FooterButtons busy={busy} cancel={t('form.cancel')} submit={t('restoreForm.submit')} onCancel={onClose} />}
      >
        <FormStack>
          <Field label={t('restoreForm.backup')} help={t('restoreForm.backupHelp')} error={shown(errors.backup) ?? (backups.error ?? undefined)}>
            {(a11y) => (
              <select
                {...a11y}
                className="kb-select"
                value={chosen}
                disabled={busy || !backups.data}
                onChange={(event) => setChosen(event.target.value)}
              >
                <option value="" disabled>
                  {backups.data ? (items.length ? t('form.choose') : t('restoreForm.backupNone')) : t('list.loading')}
                </option>
                {items.map((b) => (
                  <option key={b.metadata.name} value={b.metadata.name}>
                    {b.metadata.name} ({[b.spec.storageRef?.name, b.status?.size, b.status?.phase].filter(Boolean).join(', ')})
                  </option>
                ))}
                {chosen && !items.some((b) => b.metadata.name === chosen) && (
                  <option value={chosen} disabled>
                    {chosen}
                  </option>
                )}
              </select>
            )}
          </Field>
          <Field label={t('form.namespaces')} help={t('restoreForm.namespacesHelp')} error={shown(errors.namespaces)}>
            {(a11y) => (
              <input
                {...a11y}
                className="kb-input kb-input--mono"
                value={namespacesText}
                placeholder={t('form.namespacesPlaceholder')}
                disabled={busy}
                onChange={(event) => setNamespacesText(event.target.value)}
              />
            )}
          </Field>
          <div role="group" aria-label={t('restoreForm.mapping')} className="kb-kv">
            <span className="kb-field__label">{t('restoreForm.mapping')}</span>
            <span className="kb-field__help">{t('restoreForm.mappingHelp')}</span>
            {mapping.length > 0 && (
              <div className="kb-kv__rows">
                {mapping.map((row, index) => (
                  // Rows have no identity of their own; the inputs are controlled.
                  <div key={index} className="kb-kv__row" style={{ gridTemplateColumns: 'minmax(0, 1fr) minmax(0, 1fr) 26px' }}>
                    <input
                      className="kb-input kb-input--mono"
                      aria-label={t('restoreForm.mappingFrom', { row: index + 1 })}
                      placeholder={t('restoreForm.mappingFromPlaceholder')}
                      value={row.from}
                      disabled={busy}
                      aria-invalid={submitted && mappingErrors[index] ? true : undefined}
                      onChange={(event) => update(index, { from: event.target.value.trim() })}
                    />
                    <input
                      className="kb-input kb-input--mono"
                      aria-label={t('restoreForm.mappingTo', { row: index + 1 })}
                      placeholder={t('restoreForm.mappingToPlaceholder')}
                      value={row.to}
                      disabled={busy}
                      aria-invalid={submitted && mappingErrors[index] ? true : undefined}
                      onChange={(event) => update(index, { to: event.target.value.trim() })}
                    />
                    <button
                      type="button"
                      className="kb-kv__remove"
                      aria-label={t('restoreForm.mappingRemove', { row: index + 1 })}
                      title={t('restoreForm.mappingRemove', { row: index + 1 })}
                      disabled={busy}
                      onClick={() => setMapping((rows) => rows.filter((_, i) => i !== index))}
                    >
                      <span className="codicon codicon-close" aria-hidden="true" />
                    </button>
                    {submitted && mappingErrors[index] && <div className="kb-kv__error">{mappingErrors[index]}</div>}
                  </div>
                ))}
              </div>
            )}
            <button
              type="button"
              className="kb-button kb-button--secondary"
              disabled={busy}
              onClick={() => setMapping((rows) => [...rows, { from: '', to: '' }])}
            >
              {t('restoreForm.mappingAdd')}
            </button>
          </div>
          <Field
            label={t('restoreForm.policy')}
            help={policy === 'Update' ? t('restoreForm.policyUpdateHelp') : t('restoreForm.policySkipHelp')}
          >
            {(a11y) => (
              <select
                {...a11y}
                className="kb-select"
                value={policy}
                disabled={busy}
                onChange={(event) => setPolicy(event.target.value as 'Skip' | 'Update')}
              >
                <option value="Skip">{t('restoreForm.policySkip')}</option>
                <option value="Update">{t('restoreForm.policyUpdate')}</option>
              </select>
            )}
          </Field>
          <Checkbox
            label={t('restoreForm.volumes')}
            description={t('restoreForm.volumesHelp')}
            checked={volumes}
            disabled={busy}
            onChange={setVolumes}
          />
          <BandwidthField value={bandwidthText} error={shown(errors.bandwidth)} busy={busy} onChange={setBandwidthText} t={t} />
          <Field label={t('form.name')} help={t('form.nameHelp')} error={shown(errors.name)}>
            {(a11y) => (
              <input
                {...a11y}
                className="kb-input kb-input--mono"
                value={name}
                placeholder={generated}
                disabled={busy}
                onChange={(event) => setName(event.target.value.trim())}
              />
            )}
          </Field>
        </FormStack>
      </ui.Dialog>
      <ui.ConfirmDialog
        open={confirming}
        title={t('restoreForm.confirmTitle')}
        message={summary}
        confirmLabel={t('actions.restore')}
        danger
        onClose={() => {
          if (!busy) setConfirming(false)
        }}
        onConfirm={async () => {
          setBusy(true)
          try {
            await start()
          } finally {
            setBusy(false)
          }
        }}
      />
    </>
  )
}
