/**
 * The details of one Backup: a summary, its parts, every volume with phase,
 * method, copy (full, or incremental on its parent), size and message, the
 * hooks of the pods that use them, and its
 * conditions. Opened by a click on a backup;
 * the raw object stays one click away ("YAML").
 */
import type { TabDescriptor, TableColumn } from '@kubebench/sdk'
import { type ReactNode, useState } from 'react'
import { NewRestoreDialog } from './Dialogs'
import { Muted } from './form'
import {
  type Condition,
  deleteObject,
  formatBytes,
  getObject,
  type KboObject,
  openYaml,
  PLUGIN_ID,
  type PodHooksStatus,
  restorable,
  topic,
  type VolumeStatus,
} from './kbo'

function when(timestamp?: string): string {
  return timestamp ? new Date(timestamp).toLocaleString(document.documentElement.lang || undefined) : '—'
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
      <h3 style={{ margin: 0, fontSize: 13, fontWeight: 600 }}>{title}</h3>
      {children}
    </section>
  )
}

/** A two-column list of labels and values. */
function Facts({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl style={{ display: 'grid', gridTemplateColumns: 'max-content 1fr', gap: '4px 16px', margin: 0, fontSize: 13 }}>
      {rows.map(([label, value]) => (
        <div key={label} style={{ display: 'contents' }}>
          <dt style={{ color: 'var(--vscode-descriptionForeground)' }}>{label}</dt>
          <dd style={{ margin: 0, minWidth: 0, overflowWrap: 'anywhere' }}>{value}</dd>
        </div>
      ))}
    </dl>
  )
}

interface PartRow {
  key: string
  part: string
  phase?: string
  details: string
  stored?: number
  message?: string
}

/** The parts of a backup as rows: datastore, manifests, volumes. */
function partsOf(b: KboObject, t: (key: string, options?: Record<string, unknown>) => string): PartRow[] {
  const rows: PartRow[] = []
  const { etcd, manifests, volumes } = b.status ?? {}
  if (etcd) {
    rows.push({
      key: 'datastore',
      part: t('details.datastore'),
      phase: etcd.phase,
      details: etcd.datastore
        ? t('details.datastoreDetails', {
            datastore: [etcd.datastore, etcd.version].filter(Boolean).join(' '),
            size: formatBytes(etcd.snapshotBytes),
          })
        : '',
      stored: etcd.storedBytes,
      message: etcd.message,
    })
  }
  if (manifests) {
    rows.push({
      key: 'manifests',
      part: t('details.manifests'),
      phase: manifests.phase,
      details:
        manifests.objects !== undefined
          ? t('details.manifestsDetails', {
              objects: manifests.objects ?? 0,
              namespaces: manifests.namespaces ?? 0,
              types: manifests.resourceTypes ?? 0,
            })
          : '',
      stored: manifests.storedBytes,
      message: manifests.message,
    })
  }
  if (volumes) {
    rows.push({
      key: 'volumes',
      part: t('details.volumes'),
      phase: volumes.phase,
      details: volumes.total
        ? t('details.volumesDetails', { completed: volumes.completed ?? 0, total: volumes.total, failed: volumes.failed ?? 0 })
        : '',
      stored: volumes.storedBytes,
      message: volumes.message,
    })
  }
  return rows
}

