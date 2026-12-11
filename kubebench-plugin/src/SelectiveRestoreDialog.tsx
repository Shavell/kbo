/**
 * The "Restore objects or files" form of a backup's details: single objects
 * of its manifests, or some paths of one of its volumes into the claim
 * itself or into another claim. Objects and paths are typed (the plugin
 * cannot list what a backup holds: only kbo's gateway reads the storage).
 * Like the other forms it creates the Restore through KubeBench's apply
 * route, after a confirmation.
 */
import { useState } from 'react'
import { BandwidthField, Checkbox, Field, FormStack } from './form'
import { generatedName, parseBandwidth, validName } from './forms'
import { applyObject, type KboObject, openList, PLUGIN_ID } from './kbo'
import {
  type ClaimRef,
  MAX_OBJECTS,
  MAX_PATHS,
  objectText,
  parseObjects,
  parsePaths,
  restorableClaims,
  type SelectiveRestoreForm,
  selectiveRestoreFromForm,
  validClaimName,
  validVolumePath,
} from './selective'

type Mode = 'objects' | 'files'
type Target = 'same' | 'other'

const claimKey = (c: ClaimRef) => `${c.namespace}/${c.name}`

export function SelectiveRestoreDialog({ backup, onClose }: { backup: KboObject; onClose: () => void }) {
  const { i18n, ui } = window.KubeBench
  const t = i18n.useTranslation(PLUGIN_ID)
  const claims = restorableClaims(backup)

  const [mode, setMode] = useState<Mode>('objects')
  const [name, setName] = useState('')
  const [objectsText, setObjectsText] = useState('')
  const [policy, setPolicy] = useState<'Skip' | 'Update'>('Skip')
  const [claimData, setClaimData] = useState(false)
  const [claim, setClaim] = useState(claims.length === 1 ? claimKey(claims[0]) : '')
  const [pathsText, setPathsText] = useState('')
  const [target, setTarget] = useState<Target>('same')
  const [targetClaim, setTargetClaim] = useState('')
  const [targetPath, setTargetPath] = useState('')
  const [overwrite, setOverwrite] = useState(false)
  const [bandwidthText, setBandwidthText] = useState('')
  const [busy, setBusy] = useState(false)
  const [submitted, setSubmitted] = useState(false)
  const [confirming, setConfirming] = useState(false)

  const backupName = backup.metadata.name
  const generated = generatedName(backupName)
  const objects = parseObjects(objectsText)
  const paths = parsePaths(pathsText)
  const chosen = claims.find((c) => claimKey(c) === claim)
  const otherClaim = target === 'other' ? targetClaim : ''
  const bandwidth = parseBandwidth(bandwidthText)

  const lines = (invalid: number[]) => invalid.join(', ')
  const objectsMode = mode === 'objects'
  const errors = {
    name: name && !validName(name) ? t('form.nameInvalid') : undefined,
    objects: !objectsMode
      ? undefined
      : objects.invalid.length
        ? t('selectiveForm.objectsInvalid', { lines: lines(objects.invalid) })
        : objects.tooMany
          ? t('selectiveForm.objectsTooMany', { max: MAX_OBJECTS })
          : !objects.values.length
            ? t('selectiveForm.objectsRequired')
            : undefined,
    claim: !objectsMode && !chosen ? t('selectiveForm.claimRequired') : undefined,
    paths: objectsMode
      ? undefined
      : paths.invalid.length
        ? t('selectiveForm.pathsInvalid', { lines: lines(paths.invalid) })
        : paths.tooMany
          ? t('selectiveForm.pathsTooMany', { max: MAX_PATHS })
          : undefined,
    targetClaim:
      !objectsMode && target === 'other' && !validClaimName(targetClaim) ? t('selectiveForm.targetClaimInvalid') : undefined,
    targetPath: !objectsMode && targetPath && !validVolumePath(targetPath) ? t('selectiveForm.targetPathInvalid') : undefined,
    bandwidth: bandwidth === undefined ? t('form.bandwidthInvalid') : undefined,
  }
  const valid = !Object.values(errors).some(Boolean)
  const shown = (error?: string) => (submitted ? error : undefined)

  const form = (objectName: string): SelectiveRestoreForm =>
    mode === 'objects'
      ? {
          mode: 'objects',
          name: objectName,
          backup: backupName,
          objects: objects.values,
          existingResourcePolicy: policy,
          restoreClaimData: claimData,
          bandwidth,
        }
      : {
          mode: 'files',
          name: objectName,
          backup: backupName,
          claim: chosen ?? { namespace: '', name: '' },
          paths: paths.values,
          targetClaim: otherClaim,
          targetPath,
          overwrite,
          bandwidth,
        }

  const start = async () => {
    const objectName = name || generated
    try {
      await applyObject(selectiveRestoreFromForm(form(objectName)))
    } catch (error) {
      ui.notify.error(error)
      throw error
    }
    ui.notify.success(t('restoreForm.created', { name: objectName }), {
      action: { label: t('form.open'), run: () => openList('Restore') },
    })
    onClose()
  }

  const summary =
    mode === 'objects'
      ? [
          t('selectiveForm.confirmObjects', {
            count: objects.values.length,
            backup: backupName,
            objects: objects.values.slice(0, 5).map(objectText).join(', ') + (objects.values.length > 5 ? ', …' : ''),
          }),
          policy === 'Update' ? t('restoreForm.confirmUpdate') : t('restoreForm.confirmSkip'),
          claimData ? t('selectiveForm.confirmClaimData') : '',
        ]
      : [
          paths.values.length
            ? t('selectiveForm.confirmPaths', {
                count: paths.values.length,
                paths: paths.values.slice(0, 5).join(', ') + (paths.values.length > 5 ? ', …' : ''),
                claim: chosen ? claimKey(chosen) : '',
                backup: backupName,
              })
            : t('selectiveForm.confirmVolume', { claim: chosen ? claimKey(chosen) : '', backup: backupName }),
          t('selectiveForm.confirmTarget', {
            target: `${chosen?.namespace ?? ''}/${otherClaim || chosen?.name || ''}${targetPath ? `:${targetPath}` : ''}`,
          }),
          overwrite ? t('selectiveForm.confirmOverwrite') : t('selectiveForm.confirmKeep'),
        ]

  return (
    <>
      <ui.Dialog
        open={!confirming}
        size="medium"
        icon="history"
        title={t('selectiveForm.title', { backup: backupName })}
        description={t('selectiveForm.description')}
        busy={busy}
        onClose={onClose}
        onSubmit={() => {
          setSubmitted(true)
          if (valid) setConfirming(true)
        }}
        footer={
          <>
            <button type="button" className="kb-button kb-button--secondary" onClick={onClose} disabled={busy}>
              {t('form.cancel')}
            </button>
            <button type="submit" className="kb-button" disabled={busy}>
              {t('restoreForm.submit')}
            </button>
          </>
        }
      >
        <FormStack>
          <Field label={t('selectiveForm.mode')}>
            {(a11y) => (
              <select {...a11y} className="kb-select" value={mode} disabled={busy} onChange={(event) => setMode(event.target.value as Mode)}>
                <option value="objects">{t('selectiveForm.modeObjects')}</option>
                <option value="files" disabled={!claims.length}>
                  {claims.length ? t('selectiveForm.modeFiles') : t('selectiveForm.modeFilesNone')}
                </option>
              </select>
            )}
          </Field>
          <div className="kb-field__help">{t('selectiveForm.listHint')}</div>
          {mode === 'objects' ? (
            <>
              <Field label={t('selectiveForm.objects')} help={t('selectiveForm.objectsHelp')} error={shown(errors.objects)}>
                {(a11y) => (
                  <textarea
                    {...a11y}
                    className="kb-input kb-input--mono"
                    rows={6}
                    value={objectsText}
                    placeholder={'Deployment.apps shop/web\nConfigMap shop/settings\nNamespace shop'}
                    disabled={busy}
                    onChange={(event) => setObjectsText(event.target.value)}
                  />
                )}
              </Field>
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
                label={t('selectiveForm.claimData')}
                description={t('selectiveForm.claimDataHelp')}
                checked={claimData}
                disabled={busy}
                onChange={setClaimData}
              />
            </>
          ) : (
            <>
              <Field label={t('selectiveForm.claim')} error={shown(errors.claim)}>
                {(a11y) => (
                  <select {...a11y} className="kb-select" value={claim} disabled={busy} onChange={(event) => setClaim(event.target.value)}>
                    <option value="" disabled>
                      {t('form.choose')}
                    </option>
                    {claims.map((c) => (
                      <option key={claimKey(c)} value={claimKey(c)}>
                        {claimKey(c)}
                      </option>
                    ))}
                  </select>
                )}
              </Field>
              <Field label={t('selectiveForm.paths')} help={t('selectiveForm.pathsHelp')} error={shown(errors.paths)}>
                {(a11y) => (
                  <textarea
                    {...a11y}
                    className="kb-input kb-input--mono"
                    rows={5}
                    value={pathsText}
                    placeholder={'data/settings.json\nuploads/2026/'}
                    disabled={busy}
                    onChange={(event) => setPathsText(event.target.value)}
                  />
                )}
              </Field>
              <Field
                label={t('selectiveForm.target')}
                help={target === 'other' ? t('selectiveForm.targetOtherHelp') : t('selectiveForm.targetSameHelp')}
              >
                {(a11y) => (
                  <select {...a11y} className="kb-select" value={target} disabled={busy} onChange={(event) => setTarget(event.target.value as Target)}>
                    <option value="same">{t('selectiveForm.targetSame')}</option>
                    <option value="other">{t('selectiveForm.targetOther')}</option>
                  </select>
                )}
              </Field>
              {target === 'other' && (
                <Field label={t('selectiveForm.targetClaim')} error={shown(errors.targetClaim)}>
                  {(a11y) => (
                    <input
                      {...a11y}
                      className="kb-input kb-input--mono"
                      value={targetClaim}
                      placeholder={chosen ? `${chosen.name}-compare` : ''}
                      disabled={busy}
                      onChange={(event) => setTargetClaim(event.target.value.trim())}
                    />
                  )}
                </Field>
              )}
              <Field label={t('selectiveForm.targetPath')} help={t('selectiveForm.targetPathHelp')} error={shown(errors.targetPath)}>
                {(a11y) => (
                  <input
                    {...a11y}
                    className="kb-input kb-input--mono"
                    value={targetPath}
                    placeholder={t('selectiveForm.targetPathPlaceholder')}
                    disabled={busy}
                    onChange={(event) => setTargetPath(event.target.value.trim())}
                  />
                )}
              </Field>
              <Checkbox
                label={t('selectiveForm.overwrite')}
                description={t('selectiveForm.overwriteHelp')}
                checked={overwrite}
                disabled={busy}
                onChange={setOverwrite}
              />
            </>
          )}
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
        message={summary.filter(Boolean).join(' ')}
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