/** The details tab of one Backup. */
export function BackupTab({ tab }: { tab: TabDescriptor }) {
  const name = String(tab.props?.name ?? '')
  const { data, i18n, permissions, ui } = window.KubeBench
  const t = i18n.useTranslation(PLUGIN_ID)
  const perms = permissions.usePermissions()
  const canWrite = perms.canWrite && !perms.readOnly
  const query = data.usePluginQuery(() => getObject('Backup', name), [name], { topics: [topic('Backup')] })
  const [restoring, setRestoring] = useState(false)
  const [deleting, setDeleting] = useState(false)

  if (query.errorCode === 'not_found') {
    return <ui.EmptyState icon="archive" title={t('details.notFound', { name })} hint={t('details.notFoundHint')} />
  }
  if (query.error) return <ui.EmptyState icon="error" title={t('details.failed')} hint={query.error} />
  if (!query.data) return <ui.EmptyState icon="loading" title={t('list.loading')} />

  const b = query.data
  const status = b.status ?? {}
  const badge = (value?: string) => (value ? <ui.Badge>{value}</ui.Badge> : '—')
  const write = (label: string, onClick: () => void, reason?: string, destructive = false) => (
    <button
      type="button"
      className={`kb-button ${destructive ? 'kb-button--destructive' : 'kb-button--secondary'}`}
      disabled={!canWrite || Boolean(reason)}
      title={!canWrite ? t('actions.noWrite') : reason}
      onClick={onClick}
    >
      {label}
    </button>
  )

  const partColumns: TableColumn<PartRow>[] = [
    { key: 'part', header: t('details.part'), render: (p) => p.part },
    { key: 'phase', header: t('columns.phase'), render: (p) => badge(p.phase) },
    { key: 'details', header: t('details.contents'), render: (p) => p.details || '—' },
    { key: 'stored', header: t('details.stored'), render: (p) => (p.stored ? formatBytes(p.stored) : '—') },
    { key: 'message', header: t('columns.message'), render: (p) => p.message ?? '' },
  ]
  const volumeColumns: TableColumn<VolumeStatus>[] = [
    {
      key: 'volume',
      header: t('details.volume'),
      render: (v) => `${v.namespace}/${v.name}`,
      sortValue: (v) => `${v.namespace}/${v.name}`,
    },
    { key: 'phase', header: t('columns.phase'), render: (v) => badge(v.phase), sortValue: (v) => v.phase ?? '' },
    { key: 'method', header: t('details.method'), render: (v) => v.method ?? '—', sortValue: (v) => v.method ?? '' },
    {
      key: 'copy',
      header: t('details.copy'),
      render: (v) =>
        v.type === 'Incremental'
          ? t('details.incrementalCopy', { parent: v.parent ?? '—', depth: v.depth ?? 0, saved: formatBytes(v.bytesSaved ?? 0) })
          : v.type === 'Full'
            ? t('details.fullCopy')
            : '—',
      sortValue: (v) => `${v.type ?? ''}/${String(v.depth ?? 0).padStart(3, '0')}`,
    },
    { key: 'files', header: t('details.files'), render: (v) => (v.files ?? 0).toLocaleString(), sortValue: (v) => v.files ?? 0 },
    { key: 'size', header: t('columns.size'), render: (v) => formatBytes(v.bytes ?? 0), sortValue: (v) => v.bytes ?? 0 },
    { key: 'stored', header: t('details.stored'), render: (v) => formatBytes(v.storedBytes ?? 0), sortValue: (v) => v.storedBytes ?? 0 },
    { key: 'node', header: t('details.node'), render: (v) => v.node ?? '—' },
    {
      key: 'message',
      header: t('columns.message'),
      render: (v) => [v.message, v.warnings ? t('details.warnings', { count: v.warnings }) : ''].filter(Boolean).join(' · '),
    },
  ]
  const hookColumns: TableColumn<PodHooksStatus>[] = [
    {
      key: 'pod',
      header: t('details.pod'),
      render: (h) => `${h.namespace}/${h.pod}`,
      sortValue: (h) => `${h.namespace}/${h.pod}`,
    },
    { key: 'claims', header: t('details.claims'), render: (h) => (h.claims ?? []).join(', ') },
    { key: 'pre', header: t('details.preBackup'), render: (h) => (h.preBackup ? badge(h.preBackup.phase) : '—') },
    { key: 'post', header: t('details.postBackup'), render: (h) => (h.postBackup ? badge(h.postBackup.phase) : '—') },
    {
      key: 'message',
      header: t('columns.message'),
      render: (h) => [h.preBackup?.message, h.postBackup?.message].filter(Boolean).join(' · '),
    },
  ]
  const conditionColumns: TableColumn<Condition>[] = [
    { key: 'type', header: t('details.conditionType'), render: (c) => c.type },
    { key: 'status', header: t('details.conditionStatus'), render: (c) => c.status },
    { key: 'reason', header: t('details.conditionReason'), render: (c) => c.reason ?? '' },
    { key: 'message', header: t('columns.message'), render: (c) => c.message ?? '' },
    { key: 'changed', header: t('details.changed'), render: (c) => when(c.lastTransitionTime) },
  ]
  const schedule = b.metadata.labels?.['kbo.kubebench.io/schedule']
  const volumes = status.volumes?.items ?? []
  const hooks = status.volumes?.hooks ?? []
  const conditions = status.conditions ?? []

  return (
    <div style={{ height: '100%', display: 'flex', flexDirection: 'column' }}>
      <ui.Toolbar title={t('details.title', { name })}>
        <button type="button" className="kb-button kb-button--secondary" onClick={data.refreshData}>
          {t('list.refresh')}
        </button>
        <button type="button" className="kb-button kb-button--secondary" onClick={() => openYaml('Backup', name)}>
          {t('details.yaml')}
        </button>
        {write(t('actions.restore'), () => setRestoring(true), restorable(status.phase) ? undefined : t('actions.notRestorable'))}
        {write(t('actions.delete'), () => setDeleting(true), undefined, true)}
      </ui.Toolbar>
      <div style={{ flex: 1, minHeight: 0, overflow: 'auto', padding: '12px 16px', display: 'flex', flexDirection: 'column', gap: 20 }}>
        <Section title={t('details.summary')}>
          <Facts
            rows={[
              [t('columns.phase'), badge(status.phase)],
              [t('columns.storage'), b.spec.storageRef?.name ?? '—'],
              [t('columns.size'), status.size ?? '—'],
              [t('columns.started'), when(status.startTime)],
              [t('details.completed'), when(status.completionTime)],
              [t('details.expires'), status.expiresAt ? when(status.expiresAt) : t('details.never')],
              ...(schedule ? ([[t('columns.schedule'), schedule]] as [string, ReactNode][]) : []),
              ...(status.cluster?.kubernetesVersion
                ? ([[t('details.kubernetes'), status.cluster.kubernetesVersion]] as [string, ReactNode][])
                : []),
              ...(status.message ? ([[t('columns.message'), status.message]] as [string, ReactNode][]) : []),
            ]}
          />
        </Section>
        <Section title={t('details.parts')}>
          {partsOf(b, t).length ? (
            <ui.Table columns={partColumns} rows={partsOf(b, t)} rowKey={(p) => p.key} />
          ) : (
            <Muted>{t('details.noParts')}</Muted>
          )}
        </Section>
        <Section title={t('details.volumes')}>
          {volumes.length ? (
            <ui.Table columns={volumeColumns} rows={volumes} rowKey={(v) => `${v.namespace}/${v.name}`} />
          ) : (
            <Muted>{t('details.noVolumes')}</Muted>
          )}
        </Section>
        {hooks.length > 0 && (
          <Section title={t('details.hooks')}>
            <ui.Table columns={hookColumns} rows={hooks} rowKey={(h) => `${h.namespace}/${h.pod}`} />
          </Section>
        )}
        <Section title={t('details.conditions')}>
          {conditions.length ? (
            <ui.Table columns={conditionColumns} rows={conditions} rowKey={(c) => c.type} />
          ) : (
            <Muted>{t('details.noConditions')}</Muted>
          )}
        </Section>
      </div>
      {restoring && <NewRestoreDialog backup={name} onClose={() => setRestoring(false)} />}
      <ui.ConfirmDialog
        open={deleting}
        title={t('confirm.deleteTitle')}
        message={t('confirm.deleteBackup', { backup: name })}
        confirmLabel={t('actions.delete')}
        danger
        onClose={() => setDeleting(false)}
        onConfirm={async () => {
          try {
            await deleteObject('Backup', name)
            ui.notify.success(t('done'))
            setDeleting(false)
          } catch (error) {
            ui.notify.error(error)
            throw error
          }
        }}
      />
    </div>
  )
}
